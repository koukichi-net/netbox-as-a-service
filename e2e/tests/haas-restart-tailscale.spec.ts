// HaaS の再起動の確認の画面の文「すでにつながっている端末どうしの通信は続きます」を、開発環境で確かめる。
// 本物の Tailscale のクライアント（コンテナ、tun を使う）を 2 台つなぎ、片方から他方へ 0.2 秒ごとに ping を打ち続けたまま
// 利用者ポータルから Headscale を再起動する。Headscale が止まっていたあいだ（コンテナの FinishedAt から StartedAt まで）も
// 応答が返ったかを数える。あわせて、再起動のあとに既存の端末が Headscale につなぎ直すか（Headscale から見た online と、
// 再起動のあとにつないだ 3 台目が既存の端末から見えるか）を記録する。
// docs/haas-design.md 9 章：開発（http の 8080 番）では、Headscale の再起動のあと既存のクライアントがつなぎ直さない。
// つなぎ直しは記録だけにし（開発の制約）、通信が続くことは確かめる。https の 443 番でのつなぎ直しは haas-provisioner の結合試験が見る。
import { test, expect, haasProvisionerAvailable, MIN, docker, waitHaasStatus } from "../helpers/haas";
import { HAAS_URL } from "../helpers/env";
import { expectFlash } from "../helpers/portal";
import { note } from "../helpers/joblog";
import { routesInstance, startClients } from "../helpers/routes";
import { pressRestart, restartJobs, seconds } from "../helpers/restart";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");

type Reply = { at: number; seq: number };

/** ping -D -O の出力から、応答のあった seq と時刻（秒）、応答の無かった seq を読む。 */
function parsePing(text: string): { replies: Reply[]; missing: number[]; last: number } {
  const replies: Reply[] = [];
  const missing: number[] = [];
  let last = 0;
  for (const l of text.split("\n")) {
    const m = l.match(/^\[(\d+\.\d+)\] .*icmp_seq=(\d+) .*time=/);
    if (m) {
      replies.push({ at: Number(m[1]), seq: Number(m[2]) });
      last = Math.max(last, Number(m[2]));
      continue;
    }
    const n = l.match(/no answer yet for icmp_seq=(\d+)/);
    if (n) missing.push(Number(n[1]));
  }
  return { replies, missing, last };
}

test("HaaS の再起動のあいだも、つながっている端末どうしの通信は続く（開発環境での確かめ）", { tag: "@slow" }, async ({ page, browser, haasTrack, tailscale }) => {
  test.setTimeout(30 * MIN);
  const env = await routesInstance(page, browser, haasTrack, "rst");
  const c1 = tailscale(env.headscaleId, "rst-c1");
  const c2 = tailscale(env.headscaleId, "rst-c2");
  await startClients([c1, c2], env.authKey, { kernel: true });
  const ip2 = (c2.status()?.ips ?? []).find((ip) => ip.includes(".")) ?? "";
  const ip1 = (c1.status()?.ips ?? []).find((ip) => ip.includes(".")) ?? "";
  expect(ip2).toMatch(/^100\./);

  await test.step("前提：2 台が Headscale から online に見え、ping が通る", async () => {
    await expect.poll(async () => (await env.hs.nodes()).filter((n) => n.online).length, { timeout: 2 * MIN, intervals: [2_000] }).toBe(2);
    await expect.poll(() => c1.sh("ping", "-c", "1", "-W", "2", ip2), { timeout: 2 * MIN, intervals: [2_000] }).toContain("1 received");
    note("前提", `c1 ${ip1} → c2 ${ip2} の ping が通る。tailscale ${c1.cli("version").split("\n")[0]}`);
  });

  const container = `haas-t-${env.headscaleId}-headscale-1`;
  const startedBefore = docker(["inspect", "--format", "{{.State.StartedAt}}", container]).trim();
  let pressedAt = 0;
  let runningAt = 0;
  await test.step("ping を打ち続けたまま、利用者ポータルから Headscale を再起動する", async () => {
    // 0.2 秒ごと、最長 150 秒。-O で応答の無かった seq も出す。-D で時刻（UNIX 時刻の秒）を付ける
    docker(["exec", "-d", c1.name, "sh", "-c", `ping -D -O -i 0.2 -w 150 ${ip2} > /tmp/ping.log 2>&1`]);
    await page.waitForTimeout(5_000);
    pressedAt = Date.now() / 1000;
    expect(await pressRestart(page, `${HAAS_URL}/instances/${env.id}`)).toBe(303);
    await expectFlash(page, "restarting");
    await waitHaasStatus(page, env.id, "running", 5 * MIN);
    runningAt = Date.now() / 1000;
  });

  const startedAfter = docker(["inspect", "--format", "{{.State.StartedAt}}", container]).trim();
  const stoppedAt = docker(["inspect", "--format", "{{.State.FinishedAt}}", container]).trim();
  expect(startedAfter).not.toBe(startedBefore);
  const down = Date.parse(stoppedAt) / 1000;
  const up = Date.parse(startedAfter) / 1000;
  const [job] = restartJobs("haas_tenant", env.id);
  note("Headscale が止まっていたあいだ", `${stoppedAt} 〜 ${startedAfter}（${(up - down).toFixed(1)} 秒）。押してから稼働中まで ${(runningAt - pressedAt).toFixed(1)} 秒、ジョブの実行 ${seconds(job.startedAt, job.finishedAt).toFixed(1)} 秒`);

  await test.step("Headscale が止まっていたあいだも ping の応答が返り続けた", async () => {
    // ping が終わる（-w 150）まで待たず、いまの時点までの出力を読む
    await page.waitForTimeout(20_000);
    const out = docker(["exec", c1.name, "cat", "/tmp/ping.log"]);
    const p = parsePing(out);
    const inWindow = p.replies.filter((r) => r.at >= down && r.at <= up + 5);
    const sentInWindow = Math.round((up + 5 - down) / 0.2);
    const lostAll = new Set(p.missing).size;
    note("ping の結果", `送った seq 1〜${p.last}、応答 ${p.replies.length}、応答の無かった seq ${lostAll} 個（${[...new Set(p.missing)].slice(0, 20).join(",")}）。` +
      `止まっていたあいだ（+5 秒）の応答 ${inWindow.length} / 約 ${sentInWindow}`);
    expect(p.replies.length).toBeGreaterThan(50);
    expect(inWindow.length, "Headscale が止まっていたあいだに応答が無い").toBeGreaterThan(Math.floor(sentInWindow * 0.8));
    expect(lostAll, "応答の無かった ping が多い").toBeLessThan(Math.ceil(p.last * 0.05) + 1);
    // 終わったあとも通る
    expect(c1.sh("ping", "-c", "3", "-W", "2", ip2)).toContain("3 received");
    expect(c2.sh("ping", "-c", "3", "-W", "2", ip1)).toContain("3 received");
  });

  await test.step("記録：再起動のあと、既存の端末は Headscale につなぎ直すか（開発の http 8080 番の制約。docs/haas-design.md 9 章）", async () => {
    // 2 分のあいだ、Headscale から見た online を 10 秒ごとに記録する
    const seen: string[] = [];
    let bothOnline = false;
    for (let i = 0; i < 12; i++) {
      const ns = await env.hs.nodes();
      const s = ns.map((n) => `${n.givenName ?? n.name}=${n.online ? "online" : "offline"}`).sort().join(" ");
      seen.push(`${Math.round(Date.now() / 1000 - up)}s ${s}`);
      if (ns.length === 2 && ns.every((n) => n.online)) {
        bothOnline = true;
        break;
      }
      await page.waitForTimeout(10_000);
    }
    note("再起動のあとの Headscale から見た端末", seen.join("\n"));
    note("再起動のあとのクライアントの状態", `c1 ${c1.status()?.backend} / c2 ${c2.status()?.backend}`);
    const logs = docker(["logs", "--since", startedBefore, c1.name], { quiet: true })
      .split("\n").filter((l) => /control|map|poll|login|netmap|DERP/i.test(l) && !/authkey|hskey|tskey/i.test(l)).slice(-15);
    note("再起動のあとの c1 のログ（control まわり、末尾 15 行）", logs.join("\n"));

    // 3 台目を再起動のあとにつなぐ。既存の c1 がつなぎ直していれば、c1 の netmap に c3 が入り、c1 から c3 へ ping が通る
    const c3 = tailscale(env.headscaleId, "rst-c3");
    await startClients([c3], env.authKey, { kernel: true });
    const ip3 = (c3.status()?.ips ?? []).find((ip) => ip.includes(".")) ?? "";
    let c1SeesC3 = false;
    for (let i = 0; i < 12 && !c1SeesC3; i++) {
      c1SeesC3 = Object.values(c1.statusJSON()?.Peer ?? {}).some((p) => p.HostName === "rst-c3");
      if (!c1SeesC3) await page.waitForTimeout(5_000);
    }
    const ping13 = /[12] received/.test(c1.sh("ping", "-c", "2", "-W", "2", ip3));
    note("再起動のあとの端末の追加", `既存の端末が Headscale に online で戻った: ${bothOnline}。c1 の相手の一覧に、再起動のあとつないだ c3 が出た: ${c1SeesC3}。c1 → c3 の ping: ${ping13}`);
  });
});

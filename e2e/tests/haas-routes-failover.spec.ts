// HaaS の経路：待機している端末への切り替えと、経路を受け入れる側（docs/haas-design.md 6.1）。
// クライアント：A と B（同じ 10.99.0.0/24 を広告）、C（出口ノード）、D（--accept-routes で経路を受け入れる）。
// D は tun を使う（NET_ADMIN と /dev/net/tun。中継のコンテナの網の名前空間の中だけで、開発機の本体の経路は変えない）。
// 1 分ほどで終わるので make e2e の全件に入れている。tun を使えない環境では E2E_HAAS_ROUTES_FAILOVER=0 で飛ばす。
// 承認の画面操作そのものは haas-routes.spec.ts が確かめる。
import { rand } from "../helpers/env";
import { expectFlash } from "../helpers/portal";
import { MIN, test, expect, haasProvisionerAvailable } from "../helpers/haas";
import {
  EXIT_V4, EXIT_V6, exitRow, opButton, routesInstance, routesTab, sorted, startClients, stateOf, subnetRow, waitHs, waitRowState,
} from "../helpers/routes";
import { shoot } from "../helpers/shots";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");
test.skip(process.env.E2E_HAAS_ROUTES_FAILOVER === "0", "E2E_HAAS_ROUTES_FAILOVER=0 のため skip（tun を使うクライアントを起動しない）");

const NET = "10.99.0.0/24";

function note(type: string, description: string) {
  test.info().annotations.push({ type, description });
  console.log(`[${type}] ${description}`);
}

test("HaaS 経路：主の端末が止まると待機の端末に切り替わり、受け入れる側の経路表に入る・消える", { tag: "@slow" }, async ({ page, browser, haasTrack, tailscale }) => {
  test.setTimeout(20 * MIN);
  const env = await routesInstance(page, browser, haasTrack, "hsfail");
  const { id, headscaleId, hs } = env;
  const A = `e2e-fa-${rand(4)}`;
  const B = `e2e-fb-${rand(4)}`;
  const C = `e2e-fc-${rand(4)}`;
  const D = `e2e-fd-${rand(4)}`;
  const ta = tailscale(headscaleId, A);
  const tb = tailscale(headscaleId, B);
  const tc = tailscale(headscaleId, C);
  const td = tailscale(headscaleId, D);

  await test.step("A、B、C をつなぎ、A → B の順に経路を承認し、C の出口ノードを承認する", async () => {
    await startClients([ta, tb, tc], env.authKey);
    await startClients([td], env.authKey, { kernel: true });
    ta.cli("set", `--advertise-routes=${NET}`);
    await waitHs(hs, A, (n) => (n.availableRoutes ?? []).includes(NET), "A の広告");
    tb.cli("set", `--advertise-routes=${NET}`);
    tc.cli("set", "--advertise-exit-node");
    await waitHs(hs, B, (n) => (n.availableRoutes ?? []).includes(NET), "B の広告");
    await waitHs(hs, C, (n) => (n.availableRoutes ?? []).includes(EXIT_V4), "C の広告");
    for (const [row, flash] of [[() => subnetRow(page, NET, A), "hs_node_routes_approved"], [() => subnetRow(page, NET, B), "hs_node_routes_approved"], [() => exitRow(page, C), "hs_node_exit_approved"]] as const) {
      await page.goto(routesTab(id));
      await opButton(row(), "approve").click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, flash);
    }
    await waitHs(hs, A, (n) => (n.subnetRoutes ?? []).includes(NET), "A が主");
    await waitRowState(page, id, () => subnetRow(page, NET, B), "standby");
    expect(await stateOf(subnetRow(page, NET, A))).toBe("active");
    const nodes = await hs.nodes();
    note("前提a", `subnet_routes：${nodes.map((n) => `${n.givenName ?? n.name}=${JSON.stringify(sorted(n.subnetRoutes))}`).join("、")}`);
  });

  await test.step("D：--accept-routes で承認済みの経路が経路表 52 に入り、出口ノードが一覧に出る（前提 d）", async () => {
    td.cli("set", "--accept-routes");
    note("前提d", "tailscale set --accept-routes が通った");
    await expect.poll(() => td.sh("ip", "route", "show", "table", "52"), { timeout: MIN, intervals: [1_000, 2_000] }).toContain(NET);
    const peers = Object.values(td.statusJSON()?.Peer ?? {});
    const pa = peers.find((p) => p.HostName === A);
    note("D の見え方", `A の PrimaryRoutes=${JSON.stringify(pa?.PrimaryRoutes ?? [])}、ip route show table 52 に ${NET} あり`);
    expect(pa?.PrimaryRoutes ?? []).toContain(NET);
    const list = td.cli("exit-node", "list");
    note("D の見え方", `tailscale exit-node list に C が ${list.includes(C) ? "出る" : "出ない"}`);
    expect(list).toContain(C);
    // 出口ノードを選ぶ・やめる（案内の --exit-node=）。D は tun なので、ユーザー空間の B で確かめる（D の通信の向きを変えない）
    tb.cli("set", `--exit-node=${C}`);
    const sel = Object.values(tb.statusJSON()?.Peer ?? {}).find((p) => p.HostName === C);
    note("前提d", `tailscale set --exit-node=${"<C の名前>"} が通り、B の status で C の ExitNode=${sel?.ExitNode}`);
    expect(sel?.ExitNode).toBe(true);
    tb.cli("set", "--exit-node=");
  });

  await test.step("A を止めると B に切り替わり、A は「オフライン」、B は「有効」になる", async () => {
    const t0 = Date.now();
    ta.stop();
    const tStopped = Date.now();
    let tOffline = 0;
    let tSwitch = 0;
    await expect
      .poll(
        async () => {
          const [a, b] = [await hs.node(A), await hs.node(B)];
          if (!tOffline && a.online === false) tOffline = Date.now();
          if (!tSwitch && (b.subnetRoutes ?? []).includes(NET)) tSwitch = Date.now();
          return Boolean(tOffline && tSwitch);
        },
        { timeout: 5 * MIN, intervals: [500] },
      )
      .toBe(true);
    note("切り替え", `docker stop に ${((tStopped - t0) / 1000).toFixed(1)} 秒。止めてから Headscale で A がオフラインになるまで ${((tOffline - tStopped) / 1000).toFixed(1)} 秒、B が subnet_routes に入るまで ${((tSwitch - tStopped) / 1000).toFixed(1)} 秒`);
    const a = await hs.node(A);
    expect(a.subnetRoutes ?? []).not.toContain(NET);
    await waitRowState(page, id, () => subnetRow(page, NET, B), "active");
    expect(await stateOf(subnetRow(page, NET, A))).toBe("offline");
    note("切り替え", `画面で B が「有効」になるまで（止めてから）${((Date.now() - tStopped) / 1000).toFixed(1)} 秒`);
    await shoot(page, "haas-routes-failover");
    // D の経路表には残り、主は B になる
    await expect
      .poll(() => Object.values(td.statusJSON()?.Peer ?? {}).find((p) => p.HostName === B)?.PrimaryRoutes ?? [], { timeout: MIN, intervals: [1_000] })
      .toContain(NET);
    expect(td.sh("ip", "route", "show", "table", "52")).toContain(NET);
  });

  await test.step("承認を取り消すと D の経路表から消え、出口ノードの取り消しで exit-node list から消える", async () => {
    for (const n of [B, A]) {
      await page.goto(routesTab(id));
      await opButton(subnetRow(page, NET, n), "unapprove").click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, "hs_node_routes_unapproved");
    }
    const t0 = Date.now();
    await expect.poll(() => td.sh("ip", "route", "show", "table", "52"), { timeout: MIN, intervals: [1_000] }).not.toContain(NET);
    note("D の見え方", `取り消してから D の経路表 52 から消えるまで ${((Date.now() - t0) / 1000).toFixed(1)} 秒`);
    await page.goto(routesTab(id));
    await opButton(exitRow(page, C), "unapprove").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_exit_unapproved");
    await waitHs(hs, C, (n) => (n.approvedRoutes ?? []).length === 0, "C の出口ノードが外れる");
    await expect.poll(() => td.sh("tailscale", "exit-node", "list"), { timeout: MIN, intervals: [1_000] }).not.toContain(C);
  });
});

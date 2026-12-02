// インスタンスの再起動（NaaS と HaaS。docs/design.md 5・6・9 章、docs/haas-design.md 3.4・5.1・6.1・6.2）と、
// 構築ジョブのログ（NaaS。docs/job-log-design.md 5 章、6 章。もとは job-log.spec.ts）。
// NetBox の構築は数分かかり、provisioner は 1 件ずつ処理するので、両方の確かめを 1 つのインスタンス（A の NaaS）で行う。
// 順は、構築（ジョブのログで見る）→ 再起動の確かめ → 設定の変更（プラグインを足す。ジョブのログで見る）→ 削除（ジョブのログで見る）。
// 再起動の確かめは構築のログの確かめのあと、設定の変更の前に行い、どの確かめも前の段階が終わって稼働中に戻ってから始める
// （同じインスタンスに 2 つの操作が重ならない）。再起動の MCP サーバーの付け外しは「外す」になり、そのあとのプラグインの
// 変更は今までどおりプラグインだけを変える（plugins_updated）。
//
// 再起動：
// 1. ほかの利用者のインスタンスは再起動できない（確認の画面の GET も、正しい CSRF トークン付きの POST も 404）。NaaS の ID を
//    HaaS の経路に、HaaS の ID を NaaS の経路に入れても 404。未ログインはログインへ。そのあとも状態は running のまま、ジョブと
//    履歴は増えず、コンテナの StartedAt も変わらない
// 2. 再起動で変わるのは、そのインスタンスの compose プロジェクトのコンテナだけ（ID は同じで StartedAt だけ新しい）。
//    ほかのテナント（別の利用者のもの、NaaS と HaaS）と基盤のサービスは変わらない
// 3. 持ち主の再起動 →「再起動中」→ running に戻る → NetBox（HaaS は Headscale）がまた応え、データが残る。起動の順、かかった時間
// 4. 冷却時間（RESTART_COOLDOWN_SECONDS。開発の既定は 300 秒）：続けて押すと 429 と「あと N 分ほど」。管理者は続けて通る
// 5. 管理者ポータルからの再起動と、ジョブのログの画面（種類「再起動」、段階の行、コンテナの行）
// 6. running 以外では「再起動する」が出ず、確認の画面を開いても送っても進まない（承認待ちのインスタンスで確かめる。構築しないので
//    速い組の別の試験にしてある）
// 7. 再起動の途中は「再起動の順番待ち」「再起動中」と出る（active_job_type）。設定の変更（プラグイン）の途中は今までどおり「変更」
//
// 構築ジョブのログ（NaaS）：
// 構築を流し、動いている間に管理者ポータルのインスタンスの詳細 →「ログを見る」→ ログの画面で、段階の行とコンテナのログが出て、
// 開いたまま行が増える。終わったら状態が変わり、続きを取るのが止まる。秘密（管理者の初期パスワード、テナントの DB のパスワード、
// SECRET_KEY、運営のトークン）が画面、続きを取る JSON、MySQL の job_logs のどこにも無い。利用者ポータルとログインしていない
// 要求からは届かない。削除のジョブのログも見られ、インスタンスを消したあとも構築のログが残る。
// 試行の回数の表示が、順番待ちのあいだ「まだ始まっていません」で、動き出すと開いたまま「1 回目」になる。tenant の
// GET /v1/jobs/{id}/logs の各行に attempt があり、JSON は < と & をエスケープしない。コンテナの行の本文の先頭に docker の
// 時刻が残らない。設定の変更（プラグインを足す）では、作り直した netbox のログは出て、作り直さない postgres と redis は出ない。
//
// 実際にインスタンスを構築する試験は遅い組（タグ @slow。make e2e-slow）、承認待ちだけを使う試験は速い組（make e2e-fast）。
// provisioner と haas-provisioner が動いていないときは、遅い組の試験を skip する。
import type { Page } from "@playwright/test";
import { test, expect, haasProvisionerAvailable, MIN, haasRequest, waitHaasStatus, haasAdminApprove, createHsUser, createPreAuthKey, tabURL } from "../helpers/haas";
import { provisionerAvailable } from "../helpers/fixtures";
import { adminLogin, haasLogin, login, signupVerified } from "../helpers/auth";
import { ADMIN_URL, HAAS_URL, USER_URL, haasTenantURL, newHeadscaleId, newNetboxId, tenantURL } from "../helpers/env";
import { credentialsIn, waitForMail } from "../helpers/mailpit";
import { adminApprove, confirmDelete, csrfOf, expectFlash, requestInstance, statusBadge } from "../helpers/portal";
import {
  PollRecorder, type Secret, attemptsField, attemptsInRows, containerSources, duplicateLogRows, expectTenantJSONShape, followProcesses,
  jobLinks, jobLogCounts, jobLogRowsContaining, jobStatusOf, leakedIn, logCount, markPage, naasTenantSecrets, newJobLink,
  nonTextElementsInMessages, operatorSecrets, readAllPolls, shownLines, stillSamePage, tenantJobLogs, tenantJobLogsStatus,
  timestampedContainerRows, note,
} from "../helpers/joblog";
import {
  type Db, describeRestarted, diff, eventTypes, expectOnlyProjectRestarted, inProject, instanceRecord, latestJobLink,
  postRestart, pressRestart, restartJobs, seconds, snapshot, tenantProjects, watchedProjects,
  expectRestartWording, expectReconfigureWording, updatingWording, badgeLabelsWhileUpdating,
} from "../helpers/restart";
import { shoot } from "../helpers/shots";


/** 詳細の画面（base は USER_URL・HAAS_URL・ADMIN_URL か ADMIN_URL/haas）を読み直しながら、状態が want になるまで待つ。 */
async function waitStatusAt(page: Page, detailURL: string, want: string, timeout: number) {
  // やり直し（画面の移動がぶつかった、など）が続いたまま時間切れになったときに原因が見えるよう、最後の例外を覚えておく
  let lastRetry = "";
  try {
    await expect
      .poll(
        async () => {
          let s: string | null;
          try {
            const res = await page.goto(detailURL);
            if (res?.status() === 404) return "deleted";
            s = await statusBadge(page).getAttribute("data-status", { timeout: 5_000 });
          } catch (e) {
            if (/interrupted by another navigation|net::ERR_ABORTED|Execution context was destroyed|Timeout/.test(String(e))) {
              lastRetry = String(e).split("\n")[0];
              return "retry";
            }
            throw e;
          }
          if (s === "failed" && want !== "failed") throw new Error(`失敗しました（${detailURL}）`);
          return s;
        },
        { timeout, intervals: [2_000] },
      )
      .toBe(want);
  } catch (e) {
    if (lastRetry && e instanceof Error) e.message += `\n最後にやり直したときの例外: ${lastRetry}`;
    throw e;
  }
}

/** NetBox の API で書き込みのできるトークンを発行し、Authorization の値を返す。 */
async function netboxAuth(page: Page, base: string, username: string, password: string): Promise<string> {
  const r = await page.request.post(`${base}/api/users/tokens/provision/`, {
    headers: { Accept: "application/json" },
    data: { username, password, write_enabled: true, description: "e2e restart" },
  });
  expect(r.status()).toBe(201);
  const tok = (await r.json()) as { version?: number; key?: string; token?: string };
  return tok.version === 2 && tok.key ? `Bearer nbt_${tok.key}.${tok.token}` : `Token ${tok.token}`;
}

/** 404 の応答か（他人のもの・見つからないもの）。 */
async function expect404(p: Promise<{ status(): number }>, what: string) {
  expect((await p).status(), what).toBe(404);
}

/** 再起動を受け付けていないこと（状態、ジョブ、履歴が前と同じ）。 */
function expectUntouched(db: Db, id: string, before: ReturnType<typeof instanceRecord>, what: string) {
  expect(instanceRecord(db, id), `${what}：状態・ジョブ・履歴が変わった`).toEqual(before);
}

/** ログの画面の文字（innerText）と HTML、いまの JSON の全部に、秘密が無いことを確かめる。 */
async function expectNoSecrets(page: Page, statusPath: string, secrets: Secret[], polls?: PollRecorder) {
  expect(leakedIn(await page.locator("body").innerText(), secrets), "ログの画面の文字に秘密がある").toEqual([]);
  expect(leakedIn(await page.content(), secrets), "ログの画面の HTML に秘密がある").toEqual([]);
  expect(leakedIn((await readAllPolls(page, statusPath)).text, secrets), "続きを取る JSON に秘密がある").toEqual([]);
  if (polls) {
    await polls.settle();
    expect(leakedIn(polls.bodies.join("\n"), secrets), "画面が受け取った JSON に秘密がある").toEqual([]);
  }
}

test("再起動と構築ジョブのログ（NaaS）：構築・設定の変更・削除のログが見え、他人は再起動できず、再起動はそのインスタンスのコンテナだけを起動し直す（NaaS と HaaS）", { tag: "@slow" }, async ({ browser, track, haasTrack }) => {
  test.skip(!provisionerAvailable() || !haasProvisionerAvailable(), "provisioner か haas-provisioner が動いていないため skip");
  test.setTimeout(90 * MIN);
  // 試験の始まりにあったテナント（ほかの人のもの）。最後まで何も変わらないことを見張る
  const start = snapshot();
  const preexisting = tenantProjects(start);
  note("始まりにあったテナント", preexisting.join(", ") || "なし");

  const ctxA = await browser.newContext();
  const ctxB = await browser.newContext();
  const ctxAdmin = await browser.newContext();
  const ctxAnon = await browser.newContext();
  try {
    const pa = await ctxA.newPage();
    const pb = await ctxB.newPage();
    const adm = await ctxAdmin.newPage();
    const anon = await ctxAnon.newPage();
    const A = await signupVerified(pa, "rsa");
    const B = await signupVerified(pb, "rsb");
    await login(pa, A);
    await haasLogin(pa, A);
    await login(pb, B);
    await haasLogin(pb, B);
    await adminLogin(adm);

    // ---- 準備：A と B の HaaS（稼働中）、A の NaaS（承認から構築の終わりまでを、管理者ポータルの構築ジョブのログで見る）----
    // HaaS の構築は NaaS と別の順番待ちなので、NaaS の構築を待つあいだに終わる
    const hsA = newHeadscaleId("rsa");
    const haasA = await haasRequest(pa, hsA);
    haasTrack(haasA, hsA);
    await haasAdminApprove(adm, haasA);
    const hsB = newHeadscaleId("rsb");
    const haasB = await haasRequest(pb, hsB);
    haasTrack(haasB, hsB);
    await haasAdminApprove(adm, haasB);
    const nb = newNetboxId("rs");
    const naasId = await requestInstance(pa, nb);
    track(naasId, nb);
    // 構築ジョブのログの確かめ（もとは job-log.spec.ts の試験）は、利用者を page、管理者を admin の名前で書いている
    const page = pa;
    const admin = adm;
    const user = A;
    const id = naasId;
    const netboxId = nb;
    let jobId = "";
    const statusPath = () => `/jobs/${jobId}/logs/status`;

    await test.step("承認すると、インスタンスの詳細に動いているジョブが出て、「ログを見る」でログの画面へ行ける", async () => {
      await adminApprove(admin, id);
      const links = await jobLinks(admin, `/instances/${id}`, "/jobs/");
      expect(links.length).toBe(1);
      const current = admin.getByTestId("job-current");
      await expect(current).toBeVisible();
      await shoot(admin, "admin-instance-job-current");
      jobId = links[0].split("/").pop()!;
      await expect(current.locator(`a[href="/jobs/${jobId}"]`)).toBeVisible();
    });

    await test.step("NaaS の順番待ちの画面（/jobs）：左の帯の「順番待ち」から開け、構築中のインスタンスが並び、「ログを見る」でログの画面へ行ける", async () => {
      const qpolls = new PollRecorder(admin, "/jobs/status");
      await admin.locator('nav a[href="/jobs"]').first().click();
      await expect(admin).toHaveURL(`${ADMIN_URL}/jobs`);
      await expect(admin.locator('nav a[href="/jobs"][aria-current="page"]')).toHaveCount(1);
      const row = admin.locator('[data-testid="jobs-table"] tr', { has: admin.locator(`a[href="/instances/${id}"]`) });
      await expect(row).toHaveCount(1);
      await expect(admin.locator("body")).toHaveAttribute("data-poll-url", "/jobs/status");
      // 5 秒ごとに /jobs/status を取り直す
      await expect.poll(() => qpolls.requests.length, { timeout: 15_000, intervals: [1_000] }).toBeGreaterThanOrEqual(2);
      const gaps = qpolls.requests.slice(1).map((r, i) => r.at - qpolls.requests[i].at);
      note("jobs-status-poll", `/jobs/status の間隔（ミリ秒）：${gaps.join(", ")}`);
      expect(gaps.every((g) => g >= 4_000)).toBe(true);
      const st = await admin.request.get(`${ADMIN_URL}/jobs/status`, { headers: { Accept: "application/json" } });
      expect(st.status()).toBe(200);
      await shoot(admin, "admin-jobs");
      await row.locator(`a[href="/jobs/${jobId}"]`).click();
      await expect(admin).toHaveURL(`${ADMIN_URL}/jobs/${jobId}`);
    });

    const polls = new PollRecorder(admin);
    let initial = 0;
    await test.step("ログの画面：ジョブは動いていて、開いたまま行が増える。試行の回数の表示も開いたまま変わる", async () => {
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", /^(queued|running)$/);
      await expect(admin.getByTestId("job-meta")).toContainText(jobId);
      await expect(admin.locator("[data-log-note]")).toBeVisible();
      await markPage(admin);
      const firstStatus = await jobStatusOf(admin).getAttribute("data-job-status");
      const firstAttempts = ((await attemptsField(admin).textContent()) ?? "").trim();
      initial = await logCount(admin);
      if (firstStatus === "queued") {
        // 順番を待っているあいだは「まだ始まっていません」
        expect(firstAttempts).toBe("まだ始まっていません");
        await shoot(admin, "admin-job-log-queued");
      } else {
        note("not-verified", `NaaS：ログの画面を開いたときにはジョブが動き出していた（${firstStatus}、${firstAttempts}）`);
      }
      // provisioner はジョブを 1 つずつ処理するので、ほかの試験の構築の後ろで順番を待つことがある
      await expect.poll(() => logCount(admin), { timeout: 25 * MIN, intervals: [1_000, 2_000] }).toBeGreaterThan(initial);
      // 動き出すと、開いたまま「1 回目」になる
      await expect(attemptsField(admin)).toHaveText("1 回目");
      expect(await stillSamePage(admin), "画面が読み直された").toBe(true);
      if (firstStatus === "queued") note("verified", "NaaS：試行の回数の表示が、開いたまま「まだ始まっていません」→「1 回目」に変わった");
      // 増えたのは続きを取った JSON による（読み直していない）
      await polls.settle();
      expect(polls.withLines).toBeGreaterThan(0);
      expect(admin.url()).toBe(`${ADMIN_URL}/jobs/${jobId}`);
    });

    await test.step("段階の行（image、up、wait_healthy）と、コンテナのログ（netbox、postgres）が出る", async () => {
      await expect
        .poll(async () => {
          const ls = await shownLines(admin);
          const starts = new Set(ls.filter((l) => !l.container && l.kind === "start").map((l) => l.stage));
          const srcs = new Set(ls.filter((l) => l.container).map((l) => l.source));
          return ["image", "up", "wait_healthy"].every((s) => starts.has(s)) && srcs.has("netbox") && srcs.has("postgres");
        }, { timeout: 15 * MIN, intervals: [2_000] })
        .toBe(true);
      const ls = await shownLines(admin);
      // 段階の始まりの行には印（開始）が付く（色だけに頼らない）
      expect(ls.find((l) => l.stage === "image" && l.kind === "start")?.message).toMatch(/^開始/);
      // compose の出力が出る
      expect(ls.some((l) => !l.container && l.stage === "up" && l.source === "compose")).toBe(true);
    });

    await test.step("上へ戻して読んでいる間は、行が増えても下へ送られない。「いちばん下へ移動する」で戻る", async () => {
      const box = admin.locator("[data-log-box]");
      await expect.poll(() => box.evaluate((b) => b.scrollHeight - b.clientHeight), { timeout: 5 * MIN, intervals: [1_000] }).toBeGreaterThan(200);
      // いちばん下を見ている（追っている）
      await expect.poll(() => box.evaluate((b) => b.scrollHeight - b.scrollTop - b.clientHeight)).toBeLessThan(24);
      // 画面の大きさを変えても（位置が動いただけで、利用者は枠を動かしていない）追う状態を保つ
      await admin.setViewportSize({ width: 390, height: 700 });
      await admin.waitForTimeout(600);
      await admin.setViewportSize({ width: 1440, height: 900 });
      await expect.poll(() => box.evaluate((b) => b.scrollHeight - b.scrollTop - b.clientHeight)).toBeLessThan(24);
      await expect(admin.locator("[data-log-jump]")).toBeHidden();
      // 利用者がホイールで上へ戻すと、追うのをやめる（スクリプトで scrollTop を変えただけでは、利用者の操作とみなさない）
      await box.hover();
      await admin.mouse.wheel(0, -1_000_000);
      await expect.poll(() => box.evaluate((b) => b.scrollTop)).toBeLessThan(5);
      await expect(admin.locator("[data-log-jump]")).toBeVisible();
      const before = await logCount(admin);
      let grew = false;
      await expect
        .poll(async () => {
          grew = (await logCount(admin)) > before + 3;
          return grew || (await jobStatusOf(admin).getAttribute("data-job-status")) === "succeeded";
        }, { timeout: 5 * MIN, intervals: [1_000] })
        .toBe(true);
      if (!grew) note("not-verified", "上へ戻している間に行が増えなかった");
      expect(await box.evaluate((b) => b.scrollTop)).toBeLessThan(5);
      await admin.locator("[data-log-jump]").click();
      await expect.poll(() => box.evaluate((b) => b.scrollHeight - b.scrollTop - b.clientHeight)).toBeLessThan(24);
      await expect(admin.locator("[data-log-jump]")).toBeHidden();
    });

    await test.step("「コンテナのログを表示する」を外すとコンテナの行が隠れ、付け直すと戻る", async () => {
      const toggle = admin.locator("#show-container");
      await expect(toggle).toBeChecked();
      await toggle.uncheck();
      let ls = await shownLines(admin);
      expect(ls.filter((l) => l.container && l.visible)).toHaveLength(0);
      expect(ls.filter((l) => !l.container && l.visible).length).toBeGreaterThan(0);
      await shoot(admin, "admin-job-log-steps-only");
      await toggle.check();
      ls = await shownLines(admin);
      expect(ls.filter((l) => l.container && l.visible).length).toBeGreaterThan(0);
      if ((await jobStatusOf(admin).getAttribute("data-job-status")) === "running") await shoot(admin, "admin-job-log-running");
    });

    await test.step("終わると状態が完了に変わり、続きを取るのが止まる（読み直さずに）", async () => {
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 20 * MIN });
      await expect(admin.locator("[data-log-note-text]")).toHaveText("ジョブが終わりました");
      await expect(admin.locator('[data-job-field="finished"]')).not.toHaveText("—");
      const t = Date.now();
      await admin.waitForTimeout(7_000);
      expect(polls.since(t), "終わったあとも続きを取っている").toBe(0);
      const ls = await shownLines(admin);
      const ends = new Set(ls.filter((l) => !l.container && l.kind === "end").map((l) => l.stage));
      for (const s of ["image", "up", "wait_healthy"]) expect(ends, `stage ${s} の終わりの行`).toContain(s);
      expect(ls.some((l) => l.message.includes("ジョブが終わった"))).toBe(true);
      expect(ls.filter((l) => l.kind === "error")).toHaveLength(0);
      expect(await nonTextElementsInMessages(admin)).toBe(0);
      await shoot(admin, "admin-job-log-done");
    });

    await test.step("終わったあと、provisioner の中にこのテナントのログを追うプロセスが残っていない", async () => {
      await expect.poll(() => followProcesses("provisioner", `naas-t-${netboxId}`), { timeout: 5_000 }).toBe(0);
    });

    let secrets: Secret[] = [];
    await test.step("管理者の初期パスワード、テナントの秘密、運営の秘密が、画面にも JSON にも job_logs にも無い", async () => {
      const mail = await waitForMail(user.email, "instance_ready", { contains: netboxId, timeout: 2 * MIN });
      const cred = credentialsIn(mail.text, tenantURL(netboxId));
      secrets = [{ name: "初期パスワード（メール）", value: cred.password }, ...naasTenantSecrets(netboxId), ...operatorSecrets()];
      // admin.json の初期パスワードは、通知したあと provisioner が消す。メールの値で照らす
      expect(secrets.map((s) => s.name)).toEqual(expect.arrayContaining(["secrets.json:postgres_password", "secrets.json:redis_password", "secrets.json:secret_key"]));
      await expectNoSecrets(admin, statusPath(), secrets, polls);
      // 読み直した（サーバーで描いた）画面にも無い
      await admin.goto(`${ADMIN_URL}/jobs/${jobId}`);
      await expect(admin.locator("[data-log-box]")).not.toHaveAttribute("data-log-url");
      await expectNoSecrets(admin, statusPath(), secrets);
      const rows = jobLogRowsContaining("naas_tenant", secrets);
      expect(Object.entries(rows).filter(([, n]) => n > 0).map(([k]) => k), "job_logs に秘密がある").toEqual([]);
    });

    await test.step("続きの経路：after が 2^31−1 を超えると 400、範囲内なら 200", async () => {
      const big = await admin.request.get(`${ADMIN_URL}${statusPath()}?after=2147483648`, { headers: { Accept: "application/json" } });
      expect(big.status()).toBe(400);
      expect(await big.text()).toContain("invalid_after");
      const max = await admin.request.get(`${ADMIN_URL}${statusPath()}?after=2147483647`, { headers: { Accept: "application/json" } });
      expect(max.status()).toBe(200);
      expect(((await max.json()) as { lines: unknown[] }).lines).toHaveLength(0);
    });

    await test.step("tenant の GET /v1/jobs/{id}/logs：各行に attempt（1）があり、< と & をエスケープせず、秘密も無い。コンテナの行の先頭に時刻が無い", async () => {
      const t = tenantJobLogs("naas", jobId);
      expect(t.lines.length).toBe(jobLogCounts("naas_tenant", [jobId]).perJob[jobId]);
      const special = expectTenantJSONShape(t, 1);
      expect(t.job.attempts).toBe(1);
      expect(leakedIn(t.raw, secrets), "tenant の JSON に秘密がある").toEqual([]);
      // 管理者ポータルのトークンでなければ読めない
      expect(tenantJobLogsStatus("naas", jobId, "user")).toBe(403);
      // 本文の先頭に docker の --timestamps の時刻が残っていない（時刻は ts に移す）
      const containerLines = t.lines.filter((l) => l.stream === "container");
      expect(containerLines.length).toBeGreaterThan(0);
      expect(containerLines.filter((l) => /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6,9}(Z|[+-]\d\d:\d\d)/.test(l.message))).toHaveLength(0);
      expect(timestampedContainerRows("naas_tenant", [jobId])).toBe(0);
      // 画面の行にも、ポータルの JSON の行にも attempt がある
      const poll = JSON.parse((await (await admin.request.get(`${ADMIN_URL}${statusPath()}?after=0`, { headers: { Accept: "application/json" } })).text())) as { lines: { attempt?: number }[] };
      expect(poll.lines.length).toBeGreaterThan(0);
      expect(poll.lines.every((l) => l.attempt === 1)).toBe(true);
      const dup = duplicateLogRows("naas_tenant", jobId);
      note("naas-provision-rows", `行 ${t.lines.length}（container ${containerLines.length}）、< > & を含む行 ${special}、試行ごと ${JSON.stringify(attemptsInRows("naas_tenant", jobId))}、同じ source・ts・本文の組 ${dup.all}（container ${dup.container}）、出どころ ${JSON.stringify(containerSources("naas_tenant", jobId))}`);
      expect(dup.container).toBe(0);
    });

    await test.step("利用者ポータルからは、ログの画面にも続きを取る経路にも届かない（404）", async () => {
      for (const p of [`/jobs/${jobId}`, `/jobs/${jobId}/logs/status`, `/jobs/${jobId}/logs/status?after=0`, `/haas/jobs/${jobId}`, "/jobs", "/jobs/status"]) {
        expect((await page.request.get(`${USER_URL}${p}`, { maxRedirects: 0 })).status(), p).toBe(404);
        expect((await page.request.get(`${USER_URL}${p}`, { maxRedirects: 0, headers: { Accept: "application/json" } })).status(), p).toBe(404);
      }
      await page.goto(`${USER_URL}/instances/${id}`);
      expect(await page.content()).not.toContain("/jobs/");
      await expect(page.getByTestId("job-history")).toHaveCount(0);
    });

    await test.step("ログインしていないと、管理者ポータルのログの画面にも続きを取る経路にも届かない", async () => {
      const anon = await browser.newContext();
      try {
        const r = await anon.request.get(`${ADMIN_URL}/jobs/${jobId}`, { maxRedirects: 0 });
        expect([302, 303]).toContain(r.status());
        expect(r.headers()["location"]).toMatch(/^\/login(\?|$)/);
        const j = await anon.request.get(`${ADMIN_URL}${statusPath()}?after=0`, { maxRedirects: 0, headers: { Accept: "application/json" } });
        expect(j.status()).toBe(401);
        expect(await j.text()).not.toContain("stage");
        // 順番待ちの画面は /login へ転送、/jobs/status（JSON）は 401
        const q = await anon.request.get(`${ADMIN_URL}/jobs`, { maxRedirects: 0 });
        expect([302, 303]).toContain(q.status());
        expect(q.headers()["location"]).toMatch(/^\/login(\?|$)/);
        const qs = await anon.request.get(`${ADMIN_URL}/jobs/status`, { maxRedirects: 0, headers: { Accept: "application/json" } });
        expect(qs.status()).toBe(401);
        const h = await anon.request.get(`${ADMIN_URL}${statusPath()}`, { maxRedirects: 0 });
        expect([302, 303, 401]).toContain(h.status());
        expect(await h.text()).not.toContain("wait_healthy");
      } finally {
        await anon.close();
      }
    });

    // ---- 再起動の確かめ（構築が終わり、稼働中になってから）----
    const naasDetail = `${USER_URL}/instances/${naasId}`;
    const haasDetail = `${HAAS_URL}/instances/${haasA}`;
    const projN = `naas-t-${nb}`;
    const projHA = `haas-t-${hsA}`;
    const projHB = `haas-t-${hsB}`;
    const base = tenantURL(nb);
    const hsBase = haasTenantURL(hsA);

    await waitHaasStatus(pa, haasA, "running", 5 * MIN);
    await waitHaasStatus(pb, haasB, "running", 5 * MIN);
    await waitStatusAt(pa, naasDetail, "running", 20 * MIN);

    // HaaS のデータ（ユーザーと事前認証キー）と、NaaS のデータ（タグ）を作っておく
    await createHsUser(pa, haasA, "alice");
    await createPreAuthKey(pa, haasA, { user: "alice", reusable: true });
    const mail = await waitForMail(A.email, "instance_ready", { contains: nb, timeout: 2 * MIN });
    const cred = credentialsIn(mail.text, base);
    const auth = await netboxAuth(pa, base, cred.username, cred.password);
    const slug = `e2e-restart-${nb.slice(-8)}`;
    const tagRes = await pa.request.post(`${base}/api/extras/tags/`, { headers: { Authorization: auth, Accept: "application/json" }, data: { name: slug, slug } });
    expect(tagRes.status()).toBe(201);

    const watched = watchedProjects([...preexisting, projN, projHA, projHB]);

    await test.step("稼働中の詳細に「再起動する」が出て、確認の画面が開ける（NaaS、HaaS、管理者）", async () => {
      await pa.goto(naasDetail);
      await expect(pa.getByTestId("restart-link")).toHaveAttribute("href", `/instances/${naasId}/restart`);
      await pa.getByTestId("restart-link").click();
      await expect(pa).toHaveURL(`${naasDetail}/restart`);
      await expect(pa.getByTestId("restart-confirm")).toContainText("データは消えません");
      await shoot(pa, "restart-user-confirm");
      await pa.goto(haasDetail);
      await expect(pa.getByTestId("restart-link")).toHaveAttribute("href", `/instances/${haasA}/restart`);
      await pa.goto(`${haasDetail}/restart`);
      await expect(pa.getByTestId("restart-confirm")).toContainText("すでにつながっている端末どうしの通信は続きます");
      await shoot(pa, "restart-haas-confirm");
      await adm.goto(`${ADMIN_URL}/instances/${naasId}`);
      await expect(adm.getByTestId("restart-link")).toHaveAttribute("href", `/instances/${naasId}/restart`);
      await adm.goto(`${ADMIN_URL}/haas/instances/${haasA}`);
      await expect(adm.getByTestId("restart-link")).toHaveAttribute("href", `/haas/instances/${haasA}/restart`);
      // B は自分の HaaS の確認の画面なら開ける（404 は持ち主で決まる）
      expect((await pb.goto(`${HAAS_URL}/instances/${haasB}/restart`))?.status()).toBe(200);
    });

    await test.step("他人（B）は A のインスタンスを再起動できない：GET も、B の正しい CSRF 付きの POST も 404。ID を入れ替えても 404", async () => {
      const recN = instanceRecord("naas_tenant", naasId);
      const recH = instanceRecord("haas_tenant", haasA);
      expect(recN.status).toBe("running");
      expect(recH.status).toBe("running");
      const snap0 = snapshot();
      await pb.goto(`${USER_URL}/instances`);
      const csrfBN = await csrfOf(pb);
      await pb.goto(`${HAAS_URL}/instances`);
      const csrfBH = await csrfOf(pb);
      await pa.goto(`${USER_URL}/instances`);
      const csrfAN = await csrfOf(pa);
      await pa.goto(`${HAAS_URL}/instances`);
      const csrfAH = await csrfOf(pa);
      expect(csrfBN).not.toBe("");
      expect(csrfBH).not.toBe("");

      // B → A の NaaS と HaaS
      await expect404(pb.request.get(`${naasDetail}/restart`, { maxRedirects: 0 }), "B: GET NaaS の確認の画面");
      await expect404(postRestart(pb, `${naasDetail}/restart`, csrfBN), "B: POST NaaS");
      await expect404(pb.request.get(`${haasDetail}/restart`, { maxRedirects: 0 }), "B: GET HaaS の確認の画面");
      await expect404(postRestart(pb, `${haasDetail}/restart`, csrfBH), "B: POST HaaS");
      // 画面としても 404 が出る
      expect((await pb.goto(`${naasDetail}/restart`))?.status()).toBe(404);
      await expect(pb.getByTestId("restart-confirm")).toHaveCount(0);
      await shoot(pb, "restart-user-other-404");
      expect((await pb.goto(`${haasDetail}/restart`))?.status()).toBe(404);
      await expect(pb.getByTestId("restart-confirm")).toHaveCount(0);
      // ID の入れ替え：NaaS の ID を HaaS の経路に、HaaS の ID を NaaS の経路に（B でも、持ち主の A でも）
      for (const [p, cn, ch, who] of [[pb, csrfBN, csrfBH, "B"], [pa, csrfAN, csrfAH, "A"]] as const) {
        await expect404(p.request.get(`${HAAS_URL}/instances/${naasId}/restart`, { maxRedirects: 0 }), `${who}: GET HaaS の経路に NaaS の ID`);
        await expect404(postRestart(p, `${HAAS_URL}/instances/${naasId}/restart`, ch), `${who}: POST HaaS の経路に NaaS の ID`);
        await expect404(p.request.get(`${USER_URL}/instances/${haasA}/restart`, { maxRedirects: 0 }), `${who}: GET NaaS の経路に HaaS の ID`);
        await expect404(postRestart(p, `${USER_URL}/instances/${haasA}/restart`, cn), `${who}: POST NaaS の経路に HaaS の ID`);
      }
      // 管理者ポータルでも、製品の取り違えは 404
      await adm.goto(`${ADMIN_URL}/instances`);
      const csrfAdm = await csrfOf(adm);
      await expect404(adm.request.get(`${ADMIN_URL}/haas/instances/${naasId}/restart`, { maxRedirects: 0 }), "管理者: GET HaaS の経路に NaaS の ID");
      await expect404(postRestart(adm, `${ADMIN_URL}/haas/instances/${naasId}/restart`, csrfAdm), "管理者: POST HaaS の経路に NaaS の ID");
      await expect404(adm.request.get(`${ADMIN_URL}/instances/${haasA}/restart`, { maxRedirects: 0 }), "管理者: GET NaaS の経路に HaaS の ID");
      await expect404(postRestart(adm, `${ADMIN_URL}/instances/${haasA}/restart`, csrfAdm), "管理者: POST NaaS の経路に HaaS の ID");
      // CSRF トークンなしの POST は 403（B）
      expect((await postRestart(pb, `${naasDetail}/restart`, undefined)).status()).toBe(403);
      // 未ログイン：GET はログインへ。POST は通らない（CSRF で 403 か、ログインへ）
      for (const u of [`${naasDetail}/restart`, `${haasDetail}/restart`]) {
        const r = await anon.request.get(u, { maxRedirects: 0 });
        expect(r.status(), `未ログイン GET ${u}`).toBe(303);
        expect(r.headers()["location"]).toBe(`/login?next=${encodeURIComponent(new URL(u).pathname)}`);
        const p = await postRestart(anon, u, "x");
        expect([303, 403], `未ログイン POST ${u}: ${p.status()}`).toContain(p.status());
        if (p.status() === 303) expect(p.headers()["location"]).toMatch(/^\/login/);
      }
      // provisioner が誤って積まれたジョブを取りに行けるだけ待ってから、何も変わっていないことを確かめる
      await pa.waitForTimeout(10_000);
      expectUntouched("naas_tenant", naasId, recN, "NaaS");
      expectUntouched("haas_tenant", haasA, recH, "HaaS");
      const d = diff(snap0, snapshot());
      const changed = d.restarted.filter((r) => watched.has(r.after.project));
      note("他人の POST の前後で StartedAt が変わったコンテナ（見張っているもの）", changed.map((r) => r.after.name).join(", ") || "なし");
      expect(changed.map((r) => r.after.name)).toEqual([]);
      const mine = [...inProject(snap0, projN), ...inProject(snap0, projHA)].map((c) => `${c.name} ${c.id.slice(0, 12)} ${c.startedAt}`).sort();
      note("A のコンテナの StartedAt（他人の POST の前後で同じ）", mine.join("\n"));
    });

    let naasRestartSec = 0;
    await test.step("A が NaaS を再起動する：再起動中 → 稼働中。変わったのはそのテナントのコンテナだけで、データが残る", async () => {
      const before = snapshot();
      const t0 = Date.now();
      expect(await pressRestart(pa, naasDetail)).toBe(303);
      await expect(pa).toHaveURL(naasDetail);
      await expectFlash(pa, "restarting");
      await expect(statusBadge(pa)).toHaveAttribute("data-status", "updating");
      await expect(pa.getByTestId("restart-link")).toHaveCount(0);
      // 再起動の途中の表示（利用者の詳細、管理者の詳細と一覧）
      await expectRestartWording(pa, { section: true });
      note("NaaS の再起動の途中の表示（利用者）", JSON.stringify(await updatingWording(pa)));
      await adm.goto(`${ADMIN_URL}/instances/${naasId}`);
      await expectRestartWording(adm, { section: false });
      await adm.goto(`${ADMIN_URL}/instances`);
      await expect(adm.locator(`tr:has(a[href="/instances/${naasId}"]) [data-status]`).first()).toHaveText(/^(再起動の順番待ち|再起動中)$/);
      await shoot(pa, "restart-user-updating");
      expect(instanceRecord("naas_tenant", naasId).restarts).toBe(1);

      // 再起動中は「再起動する」が出ず、確認の画面を開いても送っても進まない（ジョブは 1 つのまま）
      await pa.goto(`${naasDetail}/restart`);
      await expect(pa).toHaveURL(naasDetail);
      await expectFlash(pa, "invalid_state");
      const csrf = await csrfOf(pa);
      const r = await postRestart(pa, `${naasDetail}/restart`, csrf);
      expect(r.status()).toBe(303);
      expect(r.headers()["location"]).toBe(`/instances/${naasId}`);
      await adm.goto(`${ADMIN_URL}/instances/${naasId}/restart`);
      await expect(adm).toHaveURL(`${ADMIN_URL}/instances/${naasId}`);
      await expectFlash(adm, "invalid_state");
      expect(instanceRecord("naas_tenant", naasId).restarts).toBe(1);

      // 終わるまでのバッジの移り変わり：順番待ちのあとは「再起動中」（「変更」は出ない）
      const labels = await badgeLabelsWhileUpdating(pa, naasDetail, 15 * MIN);
      note("NaaS の再起動のあいだのバッジ（出た順）", labels.join(" → "));
      expect(labels).toContain("再起動中");
      for (const l of labels) expect(l).toMatch(/^(再起動の順番待ち|再起動中)$/);
      await waitStatusAt(pa, naasDetail, "running", 15 * MIN);
      naasRestartSec = (Date.now() - t0) / 1000;
      const after = snapshot();
      const d = expectOnlyProjectRestarted(before, after, projN, watched);
      note("NaaS の再起動で StartedAt が変わったコンテナ（全部）", describeRestarted(d));
      note("NaaS の再起動の前後で増えた・消えたコンテナ", [...d.added.map((c) => `+${c.name}`), ...d.removed.map((c) => `-${c.name}`)].join(", ") || "なし");

      // 起動の順：postgres と redis → netbox → netbox-worker（と mcp）
      const at = (svc: string) => Date.parse(inProject(after, projN).find((c) => c.name.endsWith(`-${svc}-1`))?.startedAt ?? "");
      note("NaaS の起動の順（StartedAt）", ["postgres", "redis", "netbox", "netbox-worker", "mcp"].map((s) => `${s} ${new Date(at(s)).toISOString()}`).join("\n"));
      expect(at("netbox")).toBeGreaterThanOrEqual(at("postgres"));
      expect(at("netbox")).toBeGreaterThanOrEqual(at("redis"));
      expect(at("netbox-worker")).toBeGreaterThanOrEqual(at("netbox"));

      // NetBox がまた応え、再起動の前に作ったタグと、前に発行したトークンが使える
      expect((await pa.request.get(`${base}/login/`)).status()).toBe(200);
      const tags = await pa.request.get(`${base}/api/extras/tags/?slug=${slug}`, { headers: { Authorization: auth, Accept: "application/json" } });
      expect(tags.status()).toBe(200);
      expect(((await tags.json()) as { count: number }).count).toBe(1);
      const [job] = restartJobs("naas_tenant", naasId);
      expect(job.status).toBe("succeeded");
      expect(job.attempts).toBe(1);
      note("NaaS の再起動にかかった時間", `押してから稼働中の表示まで ${naasRestartSec.toFixed(1)} 秒、ジョブの待ち ${seconds(job.createdAt, job.startedAt).toFixed(1)} 秒、ジョブの実行 ${seconds(job.startedAt, job.finishedAt).toFixed(1)} 秒`);
      note("NaaS の履歴（古い順）", eventTypes("naas_tenant", naasId).join(", "));
    });

    await test.step("続けて押すと 429 で「あと N 分ほど」が出て、ジョブは積まれない（NaaS）", async () => {
      const rec = instanceRecord("naas_tenant", naasId);
      expect(await pressRestart(pa, naasDetail)).toBe(429);
      await expect(pa.getByTestId("form-message")).toHaveAttribute("data-code", "restart_cooldown");
      await expect(pa.getByTestId("form-message")).toContainText(/あと [1-5] 分ほどで再起動できます/);
      await expect(pa.getByTestId("restart-confirm")).toBeVisible();
      await shoot(pa, "restart-user-cooldown");
      expectUntouched("naas_tenant", naasId, rec, "冷却時間");
    });

    await test.step("管理者は冷却時間のうちでも再起動でき、ジョブのログの画面に種類「再起動」、段階の行、コンテナの行が出る（NaaS）", async () => {
      const before = snapshot();
      await adm.goto(`${ADMIN_URL}/instances/${naasId}`);
      await expect(adm.getByTestId("restart-link")).toBeVisible();
      await shoot(adm, "restart-admin-instance");
      expect(await pressRestart(adm, `${ADMIN_URL}/instances/${naasId}`)).toBe(303);
      await expectFlash(adm, "restarting");
      await waitStatusAt(adm, `${ADMIN_URL}/instances/${naasId}`, "running", 15 * MIN);
      const d = expectOnlyProjectRestarted(before, snapshot(), projN, watched);
      note("管理者の NaaS の再起動で StartedAt が変わったコンテナ", describeRestarted(d));
      expect(restartJobs("naas_tenant", naasId).map((j) => j.status)).toEqual(["succeeded", "succeeded"]);
      // 管理者の再起動のあとも、利用者は冷却時間のうち
      expect(await pressRestart(pa, naasDetail)).toBe(429);

      const link = await latestJobLink(adm, `/instances/${naasId}`, "/jobs/");
      expect(link).toMatch(/^\/jobs\/[0-9A-Z]{26}$/);
      await adm.goto(`${ADMIN_URL}${link}`);
      await expect(adm.locator(".inst-title")).toHaveText("再起動のログ");
      const lines = await shownLines(adm);
      const stages = [...new Set(lines.map((l) => l.stage))];
      const sources = [...new Set(lines.filter((l) => l.container).map((l) => l.source))].sort();
      note("NaaS の再起動のジョブのログ", `段階 ${stages.join(", ")} / コンテナの行の出どころ ${sources.join(", ")} / 行数 ${lines.length}`);
      expect(stages).toEqual(expect.arrayContaining(["restart", "wait_healthy"]));
      expect(lines.some((l) => !l.container && l.stage === "restart" && /stop/.test(l.message))).toBe(true);
      expect(lines.some((l) => !l.container && l.stage === "restart" && /start/.test(l.message))).toBe(true);
      expect(sources.length).toBeGreaterThan(0);
      for (const s of sources) expect(["netbox", "netbox-worker", "postgres", "redis", "mcp"]).toContain(s);
      await shoot(adm, "restart-admin-job-log");
      // インスタンスの詳細のジョブの履歴と、履歴（イベント）でも「再起動」と出る
      await adm.goto(`${ADMIN_URL}/instances/${naasId}`);
      await expect(adm.locator(`[data-testid="job-history"] :is(tr, li):has(a[href="${link}"])`).first()).toContainText("再起動");
      await expect(adm.locator("body")).toContainText("再起動の受付");
    });

    let haasRestartSec = 0;
    await test.step("A が HaaS を再起動する：変わったのはそのテナントのコンテナだけで、ユーザーとキーが残る", async () => {
      const before = snapshot();
      const t0 = Date.now();
      expect(await pressRestart(pa, haasDetail)).toBe(303);
      await expect(pa).toHaveURL(haasDetail);
      await expectFlash(pa, "restarting");
      const st = await statusBadge(pa).getAttribute("data-status");
      note("HaaS の再起動を押した直後の状態", st ?? "");
      expect(["updating", "running"]).toContain(st);
      if (st === "updating") {
        // HaaS の再起動は数秒で終わるので、押した直後に読んだ画面（いま開いているもの）で確かめる
        const w = await updatingWording(pa);
        note("HaaS の再起動の途中の表示", JSON.stringify(w));
        expect(w?.badge).toMatch(/^(再起動の順番待ち|再起動中)$/);
        expect(w?.job).toBe("restart");
        expect(w?.text).toContain("すでにつながっている端末どうしの通信は続きます");
        await expect(pa.getByTestId("restart-link")).toHaveCount(0);
        await shoot(pa, "restart-haas-updating");
      }
      await waitHaasStatus(pa, haasA, "running", 5 * MIN);
      haasRestartSec = (Date.now() - t0) / 1000;
      const d = expectOnlyProjectRestarted(before, snapshot(), projHA, watched);
      note("HaaS の再起動で StartedAt が変わったコンテナ（全部）", describeRestarted(d));
      expect((await pa.request.get(`${hsBase}/health`)).status()).toBe(200);
      await pa.goto(tabURL(haasA, "users"));
      await expect(pa.locator('[data-testid="users"] a.rowlink', { hasText: "alice" })).toBeVisible();
      await pa.goto(tabURL(haasA, "keys"));
      await expect(pa.locator('[data-testid="keys"] tbody tr')).toHaveCount(1);
      const [job] = restartJobs("haas_tenant", haasA);
      expect(job.status).toBe("succeeded");
      note("HaaS の再起動にかかった時間", `押してから稼働中の表示まで ${haasRestartSec.toFixed(1)} 秒、ジョブの待ち ${seconds(job.createdAt, job.startedAt).toFixed(1)} 秒、ジョブの実行 ${seconds(job.startedAt, job.finishedAt).toFixed(1)} 秒`);
    });

    await test.step("HaaS も続けて押すと 429。管理者は通り、ジョブのログの画面に「再起動」が出る", async () => {
      const rec = instanceRecord("haas_tenant", haasA);
      expect(await pressRestart(pa, haasDetail)).toBe(429);
      await expect(pa.getByTestId("form-message")).toHaveAttribute("data-code", "restart_cooldown");
      await expect(pa.getByTestId("form-message")).toContainText(/あと [1-5] 分ほどで再起動できます/);
      await shoot(pa, "restart-haas-cooldown");
      expectUntouched("haas_tenant", haasA, rec, "HaaS の冷却時間");

      const before = snapshot();
      expect(await pressRestart(adm, `${ADMIN_URL}/haas/instances/${haasA}`)).toBe(303);
      await expectFlash(adm, "restarting");
      await waitStatusAt(adm, `${ADMIN_URL}/haas/instances/${haasA}`, "running", 5 * MIN);
      expectOnlyProjectRestarted(before, snapshot(), projHA, watched);
      const link = await latestJobLink(adm, `/haas/instances/${haasA}`, "/haas/jobs/");
      await adm.goto(`${ADMIN_URL}${link}`);
      await expect(adm.locator(".inst-title")).toHaveText("再起動のログ");
      const lines = await shownLines(adm);
      const stages = [...new Set(lines.map((l) => l.stage))];
      const sources = [...new Set(lines.filter((l) => l.container).map((l) => l.source))];
      note("HaaS の再起動のジョブのログ", `段階 ${stages.join(", ")} / コンテナの行の出どころ ${sources.join(", ")} / 行数 ${lines.length}`);
      expect(stages).toEqual(expect.arrayContaining(["restart", "wait_healthy"]));
      expect(sources).toEqual(["headscale"]);
      await shoot(adm, "restart-admin-haas-job-log");
    });

    await test.step("設定の変更（MCP サーバーの有無）の途中は、今までどおり「変更」と出る（再起動の表示にならない）", async () => {
      await pa.goto(naasDetail);
      const opt = pa.getByTestId("mcp-option");
      const was = await opt.isChecked();
      await opt.setChecked(!was);
      await pa.locator(`form[action="/instances/${naasId}/plugins"] button[type="submit"]`).click();
      await pa.waitForLoadState("domcontentloaded");
      // MCP サーバーだけを変えたときは mcp_updated（プラグインも変えたときは config_updated）
      await expect(pa.getByTestId("flash")).toHaveAttribute("data-flash", /^(mcp_updated|config_updated)$/);
      await expect(statusBadge(pa)).toHaveAttribute("data-status", "updating");
      await expectReconfigureWording(pa, { section: true });
      note("NaaS の設定の変更の途中の表示（利用者）", JSON.stringify(await updatingWording(pa)));
      await adm.goto(`${ADMIN_URL}/instances/${naasId}`);
      await expectReconfigureWording(adm, { section: false });
      const labels = await badgeLabelsWhileUpdating(pa, naasDetail, 15 * MIN);
      note("NaaS の設定の変更のあいだのバッジ（出た順）", labels.join(" → "));
      expect(labels).toContain("変更中");
      for (const l of labels) expect(l).toMatch(/^(変更の順番待ち|変更中)$/);
      await waitStatusAt(pa, naasDetail, "running", 15 * MIN);
      await pa.goto(naasDetail);
      await expect(pa.getByTestId("mcp-option")).toBeChecked({ checked: !was });
    });


    // ---- 設定の変更と削除（構築ジョブのログ。再起動の確かめが終わってから）----
    let reconfId = "";
    await test.step("設定の変更（プラグインを足す）：作り直した netbox のログは出て、作り直さない postgres と redis のログは出ない", async () => {
      const before = await jobLinks(admin, `/instances/${id}`, "/jobs/");
      await page.goto(`${USER_URL}/instances/${id}`);
      const plugin = await page.locator('input[name="plugins"]:not(:checked)').first().getAttribute("value");
      expect(plugin).toBeTruthy();
      await page.locator(`input[name="plugins"][value="${plugin}"]`).check();
      await page.locator(`form[action="/instances/${id}/plugins"] button[type="submit"]`).click();
      await page.waitForLoadState("domcontentloaded");
      // プラグインだけを変えたときは plugins_updated（MCP サーバーも変えると config_updated）
      await expectFlash(page, "plugins_updated");
      const link = await newJobLink(admin, `/instances/${id}`, "/jobs/", before);
      reconfId = link.split("/").pop()!;
      const rpolls = new PollRecorder(admin);
      await admin.goto(`${ADMIN_URL}${link}`);
      await expect(admin.locator(".inst-title")).toContainText("変更");
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 25 * MIN });
      await expect(attemptsField(admin)).toHaveText("1 回目");
      const ls = await shownLines(admin);
      const shown = new Set(ls.filter((l) => l.container).map((l) => l.source));
      const rows = containerSources("naas_tenant", reconfId);
      note("naas-reconfigure-sources", `変更のジョブのコンテナの行の出どころ：${JSON.stringify(rows)}`);
      expect(shown.has("netbox"), "作り直した netbox のログが画面に無い").toBe(true);
      expect(rows["netbox"] ?? 0).toBeGreaterThan(0);
      for (const s of ["postgres", "redis"]) {
        expect(shown.has(s), `作り直していない ${s} のログが画面にある`).toBe(false);
        expect(rows[s] ?? 0, `作り直していない ${s} のログが job_logs にある`).toBe(0);
      }
      expect(ls.filter((l) => l.kind === "error")).toHaveLength(0);
      expect(timestampedContainerRows("naas_tenant", [reconfId])).toBe(0);
      expect(duplicateLogRows("naas_tenant", reconfId).container).toBe(0);
      const t = Date.now();
      await admin.waitForTimeout(5_000);
      expect(rpolls.since(t)).toBe(0);
      expect(followProcesses("provisioner", `naas-t-${netboxId}`)).toBe(0);
      expectTenantJSONShape(tenantJobLogs("naas", reconfId), 1);
      await expectNoSecrets(admin, `/jobs/${reconfId}/logs/status`, secrets, rpolls);
      expect(Object.values(jobLogRowsContaining("naas_tenant", secrets)).every((n) => n === 0)).toBe(true);
    });

    await test.step("削除のジョブのログも見られ、終わると止まる。インスタンスを消したあとも構築のログが残る", async () => {
      const before = await jobLinks(admin, `/instances/${id}`, "/jobs/");
      await confirmDelete(admin, netboxId);
      let destroyLink = "";
      await expect
        .poll(async () => {
          const res = await admin.goto(`${ADMIN_URL}/instances/${id}`);
          if (res?.status() !== 200) return "";
          const now = await admin.locator('[data-testid="job-history"] a[href^="/jobs/"]').evaluateAll((els) => els.map((e) => e.getAttribute("href") ?? ""));
          destroyLink = now.find((h) => !before.includes(h)) ?? "";
          return destroyLink;
        }, { timeout: MIN, intervals: [1_000] })
        .not.toBe("");
      const destroyId = destroyLink.split("/").pop()!;
      const dpolls = new PollRecorder(admin);
      await admin.goto(`${ADMIN_URL}${destroyLink}`);
      await expect(admin.locator(".inst-title")).toContainText("削除");
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 25 * MIN });
      const ls = await shownLines(admin);
      expect(ls.some((l) => l.stage === "down" && l.kind === "start")).toBe(true);
      expect(ls.some((l) => l.stage === "down" && l.kind === "end")).toBe(true);
      const t = Date.now();
      await admin.waitForTimeout(5_000);
      expect(dpolls.since(t)).toBe(0);
      expect(followProcesses("provisioner", `naas-t-${netboxId}`)).toBe(0);
      await expectNoSecrets(admin, `/jobs/${destroyId}/logs/status`, secrets, dpolls);
      await shoot(admin, "admin-job-log-destroy");
      // 構築のログは残る
      const res = await admin.goto(`${ADMIN_URL}/jobs/${jobId}`);
      expect(res?.status()).toBe(200);
      expect(await logCount(admin)).toBeGreaterThan(10);
      expect(Object.values(jobLogRowsContaining("naas_tenant", secrets)).every((n) => n === 0)).toBe(true);
      const counts = jobLogCounts("naas_tenant", [jobId, reconfId, destroyId]);
      note("job-log-rows", `構築 ${counts.perJob[jobId]} 行、変更 ${counts.perJob[reconfId]} 行、削除 ${counts.perJob[destroyId]} 行（job_logs 全体 ${counts.total} 行）`);
      expect(counts.perJob[jobId]).toBeLessThanOrEqual(5001);
    });

    await test.step("最後まで、試験の始まりにあったほかのテナントと基盤は起動し直されていない", async () => {
      const d = diff(start, snapshot());
      const bad = d.restarted.filter((r) => r.after.project !== projN && r.after.project !== projHA && watched.has(r.after.project));
      note("試験の全体で StartedAt が変わった見張り対象（再起動したもの以外）", bad.map((r) => r.after.name).join(", ") || "なし");
      expect(bad.map((r) => r.after.name)).toEqual([]);
      const hb = inProject(start, projHB).length ? "" : "（B の HaaS は試験の途中で作ったので、始まりのスナップショットには無い）";
      note("B の HaaS", hb || "あり");
    });
  } finally {
    await ctxA.close();
    await ctxB.close();
    await ctxAdmin.close();
    await ctxAnon.close();
  }
});

// 承認待ちのインスタンスだけを使う（構築しない）ので、速い組に入る
test("再起動：running 以外（承認待ち）では「再起動する」が出ず、開いても送っても進まない", async ({ browser, track }) => {
  const ctxB = await browser.newContext();
  const ctxAdmin = await browser.newContext();
  try {
    const pb = await ctxB.newPage();
    const adm = await ctxAdmin.newPage();
    const B = await signupVerified(pb, "rsb");
    await login(pb, B);
    await adminLogin(adm);
    const nbP = newNetboxId("rsp");
    const pendingB = await requestInstance(pb, nbP);
    track(pendingB, nbP);

    await test.step("running 以外（承認待ち）では「再起動する」が出ず、開いても送っても進まない", async () => {
      const rec = instanceRecord("naas_tenant", pendingB);
      expect(rec.status).toBe("pending");
      const detail = `${USER_URL}/instances/${pendingB}`;
      await pb.goto(detail);
      await expect(pb.getByTestId("restart-link")).toHaveCount(0);
      await pb.goto(`${detail}/restart`);
      await expect(pb).toHaveURL(detail);
      await expectFlash(pb, "invalid_state");
      const r = await postRestart(pb, `${detail}/restart`, await csrfOf(pb));
      expect(r.status()).toBe(303);
      await adm.goto(`${ADMIN_URL}/instances/${pendingB}`);
      await expect(adm.getByTestId("restart-link")).toHaveCount(0);
      const ra = await postRestart(adm, `${ADMIN_URL}/instances/${pendingB}/restart`, await csrfOf(adm));
      expect(ra.status()).toBe(303);
      expectUntouched("naas_tenant", pendingB, rec, "承認待ち");
    });
  } finally {
    await ctxB.close();
    await ctxAdmin.close();
  }
});

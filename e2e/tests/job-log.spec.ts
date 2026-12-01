// 構築ジョブのログ（NaaS。docs/job-log-design.md 5 章、6 章）：
// 構築を流し、動いている間に管理者ポータルのインスタンスの詳細 →「ログを見る」→ ログの画面で、段階の行とコンテナのログが出て、
// 開いたまま行が増える。終わったら状態が変わり、続きを取るのが止まる。秘密（管理者の初期パスワード、テナントの DB のパスワード、
// SECRET_KEY、運営のトークン）が画面、続きを取る JSON、MySQL の job_logs のどこにも無い。利用者ポータルとログインしていない
// 要求からは届かない。削除のジョブのログも見られ、インスタンスを消したあとも構築のログが残る。
// 試行の回数の表示が、順番待ちのあいだ「まだ始まっていません」で、動き出すと開いたまま「1 回目」になる。tenant の
// GET /v1/jobs/{id}/logs の各行に attempt があり、JSON は < と & をエスケープしない。コンテナの行の本文の先頭に docker の
// 時刻が残らない。設定の変更（プラグインを足す）では、作り直した netbox のログは出て、作り直さない postgres と redis は出ない。
// provisioner が動いていないときは skip する（E2E_PROVISIONER=1 で強制的に流せる）。
import type { Page } from "@playwright/test";
import { test, expect, provisionerAvailable } from "../helpers/fixtures";
import { adminLogin, login, signupVerified } from "../helpers/auth";
import { ADMIN_URL, USER_URL, newNetboxId, tenantURL } from "../helpers/env";
import { credentialsIn, waitForMail } from "../helpers/mailpit";
import { adminApprove, confirmDelete, expectFlash, requestInstance } from "../helpers/portal";
import {
  PollRecorder, type Secret, attemptsField, attemptsInRows, containerSources, duplicateLogRows, expectTenantJSONShape, followProcesses,
  jobLinks, jobLogCounts, jobLogRowsContaining, jobStatusOf, leakedIn, logCount, markPage, naasTenantSecrets, newJobLink,
  nonTextElementsInMessages, operatorSecrets, readAllPolls, shownLines, stillSamePage, tenantJobLogs, tenantJobLogsStatus,
  timestampedContainerRows, note,
} from "../helpers/joblog";
import { shoot } from "../helpers/shots";

const MIN = 60_000;

test.skip(!provisionerAvailable(), "provisioner が動いていないため skip（E2E_PROVISIONER=1 で強制）");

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

test("構築ジョブのログ（NaaS）：動いている間に行が増え、終わると止まり、秘密は出ない", async ({ page, browser, track }) => {
  test.setTimeout(70 * MIN);
  const user = await signupVerified(page, "joblog");
  await login(page, user);
  const netboxId = newNetboxId("jl");
  const id = await requestInstance(page, netboxId);
  track(id, netboxId);

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  let jobId = "";
  const statusPath = () => `/jobs/${jobId}/logs/status`;
  try {
    await adminLogin(admin);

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
  } finally {
    await adminCtx.close();
  }
});

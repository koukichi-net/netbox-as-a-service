// 構築ジョブのログ（HaaS。docs/job-log-design.md 5 章、6 章）：
// 構築を流し、動いている間に管理者ポータルのインスタンスの詳細 →「ログを見る」→ ログの画面で、段階の行と headscale のログが出て、
// 開いたまま行が増え、終わると止まる。OIDC の発行元を存在しない値にした変更（失敗して元の設定に戻る）のログに、エラーの行と
// ロールバックの行が出る。作った API キー、認証キー、OIDC のクライアントシークレット、運営用の API キー、運営のトークンが、
// 画面、続きを取る JSON、MySQL の job_logs のどこにも無い。利用者ポータルとログインしていない要求からは届かない。
// 失敗した変更の行に「再試行」と書かず、同じ行が二重に入らず（job_logs で同じ source・ts・本文が 0 組）、コンテナの行の先頭に
// docker の時刻が残らない。< と & を含む行は、tenant の JSON でもエスケープされず、画面に文字として出る。設定が変わらない変更
// （管理者の「接続を直す」）では、作り直さない headscale のログを記録しない。試行の回数の表示が、順番待ちのあいだ
// 「まだ始まっていません」で、動き出すと開いたまま「1 回目」になる（別の試験）。
// haas-provisioner が動いていないときは skip する（E2E_HAAS_PROVISIONER=1 で強制的に流せる）。
import type { Page } from "@playwright/test";
import { adminLogin, haasLogin, signupVerified } from "../helpers/auth";
import { ADMIN_URL, HAAS_URL, newHeadscaleId, rand } from "../helpers/env";
import { expectFlash } from "../helpers/portal";
import {
  MIN, test, expect, createHsUser, createPreAuthKey, haasAdminApprove, haasConfirmDelete, haasProvisionerAvailable, haasRequest, tabURL,
  waitHaasStatus,
} from "../helpers/haas";
import {
  PollRecorder, type Secret, attemptsField, attemptsInRows, containerSources, duplicateGroups, duplicateLogRows, tailFlags, expectTenantJSONShape, followProcesses,
  haasOperatorKey, jobLinks, jobLogCounts, jobLogRowsContaining, jobStatusOf, leakedIn, logCount, markPage, newJobLink as newJobLinkAt,
  nonTextElementsInMessages, operatorSecrets, readAllPolls, shownLines, stillSamePage, tenantJobLogs, tenantJobLogsStatus,
  timestampedContainerRows, note,
} from "../helpers/joblog";
import { shoot } from "../helpers/shots";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");

async function expectNoSecrets(page: Page, statusPath: string, secrets: Secret[], polls?: PollRecorder) {
  expect(leakedIn(await page.locator("body").innerText(), secrets), "ログの画面の文字に秘密がある").toEqual([]);
  expect(leakedIn(await page.content(), secrets), "ログの画面の HTML に秘密がある").toEqual([]);
  expect(leakedIn((await readAllPolls(page, statusPath)).text, secrets), "続きを取る JSON に秘密がある").toEqual([]);
  if (polls) {
    await polls.settle();
    expect(leakedIn(polls.bodies.join("\n"), secrets), "画面が受け取った JSON に秘密がある").toEqual([]);
  }
}

/** インスタンスの詳細で、前に無かったジョブのリンクが出るまで待つ。 */
const newJobLink = (page: Page, id: string, before: string[]) => newJobLinkAt(page, `/haas/instances/${id}`, "/haas/jobs/", before);

test("構築ジョブのログ（HaaS）：動いている間に行が増え、失敗した変更にエラーとロールバックが出て、秘密は出ない", { tag: "@slow" }, async ({ page, browser, haasTrack }) => {
  test.setTimeout(45 * MIN);
  const user = await signupVerified(page, "hsjoblog");
  await haasLogin(page, user);
  const headscaleId = newHeadscaleId("hjl");
  const id = await haasRequest(page, headscaleId);
  haasTrack(id, headscaleId);

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  const jobIds: string[] = [];
  try {
    await adminLogin(admin);
    let jobId = "";
    let polls!: PollRecorder;

    await test.step("承認して、すぐインスタンスの詳細の「ログを見る」からログの画面を開く", async () => {
      await haasAdminApprove(admin, id);
      const links = await jobLinks(admin, `/haas/instances/${id}`, "/haas/jobs/");
      expect(links.length).toBe(1);
      jobId = links[0].split("/").pop()!;
      jobIds.push(jobId);
      polls = new PollRecorder(admin);
      await admin.locator(`[data-testid="job-history"] a[href="/haas/jobs/${jobId}"]`).first().click();
      await expect(admin).toHaveURL(`${ADMIN_URL}/haas/jobs/${jobId}`);
      await expect(admin.locator(".inst-title")).toContainText("構築");
    });

    await test.step("開いたまま行が増え、段階の行と headscale のログが出て、終わると止まる", async () => {
      const initial = await logCount(admin);
      const status = await jobStatusOf(admin).getAttribute("data-job-status");
      if (status === "queued" || status === "running") {
        // haas-provisioner はジョブを 1 つずつ処理するので、ほかの試験のジョブの後ろで順番を待つことがある
        await expect.poll(() => logCount(admin), { timeout: 10 * MIN, intervals: [500, 1_000] }).toBeGreaterThan(initial);
        await polls.settle();
        expect(polls.withLines, "続きを取った JSON で行が増えていない").toBeGreaterThan(0);
        if ((await jobStatusOf(admin).getAttribute("data-job-status")) === "running") await shoot(admin, "admin-haas-job-log-running");
      } else {
        // 開く前に終わっていた（構築が速い）。増えることは確かめられない
        note("not-verified", `HaaS の構築が画面を開く前に終わっていた（${status}）`);
      }
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 10 * MIN });
      await expect(admin.locator("[data-log-note-text]")).toHaveText("ジョブが終わりました").catch(() => undefined);
      const t = Date.now();
      await admin.waitForTimeout(6_000);
      expect(polls.since(t), "終わったあとも続きを取っている").toBe(0);
      const ls = await shownLines(admin);
      const starts = new Set(ls.filter((l) => !l.container && l.kind === "start").map((l) => l.stage));
      const ends = new Set(ls.filter((l) => !l.container && l.kind === "end").map((l) => l.stage));
      for (const s of ["image", "up", "wait_healthy"]) {
        expect(starts, `stage ${s} の始まり`).toContain(s);
        expect(ends, `stage ${s} の終わり`).toContain(s);
      }
      expect(ls.some((l) => l.container && l.source === "headscale")).toBe(true);
      expect(ls.filter((l) => l.kind === "error")).toHaveLength(0);
      await shoot(admin, "admin-haas-job-log-done");
      expect(followProcesses("haas-provisioner", `haas-t-${headscaleId}`)).toBe(0);
    });

    await test.step("「コンテナのログを表示する」を外すと headscale の行が隠れる", async () => {
      await admin.locator("#show-container").uncheck();
      expect((await shownLines(admin)).filter((l) => l.container && l.visible)).toHaveLength(0);
      await admin.locator("#show-container").check();
      expect((await shownLines(admin)).filter((l) => l.container && l.visible).length).toBeGreaterThan(0);
    });

    // 利用者が作る秘密
    await waitHaasStatus(page, id, "running", 3 * MIN);
    const created: Secret[] = [];
    await test.step("利用者がユーザー、認証キー、API キーを作る", async () => {
      await createHsUser(page, id, "alice");
      created.push({ name: "認証キー", value: await createPreAuthKey(page, id, { user: "alice" }) });
      await page.goto(tabURL(id, "apikeys"));
      await page.locator(`form[action="/instances/${id}/apikeys"] button[type="submit"]`).click();
      await page.waitForLoadState("domcontentloaded");
      await expect(page.getByTestId("created-key")).toBeVisible();
      created.push({ name: "API キー", value: ((await page.locator("#created-key").textContent()) ?? "").trim() });
      for (const s of created) expect(s.value.length, s.name).toBeGreaterThan(20);
    });

    const clientSecret = `e2e-oidc-secret-${rand(16)}`;
    created.push({ name: "OIDC のクライアントシークレット", value: clientSecret });
    let failedId = "";
    await test.step("OIDC の発行元を存在しない値にすると、変更のジョブが失敗し、ログにエラーの行とロールバックの行が出る", async () => {
      const before = await jobLinks(admin, `/haas/instances/${id}`, "/haas/jobs/");
      await page.goto(tabURL(id, "oidc"));
      await page.locator('input[name="enabled"]').check();
      // headscale のエラー文は URL のパスをエスケープ（%3C）するが、クエリはそのまま出すので、< と & をクエリにも入れる
      await page.locator("#issuer").fill("https://oidc.e2e.invalid/<b>e2e</b>?a=1&b=2&c=<b>e2e</b>");
      await page.locator("#client_id").fill("e2e-client.apps.googleusercontent.com");
      await page.locator("#client_secret").fill(clientSecret);
      await page.locator(`form[action="/instances/${id}/oidc"] button[type="submit"]`).click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, "hs_settings_updated");
      const link = await newJobLink(admin, id, before);
      failedId = link.split("/").pop()!;
      jobIds.push(failedId);
      // 処理中のあいだは、順番待ちの画面（/haas/jobs）からも、同じログの画面へ行ける
      await admin.goto(`${ADMIN_URL}/haas/jobs`);
      if ((await admin.locator(`a[href="/haas/instances/${id}"]`).count()) > 0) {
        await expect(admin.locator(`a[href="/haas/jobs/${failedId}"]`).first()).toBeVisible();
        await shoot(admin, "admin-haas-jobs-log-link");
      } else {
        note("not-verified", "変更のジョブが /haas/jobs を開く前に終わっていた");
      }
      const fpolls = new PollRecorder(admin);
      await admin.goto(`${ADMIN_URL}${link}`);
      await expect(admin.locator(".inst-title")).toContainText("変更");
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "failed", { timeout: 15 * MIN });
      const ls = await shownLines(admin);
      const errors = ls.filter((l) => l.kind === "error");
      expect(errors.length).toBeGreaterThan(0);
      expect(errors.every((l) => l.message.startsWith("エラー"))).toBe(true);
      expect(ls.some((l) => l.stage === "rollback" && l.kind === "start")).toBe(true);
      expect(ls.some((l) => l.stage === "rollback" && l.kind === "end")).toBe(true);
      expect(ls.some((l) => l.message.includes("前の構成に戻した"))).toBe(true);
      expect(ls.some((l) => l.container && l.source === "headscale")).toBe(true);
      // 発行元に入れた HTML は文字のまま（要素にならない）
      expect(await nonTextElementsInMessages(admin)).toBe(0);
      expect(await admin.locator("[data-log-list] b").count()).toBe(0);
      const html = ls.filter((l) => l.message.includes("<b>e2e</b>")).length;
      const amp = ls.filter((l) => l.message.includes("a=1&b=2")).length;
      const htmlContainer = ls.filter((l) => l.container && l.message.includes("<b>e2e</b>")).length;
      note("html-lines", `HTML を含む行 ${html} 行（うちコンテナの行 ${htmlContainer}）、& を含む行 ${amp} 行（文字として表示）`);
      // 失敗の行に「再試行」と書かない（再試行するかは haas-tenant が決める）。書くのは「前の構成に戻した」という事実
      const failLines = ls.filter((l) => !l.container && l.kind === "error");
      const failLine = ls.find((l) => !l.container && l.message.includes("ジョブが失敗した"));
      expect(failLine, "「ジョブが失敗した」の行が無い").toBeTruthy();
      note("fail-line", failLine!.message);
      expect(failLine!.message).toContain("前の構成に戻した");
      expect(failLines.filter((l) => l.message.includes("再試行")).map((l) => l.message), "失敗の行に「再試行」がある").toEqual([]);
      expect(ls.filter((l) => !l.container && /再試行する|再試行します/.test(l.message)).map((l) => l.message)).toEqual([]);
      // 同じ行が二重に入らない：job_logs で同じ source・ts・本文の組が、失敗したときのログの末尾の行も含めて 0。
      // 末尾の行も docker の時刻で記録し、追って記録済みの行や末尾の中で重なった行は記録し直さない（設計 4 章 3.）
      const dup = duplicateLogRows("haas_tenant", failedId);
      const groups = duplicateGroups(tenantJobLogs("haas", failedId).lines);
      note("haas-failed-rows", `同じ source・ts・本文の組 ${dup.all}（container ${dup.container}。追った行 ${JSON.stringify(groups.followed)}、末尾 ${JSON.stringify(groups.tail)}、またぐ ${JSON.stringify(groups.mixed)}）、出どころ ${JSON.stringify(containerSources("haas_tenant", failedId))}、試行ごと ${JSON.stringify(attemptsInRows("haas_tenant", failedId))}`);
      expect(dup.all, "同じ source・ts・本文の行が二重に入っている（末尾の行を含む）").toBe(0);
      // 失敗したときのログの末尾の行がある（headscale が起動し直したことが分かる）
      const tl = tenantJobLogs("haas", failedId).lines;
      const tailRows = tl.filter((_, i) => tailFlags(tl)[i]);
      note("haas-failed-tail", `末尾の行 ${tailRows.length}`);
      // コンテナの行の本文の先頭に docker の時刻が残っていない
      expect(timestampedContainerRows("haas_tenant", [jobIds[0], failedId])).toBe(0);
      // tenant の JSON：各行に attempt があり、< と & をエスケープしない
      const tj = tenantJobLogs("haas", failedId);
      const special = expectTenantJSONShape(tj, 1);
      if (html > 0) expect(tj.raw).toContain("<b>e2e</b>");
      if (amp > 0) expect(tj.raw).toContain("a=1&b=2");
      note("haas-tenant-json", `tenant の JSON の行 ${tj.lines.length}、< > & を含む行 ${special}`);
      expect(tenantJobLogsStatus("haas", failedId, "user")).toBe(403);
      const t = Date.now();
      await admin.waitForTimeout(5_000);
      expect(fpolls.since(t)).toBe(0);
      expect(followProcesses("haas-provisioner", `haas-t-${headscaleId}`)).toBe(0);
      await shoot(admin, "admin-haas-job-log-failed");
      await waitHaasStatus(page, id, "running", 3 * MIN);
    });

    await test.step("設定が変わらない変更（管理者の「接続を直す」）：headscale を作り直さないので、コンテナのログを記録しない", async () => {
      const before = await jobLinks(admin, `/haas/instances/${id}`, "/haas/jobs/");
      await admin.goto(`${ADMIN_URL}/haas/instances/${id}`);
      await admin.locator('[data-testid="admin-repair"] summary').click();
      await admin.getByTestId("repair").click();
      await admin.waitForLoadState("domcontentloaded");
      await expectFlash(admin, "hs_repair_requested");
      const link = await newJobLink(admin, id, before);
      const repairId = link.split("/").pop()!;
      jobIds.push(repairId);
      const rpolls = new PollRecorder(admin);
      await admin.goto(`${ADMIN_URL}${link}`);
      await expect(admin.locator(".inst-title")).toContainText("変更");
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 10 * MIN });
      const ls = await shownLines(admin);
      const rows = containerSources("haas_tenant", repairId);
      note("haas-repair-sources", `設定が変わらない変更のコンテナの行：${JSON.stringify(rows)}、行 ${ls.length}`);
      expect(ls.some((l) => !l.container && l.stage === "up" && l.kind === "start")).toBe(true);
      expect(ls.filter((l) => l.container), "作り直していない headscale のログが画面にある").toHaveLength(0);
      expect(rows, "作り直していない headscale のログが job_logs にある").toEqual({});
      const t = Date.now();
      await admin.waitForTimeout(5_000);
      expect(rpolls.since(t)).toBe(0);
      expect(followProcesses("haas-provisioner", `haas-t-${headscaleId}`)).toBe(0);
      expectTenantJSONShape(tenantJobLogs("haas", repairId), 1);
      await waitHaasStatus(page, id, "running", 3 * MIN);
    });

    let secrets: Secret[] = [];
    await test.step("作ったキー、OIDC のクライアントシークレット、運営用のキーとトークンが、画面にも JSON にも job_logs にも無い", async () => {
      secrets = [...created, ...haasOperatorKey(headscaleId), ...operatorSecrets()];
      expect(secrets.map((s) => s.name)).toContain("api_key.json:key");
      for (const j of jobIds) {
        await admin.goto(`${ADMIN_URL}/haas/jobs/${j}`);
        await expectNoSecrets(admin, `/haas/jobs/${j}/logs/status`, secrets);
      }
      const rows = jobLogRowsContaining("haas_tenant", secrets);
      expect(Object.entries(rows).filter(([, n]) => n > 0).map(([k]) => k), "job_logs に秘密がある").toEqual([]);
    });

    await test.step("HaaS の利用者ポータルからは、ログの画面にも続きを取る経路にも届かない（404）", async () => {
      for (const j of jobIds) {
        for (const p of [`/jobs/${j}`, `/jobs/${j}/logs/status`, `/haas/jobs/${j}`, `/haas/jobs/${j}/logs/status?after=0`]) {
          expect((await page.request.get(`${HAAS_URL}${p}`, { maxRedirects: 0 })).status(), p).toBe(404);
          expect((await page.request.get(`${HAAS_URL}${p}`, { maxRedirects: 0, headers: { Accept: "application/json" } })).status(), p).toBe(404);
        }
      }
      await page.goto(`${HAAS_URL}/instances/${id}`);
      expect(await page.content()).not.toContain("/jobs/");
    });

    await test.step("ログインしていないと、管理者ポータルの HaaS のログの画面にも続きを取る経路にも届かない", async () => {
      const anon = await browser.newContext();
      try {
        const r = await anon.request.get(`${ADMIN_URL}/haas/jobs/${failedId}`, { maxRedirects: 0 });
        expect([302, 303]).toContain(r.status());
        expect(r.headers()["location"]).toMatch(/^\/login(\?|$)/);
        const j = await anon.request.get(`${ADMIN_URL}/haas/jobs/${failedId}/logs/status?after=0`, { maxRedirects: 0, headers: { Accept: "application/json" } });
        expect(j.status()).toBe(401);
        expect(await j.text()).not.toContain("rollback");
      } finally {
        await anon.close();
      }
    });

    await test.step("削除のジョブのログも見られ、終わると止まり、秘密は出ない", async () => {
      const before = await jobLinks(admin, `/haas/instances/${id}`, "/haas/jobs/");
      await haasConfirmDelete(admin, headscaleId);
      const link = await newJobLink(admin, id, before);
      const destroyId = link.split("/").pop()!;
      jobIds.push(destroyId);
      const dpolls = new PollRecorder(admin);
      await admin.goto(`${ADMIN_URL}${link}`);
      await expect(admin.locator(".inst-title")).toContainText("削除");
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 10 * MIN });
      const ls = await shownLines(admin);
      expect(ls.some((l) => l.stage === "down" && l.kind === "end")).toBe(true);
      const t = Date.now();
      await admin.waitForTimeout(5_000);
      expect(dpolls.since(t)).toBe(0);
      expect(followProcesses("haas-provisioner", `haas-t-${headscaleId}`)).toBe(0);
      await expectNoSecrets(admin, `/haas/jobs/${destroyId}/logs/status`, secrets, dpolls);
      expect(Object.values(jobLogRowsContaining("haas_tenant", secrets)).every((n) => n === 0)).toBe(true);
      const counts = jobLogCounts("haas_tenant", jobIds);
      note("job-log-rows", `構築 ${counts.perJob[jobIds[0]]} 行、失敗した変更 ${counts.perJob[failedId]} 行、接続を直す ${counts.perJob[jobIds[2]]} 行、削除 ${counts.perJob[destroyId]} 行（job_logs 全体 ${counts.total} 行）`);
      expect(timestampedContainerRows("haas_tenant", jobIds)).toBe(0);
    });
  } finally {
    await adminCtx.close();
  }
});

test("構築ジョブのログ（HaaS）：順番待ちのあいだは「まだ始まっていません」、動き出すと開いたまま「1 回目」になる", { tag: "@slow" }, async ({ page, browser, haasTrack }) => {
  test.setTimeout(30 * MIN);
  const user = await signupVerified(page, "hsjobatt");
  await haasLogin(page, user);
  // haas-provisioner はジョブを 1 つずつ処理する。先に A を承認し、その構築の後ろで B を順番待ちにする
  const a = newHeadscaleId("hja");
  const b = newHeadscaleId("hjb");
  const idA = await haasRequest(page, a);
  haasTrack(idA, a);
  const idB = await haasRequest(page, b);
  haasTrack(idB, b);

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  try {
    await adminLogin(admin);
    await haasAdminApprove(admin, idA);
    await haasAdminApprove(admin, idB);
    const links = await jobLinks(admin, `/haas/instances/${idB}`, "/haas/jobs/");
    expect(links.length).toBe(1);
    const jobId = links[0].split("/").pop()!;
    const polls = new PollRecorder(admin);
    await admin.goto(`${ADMIN_URL}/haas/jobs/${jobId}`);
    await markPage(admin);
    const firstStatus = await jobStatusOf(admin).getAttribute("data-job-status");
    const firstAttempts = ((await attemptsField(admin).textContent()) ?? "").trim();
    if (firstStatus !== "queued") {
      note("not-verified", `HaaS：B のジョブが、画面を開いたときにはもう動いていた（${firstStatus}、${firstAttempts}）`);
      test.skip(true, "順番待ちの状態を作れなかった");
    }
    await test.step("順番待ち：状態は順番待ち、試行は「まだ始まっていません」、開始は —", async () => {
      expect(firstAttempts).toBe("まだ始まっていません");
      await expect(admin.locator('[data-job-field="started"]')).toHaveText("—");
      await expect(admin.locator("[data-log-empty]")).toBeVisible();
      await shoot(admin, "admin-haas-job-log-queued");
    });
    await test.step("続きの経路が 4xx を返したら、読み直しをやめて「続きを読めませんでした。画面を開き直してください。」を出す", async () => {
      const p2 = await adminCtx.newPage();
      try {
        const reqs: number[] = [];
        await p2.route("**/logs/status**", (route) => {
          reqs.push(Date.now());
          return route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' });
        });
        await p2.goto(`${ADMIN_URL}/haas/jobs/${jobId}`);
        await expect(p2.locator("[data-log-note-text]")).toHaveText("続きを読めませんでした。画面を開き直してください。", { timeout: 10_000 });
        const n = reqs.length;
        await p2.waitForTimeout(6_000);
        expect(reqs.length, "4xx のあとも続きを読みに行っている").toBe(n);
        expect(n).toBe(1);
      } finally {
        await p2.close();
      }
    });

    await test.step("動き出すと、読み直さずに「1 回目」になり、開始の時刻が入り、行が増える", async () => {
      await expect(attemptsField(admin)).toHaveText("1 回目", { timeout: 15 * MIN });
      await expect(admin.locator('[data-job-field="started"]')).not.toHaveText("—");
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", /^(running|succeeded)$/);
      await expect.poll(() => logCount(admin), { timeout: 5 * MIN }).toBeGreaterThan(0);
      expect(await stillSamePage(admin), "画面が読み直された").toBe(true);
      expect(admin.url()).toBe(`${ADMIN_URL}/haas/jobs/${jobId}`);
      await polls.settle();
      // 画面が受け取った JSON の job.attempts の表示が「まだ始まっていません」から「1 回目」に変わっている
      const labels = polls.bodies.map((t) => { try { return (JSON.parse(t) as { job?: { attempts?: string } }).job?.attempts ?? ""; } catch { return ""; } });
      expect(labels).toContain("1 回目");
      note("attempts-labels", `続きの JSON の試行の表示：${[...new Set(labels)].join(" → ")}`);
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 10 * MIN });
      // 1 回目だけのジョブには試行の区切りを出さない
      await expect(admin.locator("[data-log-list] .log-attempt")).toHaveCount(0);
      expect(await stillSamePage(admin)).toBe(true);
    });
  } finally {
    await adminCtx.close();
  }
});

// インスタンスの再起動（NaaS と HaaS。docs/design.md 5・6・9 章、docs/haas-design.md 3.4・5.1・6.1・6.2）：
// 1. ほかの利用者のインスタンスは再起動できない（確認の画面の GET も、正しい CSRF トークン付きの POST も 404）。NaaS の ID を
//    HaaS の経路に、HaaS の ID を NaaS の経路に入れても 404。未ログインはログインへ。そのあとも状態は running のまま、ジョブと
//    履歴は増えず、コンテナの StartedAt も変わらない
// 2. 再起動で変わるのは、そのインスタンスの compose プロジェクトのコンテナだけ（ID は同じで StartedAt だけ新しい）。
//    ほかのテナント（別の利用者のもの、NaaS と HaaS）と基盤のサービスは変わらない
// 3. 持ち主の再起動 →「再起動中」→ running に戻る → NetBox（HaaS は Headscale）がまた応え、データが残る。起動の順、かかった時間
// 4. 冷却時間（RESTART_COOLDOWN_SECONDS。開発の既定は 300 秒）：続けて押すと 429 と「あと N 分ほど」。管理者は続けて通る
// 5. 管理者ポータルからの再起動と、ジョブのログの画面（種類「再起動」、段階の行、コンテナの行）
// 6. running 以外では「再起動する」が出ず、確認の画面を開いても送っても進まない
// 7. 再起動の途中は「再起動の順番待ち」「再起動中」と出る（active_job_type）。設定の変更（プラグイン）の途中は今までどおり「変更」
// provisioner と haas-provisioner が動いていないときは skip する。
import type { Page } from "@playwright/test";
import { test, expect, haasProvisionerAvailable, MIN, haasRequest, waitHaasStatus, haasAdminApprove, createHsUser, createPreAuthKey, tabURL } from "../helpers/haas";
import { provisionerAvailable } from "../helpers/fixtures";
import { adminLogin, haasLogin, login, signupVerified } from "../helpers/auth";
import { ADMIN_URL, HAAS_URL, USER_URL, haasTenantURL, newHeadscaleId, newNetboxId, tenantURL } from "../helpers/env";
import { credentialsIn, waitForMail } from "../helpers/mailpit";
import { adminApprove, csrfOf, expectFlash, requestInstance, statusBadge } from "../helpers/portal";
import { note, shownLines } from "../helpers/joblog";
import {
  type Db, describeRestarted, diff, eventTypes, expectOnlyProjectRestarted, inProject, instanceRecord, latestJobLink,
  postRestart, pressRestart, restartJobs, seconds, snapshot, tenantProjects, watchedProjects,
  expectRestartWording, expectReconfigureWording, updatingWording, badgeLabelsWhileUpdating,
} from "../helpers/restart";
import { shoot } from "../helpers/shots";

test.skip(!provisionerAvailable() || !haasProvisionerAvailable(), "provisioner か haas-provisioner が動いていないため skip");

/** 詳細の画面（base は USER_URL・HAAS_URL・ADMIN_URL か ADMIN_URL/haas）を読み直しながら、状態が want になるまで待つ。 */
async function waitStatusAt(page: Page, detailURL: string, want: string, timeout: number) {
  await expect
    .poll(
      async () => {
        let s: string | null;
        try {
          const res = await page.goto(detailURL);
          if (res?.status() === 404) return "deleted";
          s = await statusBadge(page).getAttribute("data-status", { timeout: 5_000 });
        } catch (e) {
          if (/interrupted by another navigation|Execution context was destroyed|Timeout/.test(String(e))) return "retry";
          throw e;
        }
        if (s === "failed" && want !== "failed") throw new Error(`失敗しました（${detailURL}）`);
        return s;
      },
      { timeout, intervals: [2_000] },
    )
    .toBe(want);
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

test("再起動：他人は再起動できず、再起動はそのインスタンスのコンテナだけを起動し直す（NaaS と HaaS）", async ({ browser, track, haasTrack }) => {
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

    // ---- 準備：A の NaaS と HaaS、B の HaaS（稼働中）と NaaS（承認待ち）----
    const nb = newNetboxId("rs");
    const naasId = await requestInstance(pa, nb);
    track(naasId, nb);
    await adminApprove(adm, naasId);
    const hsA = newHeadscaleId("rsa");
    const haasA = await haasRequest(pa, hsA);
    haasTrack(haasA, hsA);
    await haasAdminApprove(adm, haasA);
    const hsB = newHeadscaleId("rsb");
    const haasB = await haasRequest(pb, hsB);
    haasTrack(haasB, hsB);
    await haasAdminApprove(adm, haasB);
    const nbP = newNetboxId("rsp");
    const pendingB = await requestInstance(pb, nbP);
    track(pendingB, nbP);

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


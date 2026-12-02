// HaaS の権限まわり：他人のインスタンス（全タブ）、CSRF、ログアウト、ログイン切れ、管理者ポータルの /haas/。
import { adminLoginRefused, failOn429, haasLogin, haasLogout, signupVerified } from "../helpers/auth";
import { ADMIN_URL, HAAS_URL, ID_URL, newHeadscaleId } from "../helpers/env";
import { csrfOf, expectFlash, statusBadge } from "../helpers/portal";
import {
  MIN, test, expect, approveAsAdmin, checkHeadscaleId, haasProvisionerAvailable, haasRequest, tabURL, waitHaasStatus,
} from "../helpers/haas";
import { shoot } from "../helpers/shots";

const escapeRe = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

// 稼働中のインスタンスの画面（GET）と操作（POST）。{nid} などは存在しそうな値を入れる
const tabGets = ["", "/users", "/users/1", "/nodes", "/nodes/1", "/keys", "/keys/1", "/acl", "/dns", "/oidc", "/apikeys", "/apikeys/AAAAAAAAAAAA", "/config", "/config.yaml", "/status"];
const tabPosts: [string, Record<string, string>][] = [
  ["/users", { name: "mallory" }],
  ["/users/1/rename", { new_name: "mallory" }],
  ["/users/1/delete", { confirm: "alice" }],
  ["/nodes/register", { user_id: "1", auth_id: "abc" }],
  ["/nodes/1/rename", { new_name: "x" }],
  ["/nodes/1/tags", { tags: "tag:x" }],
  ["/nodes/1/routes", { routes: "10.0.0.0/24" }],
  ["/nodes/1/expire", {}],
  ["/nodes/1/delete", { confirm: "x" }],
  ["/keys", { user_id: "1", expiration: "1h" }],
  ["/keys/1/expire", {}],
  ["/keys/1/delete", {}],
  ["/acl", { policy: '{"acls": []}', action: "save" }],
  ["/dns", { base_domain: "evil.tailnet.internal", magic_dns: "on" }],
  ["/oidc", { issuer: "https://accounts.google.com" }],
  ["/apikeys", { expiration: "1h" }],
  ["/apikeys/AAAAAAAAAAAA/expire", {}],
  ["/apikeys/AAAAAAAAAAAA/delete", {}],
  ["/config/import", { config_yaml: "dns:\n  base_domain: evil.tailnet.internal\n" }],
  ["/config", { config_yaml: "dns:\n  base_domain: evil.tailnet.internal\n" }],
  ["/delete", { confirm: "x" }],
  ["/extend", {}],
];

// 稼働中のインスタンスを構築するが、Headscale だけ（10 秒ほど）で NetBox の順番待ちには並ばない。
// 権限の確かめなので、ふだんの速い組（make e2e-fast）に入れておく（タグ @slow を付けない）
test.describe("稼働中のインスタンスに対して", () => {
  test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");

  test("他人のインスタンスは全タブが見えず操作もできない。CSRF のない POST は断られる", async ({ browser, haasTrack }) => {
    test.setTimeout(10 * MIN);
    const ctxA = await browser.newContext();
    const ctxB = await browser.newContext();
    try {
      const pa = await ctxA.newPage();
      const pb = await ctxB.newPage();
      const a = await signupVerified(pa, "hsowner");
      const b = await signupVerified(pb, "hsother");
      await haasLogin(pa, a);
      await haasLogin(pb, b);
      const hsId = newHeadscaleId("own");
      const id = await haasRequest(pa, hsId);
      haasTrack(id, hsId);
      await approveAsAdmin(browser, id);
      await waitHaasStatus(pa, id, "running", 5 * MIN);
      // 持ち主がユーザーを 1 人作っておく（他人の操作で消えたり増えたりしないことを確かめる）
      await pa.goto(tabURL(id, "users"));
      await pa.locator("#name").fill("alice");
      await pa.locator(`form[action="/instances/${id}/users"] button[type="submit"]`).click();
      await expectFlash(pa, "hs_user_created");

      await test.step("他人には一覧に出ず、どのタブも 404", async () => {
        await pb.goto(`${HAAS_URL}/instances`);
        await expect(pb.locator(`a[href="/instances/${id}"]`)).toHaveCount(0);
        for (const p of tabGets) {
          const r = await pb.request.get(`${HAAS_URL}/instances/${id}${p}`, { maxRedirects: 0, headers: { Accept: "text/html" } });
          if (p === "/status") {
            expect(await r.json(), p).toMatchObject({ sig: "gone" });
          } else {
            expect(r.status(), `GET ${p}`).toBe(404);
          }
        }
        expect((await pb.goto(`${HAAS_URL}/instances/${id}/users`))?.status()).toBe(404);
        await shoot(pb, "haas-other-404");
      });

      await test.step("他人の POST はどれも 404（正しい CSRF トークンを付けても）", async () => {
        await pb.goto(`${HAAS_URL}/instances`);
        const csrf = await csrfOf(pb);
        for (const [p, form] of tabPosts) {
          const r = await pb.request.post(`${HAAS_URL}/instances/${id}${p}`, { form: { ...form, csrf }, maxRedirects: 0 });
          expect(r.status(), `POST ${p}`).toBe(404);
        }
      });

      await test.step("持ち主の側は何も変わっていない", async () => {
        await waitHaasStatus(pa, id, "running", MIN);
        await pa.goto(tabURL(id, "users"));
        await expect(pa.locator('[data-testid="users"] tbody tr')).toHaveCount(1);
        await expect(pa.locator('[data-testid="users"] a.rowlink')).toHaveText("alice");
        await pa.goto(tabURL(id, "acl"));
        await expect(pa.getByTestId("acl-empty")).toBeVisible();
        await pa.goto(tabURL(id, "apikeys"));
        await expect(pa.locator('[data-testid="apikeys"]')).toHaveCount(0);
      });

      await test.step("持ち主でも、CSRF トークンが無いか偽物か、別のオリジンからの POST は 403", async () => {
        await pa.goto(tabURL(id, "users"));
        const csrf = await csrfOf(pa);
        for (const [p, form] of [["/users", { name: "bob" }], ["/acl", { policy: '{"acls": []}', action: "save" }], ["/dns", { base_domain: "x.tailnet.internal" }], ["/apikeys", { expiration: "1h" }], ["/delete", { confirm: hsId }]] as [string, Record<string, string>][]) {
          for (const extra of [{}, { csrf: "forged" }] as Record<string, string>[]) {
            const r = await pa.request.post(`${HAAS_URL}/instances/${id}${p}`, { form: { ...form, ...extra }, maxRedirects: 0 });
            expect(r.status(), `POST ${p} ${JSON.stringify(extra)}`).toBe(403);
          }
          const cross = await pa.request.post(`${HAAS_URL}/instances/${id}${p}`, {
            form: { ...form, csrf }, headers: { Origin: "http://evil.example" }, maxRedirects: 0,
          });
          expect(cross.status(), `POST ${p} 別オリジン`).toBe(403);
        }
        await pa.goto(tabURL(id, "users"));
        await expect(pa.locator('[data-testid="users"] tbody tr')).toHaveCount(1);
        await pa.goto(`${HAAS_URL}/instances/${id}`);
        await expect(statusBadge(pa)).toHaveAttribute("data-status", "running");
      });
    } finally {
      await ctxA.close();
      await ctxB.close();
    }
  });
});

test("ログアウトしたあとは保護された画面からログインに戻される", async ({ page }) => {
  const a = await signupVerified(page, "hslogout");
  await haasLogin(page, a);
  await haasLogout(page);
  await expectFlash(page, "signed_out");
  for (const path of ["/instances", "/instances/new", "/instances/01M8P0PGYYNPC0R6TXZWSWZE6B/users"]) {
    const r = await page.request.get(`${HAAS_URL}${path}`, { maxRedirects: 0 });
    expect(r.status(), path).toBe(303);
    expect(r.headers()["location"]).toBe(`/login?next=${encodeURIComponent(path)}`);
  }
  await page.goto(`${HAAS_URL}/instances`);
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login\\?`));
  await haasLogin(page, a, "/instances/new");
  await expect(page).toHaveURL(`${HAAS_URL}/instances/new`);
});

test("グループの無い利用者は管理者ポータルの /haas/ に入れない", async ({ page }) => {
  const a = await signupVerified(page, "hsnoadmin");
  expect(await adminLoginRefused(page, a)).toBe("forbidden");
  await haasLogin(page, a);
  for (const p of ["/haas/", "/haas/instances", "/haas/jobs"]) {
    await page.goto(`${ADMIN_URL}${p}`);
    await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/`));
    await expect(page.getByTestId("forbidden")).toBeVisible();
  }
  // 管理者ポータルの Cookie が無いまま POST しても、承認などはできない
  const r = await page.request.post(`${ADMIN_URL}/haas/instances/01M8P0PGYYNPC0R6TXZWSWZE6B/approve`, { form: {}, maxRedirects: 0 });
  expect([303, 403]).toContain(r.status());
  if (r.status() === 303) expect(r.headers()["location"] ?? "").not.toMatch(/^\/haas\/instances\//);
});

test("ID 基盤でログアウトしたあとの申請画面：ログイン切れを出し、入力を失わない", async ({ page, context }) => {
  const user = await signupVerified(page, "hsexpired");
  const hsId = newHeadscaleId("ex");
  const note = `ログイン切れの試験です <b>${hsId}</b>`;
  const yaml = "dns:\n  base_domain: restored.tailnet.internal\n";

  await haasLogin(page, user, "/instances/new");
  await expect(page).toHaveURL(`${HAAS_URL}/instances/new`);

  const idTab = await context.newPage();
  await idTab.goto(`${ID_URL}/logout`);
  await idTab.locator('main form[action="/logout"] button[type="submit"]').click();
  await expect(idTab).toHaveURL(`${ID_URL}/logged-out`);
  await idTab.close();

  await test.step("Headscale ID を打つと「ログインが切れました」が出る", async () => {
    await page.waitForTimeout(31_000); // userinfo の結果を 30 秒覚える
    await page.locator("#headscale_id").pressSequentially(hsId);
    const check = page.locator("#headscale_id-check");
    await expect(check).toHaveAttribute("data-state", "unauthenticated");
    await expect(check.locator("[data-check-login]")).toHaveAttribute("href", "/login?next=/instances/new");
    await shoot(page, "haas-new-session-expired");
  });

  await test.step("そのまま送信し、ログインし直すと ID と連絡が戻る。設定ファイルは預からない（申請は作られない）", async () => {
    await page.locator("#config_yaml").fill(yaml);
    await page.locator("#note").fill(note);
    await page.locator('form[action="/instances/new"] button[type="submit"][value="create"]').click();
    await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login\\?`));
    await failOn429(page);
    await page.locator("#email").fill(user.email);
    await page.locator("#password").fill(user.password);
    await page.locator('form[data-login-form] button[type="submit"]').first().click();
    await expect(page).toHaveURL(`${HAAS_URL}/instances/new`);
    // 設定ファイルにはクライアントシークレットが入りうるので Cookie に預けない（haasportal/app.go の newFormFields）。
    // そのことをお知らせで伝える
    await expectFlash(page, "session_expired_draft_haas");
    await expect(page.locator("#headscale_id")).toHaveValue(hsId);
    await expect(page.locator("#note")).toHaveValue(note);
    await expect(page.locator("#config_yaml")).toHaveValue("");
    await shoot(page, "haas-new-restored");
    await expect(page.locator("#headscale_id-check")).toHaveAttribute("data-state", "available");
    await page.goto(`${HAAS_URL}/instances`);
    await expect(page.locator("a.irow")).toHaveCount(0);
  });
});

test("申請画面で設定ファイルを取り込むと、取り込む項目と取り込まないキーが出て、その内容で申請できる", async ({ page, haasTrack }) => {
  const user = await signupVerified(page, "hsimport");
  await haasLogin(page, user);
  const hsId = newHeadscaleId("im");
  await page.goto(`${HAAS_URL}/instances/new`);
  await checkHeadscaleId(page, hsId, "available");
  await page.locator("#config_yaml").fill("server_url: https://x.example.com\ndns:\n  base_domain: newreq.tailnet.internal\nfoo: 1\n");
  await page.locator('form[action="/instances/new"] button[value="preview"]').click();
  await page.waitForLoadState("domcontentloaded");
  await expect(page.getByTestId("import-preview").locator('tr[data-path="dns.base_domain"]')).toContainText("newreq.tailnet.internal");
  await expect(page.locator('[data-testid="ignored"] li[data-reason="fixed"]')).toContainText("server_url");
  await expect(page.locator('[data-testid="ignored"] li[data-reason="unknown"]')).toContainText("foo");
  await expect(page.locator("#headscale_id")).toHaveValue(hsId);
  // 確かめた画面でも、戻した ID の空き確認が終わる
  await expect(page.locator("#headscale_id-check")).toHaveAttribute("data-state", "available");
  await shoot(page, "haas-new-preview");
  // アンカー・エイリアスとマージキーを含む設定ファイルは、理由つきで断られる
  for (const [yaml, word] of [
    ["dns: &d\n  base_domain: a.tailnet.internal\nextra: *d\n", "アンカー"],
    ["base: &b\n  magic_dns: true\ndns:\n  <<: *b\n  base_domain: m.tailnet.internal\n", "アンカー|マージキー"],
    ["dns:\n  base_domain: a.tailnet.internal\n  base_domain: b.tailnet.internal\n", "重複|同じキー"],
  ] as const) {
    await page.locator("#config_yaml").fill(yaml);
    await page.locator('form[action="/instances/new"] button[value="preview"]').click();
    await page.waitForLoadState("domcontentloaded");
    await expect(page.locator("#config_yaml-error")).toHaveText(new RegExp(word));
    await expect(page.getByTestId("import-preview")).toHaveCount(0);
  }
  await shoot(page, "haas-new-import-error");
  await page.locator("#config_yaml").fill("server_url: https://x.example.com\ndns:\n  base_domain: newreq.tailnet.internal\nfoo: 1\n");
  await page.locator('form[action="/instances/new"] button[value="create"]').click();
  await expect(page).toHaveURL(/\/instances\/[0-9A-Z]{26}$/);
  await expectFlash(page, "requested");
  haasTrack(page.url().split("/").pop()!, hsId);
});

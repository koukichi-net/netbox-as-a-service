// 管理者の操作：利用者の無効化、管理者にする・外す、メール履歴、自分自身（最後の管理者）の無効化の拒否
import { test, expect } from "../helpers/fixtures";
import { adminLogin, login, loginRefused, signupVerified } from "../helpers/auth";
import { ADMIN_EMAIL, ADMIN_URL, USER_URL, newNetboxId } from "../helpers/env";
import { adminUserRow, csrfOf, expectFlash, requestInstance } from "../helpers/portal";
import { shoot } from "../helpers/shots";

test("無効にした利用者はセッションが切れ、ログインできなくなる。有効に戻すと入れる", async ({ page, browser }) => {
  const a = await signupVerified(page, "disable");
  await login(page, a);

  const ctx = await browser.newContext();
  try {
    const admin = await ctx.newPage();
    await adminLogin(admin);
    let row = await adminUserRow(admin, a.email);
    await expect(row.locator(".state")).toHaveClass(/state-ok/);
    await shoot(admin, "admin-users");
    await row.locator('form input[name="disabled"][value="true"] ~ button[type="submit"]').click();
    await admin.waitForLoadState("domcontentloaded");
    await expectFlash(admin, "user_disabled");
    row = admin.locator(`[data-testid="user-row"][data-email="${a.email}"]`);
    await expect(row).toHaveClass(/is-dim/);

    // ログイン中のセッションは、userinfo が 401 になった時点で切れる（結果は 30 秒まで使い回す）
    await expect
      .poll(async () => {
        await page.goto(`${USER_URL}/instances`);
        return page.url().startsWith(`${USER_URL}/instances`);
      }, { timeout: 45_000, intervals: [5_000] })
      .toBe(false);
    expect(await loginRefused(page, a)).toBe("account_disabled");

    row = await adminUserRow(admin, a.email);
    await row.locator('form input[name="disabled"][value="false"] ~ button[type="submit"]').click();
    await admin.waitForLoadState("domcontentloaded");
    await expectFlash(admin, "user_enabled");
    await login(page, a);
  } finally {
    await ctx.close();
  }
});

test("管理者にすると管理者ポータルに入れるようになり、外すと入れなくなる", async ({ page, browser }) => {
  const a = await signupVerified(page, "grant");
  const ctx = await browser.newContext();
  try {
    const admin = await ctx.newPage();
    await adminLogin(admin);
    let row = await adminUserRow(admin, a.email);
    await expect(row).toHaveAttribute("data-admin", "false");
    await row.locator('form[action$="/admin"] button[type="submit"]').click();
    await admin.waitForLoadState("domcontentloaded");
    await expectFlash(admin, "admin_granted");
    await adminLogin(page, a);
    row = await adminUserRow(admin, a.email);
    await row.locator('form[action$="/admin"] button[type="submit"]').click();
    await admin.waitForLoadState("domcontentloaded");
    await expectFlash(admin, "admin_revoked");
    // portal は userinfo の結果を 30 秒まで使い回すので、それを過ぎると入れなくなる
    await expect
      .poll(async () => (await page.goto(`${ADMIN_URL}/users`))?.status(), { timeout: 45_000, intervals: [5_000] })
      .toBe(403);
  } finally {
    await ctx.close();
  }
});

test("メールの送信履歴に、利用者宛てのメールが出る", async ({ page, browser, track }) => {
  const a = await signupVerified(page, "mailhist");
  await login(page, a);
  const nb = newNetboxId("mh");
  track(await requestInstance(page, nb), nb);

  const ctx = await browser.newContext();
  try {
    const admin = await ctx.newPage();
    await adminLogin(admin);
    await expect
      .poll(async () => {
        await admin.goto(`${ADMIN_URL}/mail?status=sent`);
        return admin.locator("tbody tr", { hasText: a.email }).count();
      })
      .toBeGreaterThanOrEqual(2); // 確認メールと受付のメール
    await expect(admin.locator("tbody tr", { hasText: a.email }).first().locator("[class*='state-ok']")).toBeVisible();
    await shoot(admin, "admin-mail");
    // 管理者の画面のほかの一覧も、実物のデータで開ける
    await admin.goto(`${ADMIN_URL}/instances?q=${nb}`);
    await expect(admin.locator(`a.rowlink`)).toHaveCount(1);
    await shoot(admin, "admin-instances");
    await admin.goto(`${ADMIN_URL}/plugins`);
    await shoot(admin, "admin-plugins");
  } finally {
    await ctx.close();
  }
});

test("管理者は自分自身を無効にも、管理者から外すこともできない（最後の管理者を守る）", async ({ page }) => {
  await adminLogin(page);
  const row = await adminUserRow(page, ADMIN_EMAIL);
  await expect(row).toHaveCount(1);
  // 画面には自分を無効にするボタンが出ない
  await expect(row.locator("form")).toHaveCount(0);
  // 要求を偽造しても断る
  const selfId = (await row.getAttribute("data-user-id"))!;
  const csrf = await csrfOf(page);
  const r = await page.request.post(`${ADMIN_URL}/users/${selfId}/disabled`, {
    form: { csrf, disabled: "true", back: "/users" }, maxRedirects: 0,
  });
  expect(r.status()).toBe(303);
  await page.goto(`${ADMIN_URL}/users?q=${encodeURIComponent(ADMIN_EMAIL)}`);
  await expectFlash(page, "self_disable");
  const r2 = await page.request.post(`${ADMIN_URL}/users/${selfId}/admin`, {
    form: { csrf: await csrfOf(page), admin: "false", back: "/users" }, maxRedirects: 0,
  });
  expect(r2.status()).toBe(303);
  await page.goto(`${ADMIN_URL}/users?q=${encodeURIComponent(ADMIN_EMAIL)}`);
  await expectFlash(page, "self_revoke");
  await expect(page.locator(`[data-testid="user-row"][data-email="${ADMIN_EMAIL}"]`)).not.toHaveClass(/is-dim/);
  // まだ管理者としてログインできる
  await page.goto(`${ADMIN_URL}/`);
  await expect(page).toHaveURL(`${ADMIN_URL}/`);
});

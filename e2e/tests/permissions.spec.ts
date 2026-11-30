// 権限まわり：未確認、他人のインスタンス、管理者ポータル、CSRF、ログアウト、上限、登録済みのアドレス、
// パスワードの再設定と変更、パスキーでのログイン。登録・ログイン・アカウントの操作は auth（ID 基盤）の画面で行う。
import { test, expect } from "../helpers/fixtures";
import {
  addVirtualAuthenticator, adminLogin, adminLoginRefused, changePassword, login, loginRefused, loginWithPasskey, logout,
  newAccount, registerPasskey, requestPasswordReset, resetPassword, signup, signupVerified,
} from "../helpers/auth";
import { ADMIN_URL, ID_URL, USER_URL, newNetboxId, rand } from "../helpers/env";
import { waitForMail } from "../helpers/mailpit";
import { adminUserRow, csrfOf, requestInstance, submitRequest } from "../helpers/portal";
import { shoot } from "../helpers/shots";

test("メールアドレスが未確認のままではログインできない", async ({ page }) => {
  const a = newAccount("unverified");
  await signup(page, a);
  expect(await loginRefused(page, a)).toBe("email_unverified");
  await shoot(page, "auth-login-unverified");
});

test("登録済みのアドレスで登録しても画面は同じで、本人に「すでに登録されています」のメールが届く", async ({ page }) => {
  const a = await signupVerified(page, "exists");
  // 登録の有無を画面で漏らさない
  await signup(page, { ...a, name: "別の人", password: `pw-${rand(12)}` });
  await waitForMail(a.email, "account_exists");
  // 元のパスワードのまま使える
  await login(page, a);
});

test("他人のインスタンスは見えず、操作もできない", async ({ browser, track }) => {
  const ctxA = await browser.newContext();
  const ctxB = await browser.newContext();
  try {
    const pa = await ctxA.newPage();
    const pb = await ctxB.newPage();
    const a = await signupVerified(pa, "owner");
    const b = await signupVerified(pb, "other");
    await login(pa, a);
    await login(pb, b);
    const nb = newNetboxId("own");
    const id = await requestInstance(pa, nb);
    track(id, nb);

    await pb.goto(`${USER_URL}/instances`);
    await expect(pb.locator(`a[href="/instances/${id}"]`)).toHaveCount(0);
    expect((await pb.goto(`${USER_URL}/instances/${id}`))?.status()).toBe(404);
    await shoot(pb, "user-other-404");
    const st = await pb.request.get(`${USER_URL}/instances/${id}/status`, { headers: { Accept: "application/json" } });
    expect(await st.json()).toMatchObject({ sig: "gone" });
    await pb.goto(`${USER_URL}/instances`);
    const csrf = await csrfOf(pb);
    for (const path of ["delete", "extend", "plugins"]) {
      const r = await pb.request.post(`${USER_URL}/instances/${id}/${path}`, { form: { csrf, confirm: nb }, maxRedirects: 0 });
      expect(r.status()).toBe(404);
    }
    await pa.goto(`${USER_URL}/instances/${id}`);
    await expect(pa.locator(".inst-head [data-status]")).toHaveAttribute("data-status", "pending");
  } finally {
    await ctxA.close();
    await ctxB.close();
  }
});

test("グループの無い利用者は管理者ポータルに入れない", async ({ page }) => {
  const a = await signupVerified(page, "noadmin");
  expect(await adminLoginRefused(page, a)).toBe("forbidden");
  await shoot(page, "auth-forbidden-admin");
  // 利用者ポータルにログインしていても、管理者ポータルの画面は auth で止まる（Cookie も別）
  await login(page, a);
  await page.goto(`${ADMIN_URL}/users`);
  await expect(page).toHaveURL(new RegExp(`^${ID_URL.replace(/[.]/g, "\\.")}/`));
  await expect(page.getByTestId("forbidden")).toBeVisible();
});

test("CSRF トークンのない POST は拒否される", async ({ page }) => {
  // ログイン前の POST /logout は、消すものが無いのでトップに戻すだけ
  const anon = await page.request.post(`${USER_URL}/logout`, { form: {}, maxRedirects: 0 });
  expect(anon.status()).toBe(303);
  expect(anon.headers()["location"]).toBe("/");
  const a = await signupVerified(page, "csrf");
  await login(page, a);
  const nb = newNetboxId("csrf");
  const forms: Record<string, string>[] = [{ netbox_id: nb }, { netbox_id: nb, csrf: "forged" }];
  for (const form of forms) {
    const r = await page.request.post(`${USER_URL}/instances/new`, { form, maxRedirects: 0 });
    expect(r.status()).toBe(403);
  }
  const noToken = await page.request.post(`${USER_URL}/logout`, { form: {}, maxRedirects: 0 });
  expect(noToken.status()).toBe(403);
  // 正しいトークンでも、別のオリジンから送られたものは断る
  await page.goto(`${USER_URL}/instances`);
  const csrf = await csrfOf(page);
  const cross = await page.request.post(`${USER_URL}/logout`, {
    form: { csrf }, headers: { Origin: "http://evil.example" }, maxRedirects: 0,
  });
  expect(cross.status()).toBe(403);
  await page.goto(`${USER_URL}/instances`);
  await expect(page.locator("a.irow")).toHaveCount(0);
  await expect(page.locator('form[action="/logout"]')).toHaveCount(1);
});

test("ログアウトしたあとは保護された画面からログインに戻され、auth のセッションも切れる", async ({ page }) => {
  const a = await signupVerified(page, "logout");
  await login(page, a);
  await logout(page);
  await expect(page.getByTestId("flash")).toHaveAttribute("data-flash", "signed_out");
  for (const path of ["/instances", "/instances/new"]) {
    const r = await page.request.get(`${USER_URL}${path}`, { maxRedirects: 0 });
    expect(r.status()).toBe(303);
    expect(r.headers()["location"]).toBe(`/login?next=${encodeURIComponent(path)}`);
  }
  // auth でもログアウトしているので、ログインの画面が出る（自動では入らない）
  await page.goto(`${USER_URL}/instances`);
  await expect(page).toHaveURL(new RegExp(`^${ID_URL.replace(/[.]/g, "\\.")}/login\\?`));
  // next を付けたログインで元の画面に戻る
  await login(page, a, "/instances/new");
  await expect(page).toHaveURL(`${USER_URL}/instances/new`);
});

test("上限（3 個）を超える申請は断られる", async ({ page, track }) => {
  const a = await signupVerified(page, "quota");
  await login(page, a);
  for (let i = 0; i < 3; i++) {
    const nb = newNetboxId("q");
    track(await requestInstance(page, nb), nb);
  }
  expect(await submitRequest(page, newNetboxId("q"))).toBe(422);
  await expect(page.getByTestId("form-message")).toHaveAttribute("data-code", "quota_exceeded");
  await shoot(page, "user-new-quota");
  await page.goto(`${USER_URL}/instances`);
  await expect(page.locator("a.irow")).toHaveCount(3);
});

test("パスキーを登録して、パスキーで portal にログインできる", async ({ browser }) => {
  const ctx = await browser.newContext();
  try {
    const page = await ctx.newPage();
    await addVirtualAuthenticator(ctx, page);
    const a = await signupVerified(page, "passkey");
    await login(page, a);
    await registerPasskey(page);
    await page.goto(`${USER_URL}/instances`);
    await logout(page);
    await loginWithPasskey(page, "/instances/new");
    await expect(page).toHaveURL(`${USER_URL}/instances/new`);
    await shoot(page, "user-new-after-passkey");
  } finally {
    await ctx.close();
  }
});

test("パスワードの再設定：パスキーとほかのセッションは消え、古いパスワードとリンクは使えなくなる", async ({ browser }) => {
  const ctx = await browser.newContext();
  const other = await browser.newContext();
  const adminCtx = await browser.newContext();
  try {
    const page = await ctx.newPage();
    await addVirtualAuthenticator(ctx, page);
    const a = await signupVerified(page, "reset");
    const old = { ...a };
    await login(page, a);
    await registerPasskey(page); // 再設定で消えることを確かめるため
    const po = await other.newPage();
    await login(po, a);

    const link = await requestPasswordReset(page, a);
    await resetPassword(page, a, link, `new-${rand(10)}-pass`);
    // この端末の portal の Cookie も捨てて、ログインからやり直す
    await ctx.clearCookies();

    expect(await loginRefused(page, old)).toBe("invalid_credentials");
    await login(page, a);
    // ほかの端末の portal のセッションは、userinfo が 401 になった時点で切れる（結果は 30 秒まで使い回す）
    await expect
      .poll(async () => {
        await po.goto(`${USER_URL}/instances`);
        return po.url().startsWith(`${USER_URL}/instances`);
      }, { timeout: 45_000, intervals: [5_000] })
      .toBe(false);
    // パスキーはすべて消える
    const admin = await adminCtx.newPage();
    await adminLogin(admin);
    const row = await adminUserRow(admin, a.email);
    await expect(row.getByTestId("passkey-count")).toHaveText("0");
    // 同じリンクは二度使えない
    await page.goto(link);
    await expect(page.getByTestId("message")).toHaveAttribute("data-code", "token_invalid");
  } finally {
    await ctx.close();
    await other.close();
    await adminCtx.close();
  }
});

test("アカウントの画面でパスワードを変えられる", async ({ page }) => {
  const a = await signupVerified(page, "chpw");
  await login(page, a);
  const old = { ...a };
  await changePassword(page, a, `changed-${rand(10)}`);
  await shoot(page, "auth-account");
  // アカウントの画面から利用者ポータルに戻れる（clients.yaml の home_url）。
  // HaaS を足したので「戻る」は NaaS と HaaS の 2 つ並ぶ。NaaS の利用者ポータルへのものを押す
  await page.locator(`[data-testid="home-link"][href="${USER_URL}/"]`).click();
  await expect(page).toHaveURL(new RegExp(`^${USER_URL}/`));
  await page.goto(`${USER_URL}/instances`);
  await logout(page);
  expect(await loginRefused(page, old)).toBe("invalid_credentials");
  await login(page, a);
});

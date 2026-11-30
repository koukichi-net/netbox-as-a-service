// 認証まわりの画面操作をここに集める。各試験はここの関数だけを呼ぶ。
// 登録、メール確認、ログイン、パスワードの再設定と変更、パスキーは ID 基盤（auth、ID_URL）の画面で行い、
// portal は OIDC で auth とつながる（design.md 12 章）。
import { expect, type BrowserContext, type CDPSession, type Page } from "@playwright/test";
import { ADMIN_EMAIL, ADMIN_URL, HAAS_URL, ID_URL, USER_URL, adminPassword, newEmail, rand } from "./env";
import { linkIn, waitForMail } from "./mailpit";

export type Account = { email: string; password: string; name: string };

export function newAccount(tag: string): Account {
  return { email: newEmail(tag), password: `pw-${rand(8)}-${rand(8)}`, name: `E2E ${tag} ${rand(4)}` };
}

export const adminAccount = (): Account => ({ email: ADMIN_EMAIL, password: adminPassword(), name: "admin" });

const message = (page: Page) => page.getByTestId("message");

/** auth が回数の上限（429）を返していたら、分かりやすいエラーで止める。 */
export async function failOn429(page: Page) {
  const m = message(page);
  if ((await m.count()) > 0 && (await m.getAttribute("data-code")) === "too_many_requests") {
    throw new Error(
      "auth が 429（回数の上限）を返しました。E2E は同じ IP から多数の登録とログインを行うので、" +
        "開発環境の auth には RATE_LIMIT_*（design.md 12 章）をゆるめた値を渡してください",
    );
  }
}

async function submit(page: Page, selector: string) {
  await page.locator(`${selector} button[type="submit"]`).first().click();
  await page.waitForLoadState("domcontentloaded");
  await failOn429(page);
}

/** auth の登録画面で登録する（確認メールは開かない）。登録済みのアドレスでも画面は同じになる。 */
export async function signup(page: Page, a: Account) {
  await page.goto(`${ID_URL}/signup`);
  await failOn429(page);
  await page.locator("#display_name").fill(a.name);
  await page.locator("#email").fill(a.email);
  await page.locator("#password").fill(a.password);
  await submit(page, 'form[action="/signup"]');
  await expect(message(page)).toHaveAttribute("data-code", "signup_done");
}

/** 確認メールのリンクを開く。 */
export async function verifyEmail(page: Page, a: Account) {
  const mail = await waitForMail(a.email, "verify_email");
  const link = linkIn(mail.text, "/verify?token=");
  expect(link.startsWith(`${ID_URL}/verify?token=`)).toBe(true);
  await page.goto(link);
  await failOn429(page);
  await expect(message(page)).toHaveAttribute("data-code", "verified");
}

/** 登録してメールを確認し、確認済みのアカウントを返す。 */
export async function signupVerified(page: Page, tag: string): Promise<Account> {
  const a = newAccount(tag);
  await signup(page, a);
  await verifyEmail(page, a);
  return a;
}

/** portal の /login から auth のログイン画面へ移り、パスワードを入れて送る（結果は確かめない）。 */
async function passwordAtAuth(page: Page, start: string, a: Account) {
  await page.goto(start);
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login\\?`));
  await failOn429(page);
  await page.locator("#email").fill(a.email);
  await page.locator("#password").fill(a.password);
  await submit(page, "form[data-login-form]");
}

function escapeRe(s: string) {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

/** 利用者ポータルにログインし、portal に戻ったことを確かめる。
 * auth にログイン済みなら、ログインの画面を出さずに戻ってくる。 */
export async function login(page: Page, a: Account, next?: string) {
  const start = `${USER_URL}/login${next ? `?next=${encodeURIComponent(next)}` : ""}`;
  await page.goto(start);
  if (page.url().startsWith(`${ID_URL}/login`)) {
    await failOn429(page);
    await page.locator("#email").fill(a.email);
    await page.locator("#password").fill(a.password);
    await submit(page, "form[data-login-form]");
  }
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(USER_URL)}/(?!login)`));
}

/** 利用者ポータルへのログインが auth で断られることを確かめ、エラーコードを返す。 */
export async function loginRefused(page: Page, a: Account): Promise<string> {
  await passwordAtAuth(page, `${USER_URL}/login`, a);
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login`));
  const msg = page.getByTestId("form-message");
  await expect(msg).toBeVisible();
  return (await msg.getAttribute("data-code")) ?? "";
}

/** auth のログアウトの確認画面（portal は id_token_hint を付けずに end_session へ送るので、auth が確認を挟む）で
 * 「ログアウトする」を押す。確認画面が出なければ何もしない。 */
async function confirmAuthLogout(page: Page) {
  await page.waitForLoadState("domcontentloaded");
  if (page.url().startsWith(`${ID_URL}/logout`)) {
    await page.locator('main form[action="/logout"] button[type="submit"]').click();
  }
}

/** 利用者ポータルからログアウトする（portal のセッションを消し、auth の end_session と確認画面を経てトップに戻る）。 */
export async function logout(page: Page) {
  await page.locator('form[action="/logout"] button[type="submit"]').first().click();
  await confirmAuthLogout(page);
  await expect(page).toHaveURL(`${USER_URL}/`);
  await expect(page.locator('form[action="/logout"]')).toHaveCount(0);
}

/** 管理者ポータルにログインする（既定は最初の管理者）。 */
export async function adminLogin(page: Page, a: Account = adminAccount()) {
  await page.goto(`${ADMIN_URL}/login`);
  // auth にログイン済みなら、そのまま戻ってくる
  if (page.url().startsWith(ID_URL)) {
    await failOn429(page);
    await page.locator("#email").fill(a.email);
    await page.locator("#password").fill(a.password);
    await submit(page, "form[data-login-form]");
  }
  await expect(page).toHaveURL(`${ADMIN_URL}/`);
}

/** 管理者ポータルに入れないことを確かめる。auth が「権限がありません」の画面を出す（required_group）。 */
export async function adminLoginRefused(page: Page, a: Account): Promise<string> {
  await page.goto(`${ADMIN_URL}/login`);
  if (page.url().startsWith(`${ID_URL}/login`)) {
    await page.locator("#email").fill(a.email);
    await page.locator("#password").fill(a.password);
    await submit(page, "form[data-login-form]");
  }
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/`));
  await expect(page.getByTestId("forbidden")).toBeVisible();
  return "forbidden";
}

/** 管理者ポータルからログアウトする。戻り先の /login は auth のログイン画面へ送る。 */
export async function adminLogout(page: Page) {
  await page.locator('form[action="/logout"] button[type="submit"]').first().click();
  await confirmAuthLogout(page);
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login`));
}

/** auth でパスワードの再設定を依頼し、届いたリンクを返す。 */
export async function requestPasswordReset(page: Page, a: Account): Promise<string> {
  await page.goto(`${ID_URL}/forgot`);
  await failOn429(page);
  await page.locator("#email").fill(a.email);
  await submit(page, 'form[action="/forgot"]');
  await expect(message(page)).toHaveAttribute("data-code", "forgot_done");
  const mail = await waitForMail(a.email, "password_reset");
  return linkIn(mail.text, "/reset?token=");
}

/** 再設定のリンクを開いて新しいパスワードを決める。成功したら a.password を書き換える。
 * 再設定すると、その利用者のパスキーはすべて消え、すべてのセッションとトークンが失効する。 */
export async function resetPassword(page: Page, a: Account, link: string, newPassword: string) {
  await page.goto(link);
  await failOn429(page);
  await page.locator("#password").fill(newPassword);
  await page.locator("#password_confirm").fill(newPassword);
  await submit(page, 'form[action="/reset"]');
  await expect(message(page)).toHaveAttribute("data-code", "reset_done");
  a.password = newPassword;
}

/** 利用者ポータルのメニューから auth のアカウントの画面を開く。 */
export async function openAccount(page: Page) {
  await page.goto(`${USER_URL}/instances`);
  await page.getByTestId("account-link").click();
  await expect(page).toHaveURL(`${ID_URL}/account`);
}

/** auth のアカウントの画面でパスワードを変える。成功したら a.password を書き換える。 */
export async function changePassword(page: Page, a: Account, newPassword: string) {
  await openAccount(page);
  await page.locator("#current_password").fill(a.password);
  await page.locator("#new_password").fill(newPassword);
  await page.locator("#new_password_confirm").fill(newPassword);
  await submit(page, 'form[action="/account/password"]');
  await expect(page.getByTestId("flash")).toHaveAttribute("data-flash", "password_changed");
  a.password = newPassword;
}

// ---- パスキー（Chromium の仮想認証器を CDP で使う） ----

/** 仮想認証器を付ける（resident key と UV に対応し、操作を自動で承認する）。自動入力の候補は止める。 */
export async function addVirtualAuthenticator(ctx: BrowserContext, page: Page): Promise<CDPSession> {
  // 候補（conditional UI）が出ると、ボタンを押す前にログインしてしまうので止める
  await ctx.addInitScript(() => {
    const pkc = (window as unknown as { PublicKeyCredential?: { isConditionalMediationAvailable?: () => Promise<boolean> } }).PublicKeyCredential;
    if (pkc) pkc.isConditionalMediationAvailable = async () => false;
  });
  const cdp = await ctx.newCDPSession(page);
  await cdp.send("WebAuthn.enable", { enableUI: false });
  await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2", ctap2Version: "ctap2_1", transport: "internal",
      hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true,
    },
  });
  return cdp;
}

/** auth のアカウントの画面でパスキーを登録する（ログインの直後なら本人確認は済んでいる）。 */
export async function registerPasskey(page: Page) {
  await openAccount(page);
  await page.locator("[data-passkey-register]").click();
  await expect(page.getByTestId("flash")).toHaveAttribute("data-flash", "passkey_added");
}

/** 利用者ポータルの /login から、auth の「パスキーでログイン」で入る。 */
export async function loginWithPasskey(page: Page, next?: string) {
  await page.goto(`${USER_URL}/login${next ? `?next=${encodeURIComponent(next)}` : ""}`);
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login\\?`));
  await failOn429(page);
  await page.locator("[data-passkey-login]").click();
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(USER_URL)}/(?!login)`));
}

// ---- HaaS の利用者ポータル（同じ ID 基盤のアカウントで入る）----

/** HaaS の利用者ポータルにログインし、ポータルに戻ったことを確かめる（login と同じ流れで、入口が HAAS_URL）。 */
export async function haasLogin(page: Page, a: Account, next?: string) {
  await page.goto(`${HAAS_URL}/login${next ? `?next=${encodeURIComponent(next)}` : ""}`);
  if (page.url().startsWith(`${ID_URL}/login`)) {
    await failOn429(page);
    await page.locator("#email").fill(a.email);
    await page.locator("#password").fill(a.password);
    await submit(page, "form[data-login-form]");
  }
  await expect(page).toHaveURL(new RegExp(`^${escapeRe(HAAS_URL)}/(?!login)`));
}

/** HaaS の利用者ポータルからログアウトする。 */
export async function haasLogout(page: Page) {
  await page.locator('form[action="/logout"] button[type="submit"]').first().click();
  await confirmAuthLogout(page);
  await expect(page).toHaveURL(`${HAAS_URL}/`);
  await expect(page.locator('form[action="/logout"]')).toHaveCount(0);
}

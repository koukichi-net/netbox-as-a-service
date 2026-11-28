// インスタンスと管理者の操作（認証の画面以外）。要素は id・name・data 属性で特定し、画面の文言には頼らない。
import { expect, type Page } from "@playwright/test";
import { ADMIN_URL, USER_URL } from "./env";

export const flash = (page: Page) => page.getByTestId("flash");

export async function expectFlash(page: Page, code: string) {
  await expect(flash(page)).toHaveAttribute("data-flash", code);
}

/** 申請画面で netbox_id を打ち込み、空き確認の結果（data-state）を待つ。 */
export async function checkNetboxId(page: Page, id: string, state: string) {
  if (!page.url().endsWith("/instances/new")) await page.goto(`${USER_URL}/instances/new`);
  const input = page.locator("#netbox_id");
  await input.fill("");
  await input.pressSequentially(id);
  await expect(page.locator("#netbox_id-check")).toHaveAttribute("data-state", state);
}

/** 申請する。成功したらインスタンスの ID を返す。 */
export async function requestInstance(page: Page, netboxId: string, opts: { plugins?: string[]; note?: string } = {}): Promise<string> {
  await page.goto(`${USER_URL}/instances/new`);
  await page.locator("#netbox_id").fill(netboxId);
  for (const p of opts.plugins ?? []) await page.locator(`input[name="plugins"][value="${p}"]`).check();
  if (opts.note) await page.locator("#note").fill(opts.note);
  await page.locator('form[action="/instances/new"] button[type="submit"]').click();
  await expect(page).toHaveURL(/\/instances\/[0-9A-Z]{26}$/);
  await expectFlash(page, "requested");
  return page.url().split("/").pop()!;
}

/** 申請の送信を試み、断られたときの応答（状態コードと画面）を返す。 */
export async function submitRequest(page: Page, netboxId: string) {
  await page.goto(`${USER_URL}/instances/new`);
  await page.locator("#netbox_id").fill(netboxId);
  const [res] = await Promise.all([
    page.waitForResponse((r) => r.url().endsWith("/instances/new") && r.request().method() === "POST"),
    page.locator('form[action="/instances/new"] button[type="submit"]').click(),
  ]);
  await page.waitForLoadState("domcontentloaded");
  return res.status();
}

/** 選べるプラグインのキーを返す。 */
export async function pluginKeys(page: Page): Promise<string[]> {
  await page.goto(`${USER_URL}/instances/new`);
  return page.locator('input[name="plugins"]').evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value));
}

export const statusBadge = (page: Page) => page.locator(".inst-head [data-status]");

/** 詳細画面で、確認の入力をして取り下げ・削除する（利用者・管理者共通）。 */
export async function confirmDelete(page: Page, netboxId: string) {
  await page.locator("#confirm").fill(netboxId);
  await page.locator("[data-confirm-button]").click();
  await page.waitForLoadState("domcontentloaded");
}

/** 管理者：承認待ちの一覧から却下する。 */
export async function adminReject(page: Page, instanceId: string, reason: string) {
  await page.goto(`${ADMIN_URL}/`);
  const req = page.locator(`#req-${instanceId}`);
  await req.locator("details.reject summary").click();
  await req.locator(`#reason-${instanceId}`).fill(reason);
  await req.locator(`form[action="/instances/${instanceId}/reject"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expectFlash(page, "rejected");
}

/** 管理者：承認待ちの一覧から承認する。 */
export async function adminApprove(page: Page, instanceId: string) {
  await page.goto(`${ADMIN_URL}/`);
  await page.locator(`#req-${instanceId} form[action="/instances/${instanceId}/approve"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expectFlash(page, "approved");
}

/** 管理者：利用者画面の行（メールアドレスで特定）。 */
export async function adminUserRow(page: Page, email: string) {
  await page.goto(`${ADMIN_URL}/users?q=${encodeURIComponent(email)}`);
  return page.locator(`[data-testid="user-row"][data-email="${email}"]`);
}

/** フォームと同じ CSRF トークンを画面から読む（偽造した要求の試験に使う）。 */
export async function csrfOf(page: Page): Promise<string> {
  return (await page.locator('input[name="csrf"]').first().inputValue()) ?? "";
}

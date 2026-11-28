// ログイン切れ：申請画面を開いたまま ID 基盤でログアウトすると、空き確認がその旨を出し、
// そのまま送信してもログインし直したあとに入力が戻る（申請は作られない）。
import { test, expect } from "../helpers/fixtures";
import { failOn429, login, signupVerified } from "../helpers/auth";
import { ID_URL, USER_URL, newNetboxId } from "../helpers/env";
import { expectFlash } from "../helpers/portal";
import { shoot } from "../helpers/shots";

const escapeRe = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

test("ID 基盤でログアウトしたあとの申請画面：ログイン切れを出し、入力を失わない", async ({ page, context }) => {
  const user = await signupVerified(page, "expired");
  const netboxId = newNetboxId("ex");
  const note = `ログイン切れの試験です <b>${netboxId}</b>`;
  let plugin = "";

  await test.step("ログインして申請画面を開く", async () => {
    await login(page, user, "/instances/new");
    await expect(page).toHaveURL(`${USER_URL}/instances/new`);
    plugin = (await page.locator('input[name="plugins"]').first().getAttribute("value")) ?? "";
    expect(plugin).not.toBe("");
  });

  await test.step("別のタブで ID 基盤の画面からログアウトする", async () => {
    const idTab = await context.newPage();
    await idTab.goto(`${ID_URL}/logout`);
    await idTab.locator('main form[action="/logout"] button[type="submit"]').click();
    await expect(idTab).toHaveURL(`${ID_URL}/logged-out`);
    await idTab.close();
  });

  await test.step("NetBox ID を打つと「ログインが切れました」が出る（「確かめています」で止まらない）", async () => {
    // 利用者ポータルは画面の表示と空き確認では userinfo の結果を 30 秒覚えるので、それが切れるのを待つ
    await page.waitForTimeout(31_000);
    await page.locator("#netbox_id").pressSequentially(netboxId);
    const check = page.locator("#netbox_id-check");
    await expect(check).toHaveAttribute("data-state", "unauthenticated");
    await expect(check).toContainText("ログインが切れました");
    const relogin = check.locator("[data-check-login]");
    await expect(relogin).toBeVisible();
    await expect(relogin).toHaveAttribute("href", "/login?next=/instances/new");
    await shoot(page, "user-new-session-expired");
  });

  await test.step("そのまま送信し、ログインし直すと申請画面に入力が戻り、お知らせが出る", async () => {
    await page.locator(`input[name="plugins"][value="${plugin}"]`).check();
    await page.locator("#note").fill(note);
    await page.locator('form[action="/instances/new"] button[type="submit"]').click();
    // 利用者ポータルのログインから、ID 基盤のログイン画面へ（ID 基盤でもログアウトしている）
    await expect(page).toHaveURL(new RegExp(`^${escapeRe(ID_URL)}/login\\?`));
    await failOn429(page);
    await page.locator("#email").fill(user.email);
    await page.locator("#password").fill(user.password);
    await page.locator('form[data-login-form] button[type="submit"]').first().click();

    await expect(page).toHaveURL(`${USER_URL}/instances/new`);
    await expectFlash(page, "session_expired_draft");
    await expect(page.locator("#netbox_id")).toHaveValue(netboxId);
    await expect(page.locator(`input[name="plugins"][value="${plugin}"]`)).toBeChecked();
    await expect(page.locator("#note")).toHaveValue(note);
    // 戻した ID の空き確認は、ログインし直したので結果が出る
    await expect(page.locator("#netbox_id-check")).toHaveAttribute("data-state", "available");
    await shoot(page, "user-new-restored");
  });

  await test.step("申請は作られていない", async () => {
    await page.goto(`${USER_URL}/instances`);
    await expect(page.locator("a.irow")).toHaveCount(0);
  });
});

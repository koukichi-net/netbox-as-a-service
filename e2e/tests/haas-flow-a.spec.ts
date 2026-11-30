// HaaS の流れ A：登録 → NaaS と同じアカウントで HaaS にログイン → ID 基盤のアカウントの画面に「Headscale as a Service に戻る」
// → 空き確認 → 申請 → 管理者が /haas/ で却下 → 利用者に理由とメール → 取り下げ
import { adminLogin, haasLogin, login, newAccount, signup, verifyEmail } from "../helpers/auth";
import { ADMIN_EMAIL, ADMIN_URL, HAAS_URL, ID_URL, USER_URL, newHeadscaleId, rand } from "../helpers/env";
import { waitForMail } from "../helpers/mailpit";
import { expectFlash, statusBadge } from "../helpers/portal";
import {
  test, expect, checkHeadscaleId, haasAdminReject, haasConfirmDelete, haasRequest, haasSubmitRequest, mailFrom,
} from "../helpers/haas";
import { shoot } from "../helpers/shots";

test("HaaS 流れ A：NaaS と同じアカウントで入り、申請して却下され、取り下げる", async ({ page, browser, haasTrack }) => {
  const user = newAccount("haasa");
  const headscaleId = newHeadscaleId("ha");
  const reason = `用途の記載がありません ${rand(6)}`;
  let instanceId = "";

  await test.step("HaaS のトップの「アカウントを作る」は ID 基盤の登録に進む。登録してメールを確認する", async () => {
    await page.goto(`${HAAS_URL}/`);
    await shoot(page, "haas-home");
    await expect(page.locator(`main a[href="${ID_URL}/signup"]`).first()).toBeVisible();
    await signup(page, user);
    await verifyEmail(page, user);
  });

  await test.step("同じアカウントで NaaS と HaaS の両方に入れる", async () => {
    await login(page, user);
    await expect(page).toHaveURL(`${USER_URL}/instances`);
    await haasLogin(page, user);
    await expect(page).toHaveURL(`${HAAS_URL}/instances`);
    await expect(page.locator("a.irow")).toHaveCount(0);
    await shoot(page, "haas-instances-empty");
  });

  await test.step("HaaS のメニューから ID 基盤のアカウントの画面へ。「Headscale as a Service に戻る」で HaaS に戻る", async () => {
    await page.goto(`${HAAS_URL}/instances`);
    await page.getByTestId("account-link").click();
    await expect(page).toHaveURL(`${ID_URL}/account`);
    const back = page.locator(`[data-testid="home-link"][href="${HAAS_URL}/"]`);
    await expect(back).toHaveText(/Headscale as a Service に戻る/);
    await shoot(page, "haas-auth-account");
    await back.click();
    await expect(page).toHaveURL(`${HAAS_URL}/`);
    // ポータルの /account は ID 基盤のアカウントの画面へ転送する
    await page.goto(`${HAAS_URL}/account`);
    await expect(page).toHaveURL(`${ID_URL}/account`);
  });

  await test.step("Headscale ID の空きを確かめる（規則違反、予約語、HaaS で足した予約語）", async () => {
    await page.goto(`${HAAS_URL}/instances/new`);
    await checkHeadscaleId(page, "ab--cd", "invalid_format");
    await checkHeadscaleId(page, "-abc", "invalid_format");
    await checkHeadscaleId(page, "admin", "reserved");
    for (const w of ["headscale", "tailscale", "derp", "controlplane"]) await checkHeadscaleId(page, w, "reserved");
    await checkHeadscaleId(page, headscaleId, "available");
    await shoot(page, "haas-new-available");
    expect(await haasSubmitRequest(page, "headscale")).toBe(422);
    await expect(page.locator("#headscale_id-error")).toBeVisible();
    await shoot(page, "haas-new-error");
  });

  await test.step("申請する", async () => {
    instanceId = await haasRequest(page, headscaleId, { note: "HaaS の結合試験の申請です" });
    haasTrack(instanceId, headscaleId);
    await expect(statusBadge(page)).toHaveAttribute("data-status", "pending");
    await shoot(page, "haas-pending");
  });

  await test.step("一覧に承認待ちで出る。同じ ID は使用済みになる", async () => {
    await page.goto(`${HAAS_URL}/instances`);
    const row = page.locator(`a.irow[href="/instances/${instanceId}"]`);
    await expect(row.locator("[data-status]")).toHaveAttribute("data-status", "pending");
    await shoot(page, "haas-instances");
    await checkHeadscaleId(page, headscaleId, "taken");
    expect(await haasSubmitRequest(page, headscaleId)).toBe(422);
    await expect(page.locator("#headscale_id-error")).toBeVisible();
  });

  await test.step("受付のメールが利用者と管理者に届く（差出人は Headscale as a Service）", async () => {
    const m = await waitForMail(user.email, "haas_request_received", { contains: headscaleId });
    expect(await mailFrom(m.id)).toMatch(/^Headscale as a Service <haas-admin@iikanzi\.com>$/);
    await waitForMail(ADMIN_EMAIL, "haas_admin_new_request", { contains: headscaleId });
  });

  await test.step("NaaS の利用者ポータルには HaaS の申請が出ない", async () => {
    await page.goto(`${USER_URL}/instances`);
    await expect(page.locator("a.irow")).toHaveCount(0);
  });

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  try {
    await test.step("管理者ポータルの /haas/ の承認待ちに出る。NaaS の承認待ちには出ない", async () => {
      await adminLogin(admin);
      await expect(admin.locator(`#req-${instanceId}`)).toHaveCount(0);
      await admin.goto(`${ADMIN_URL}/haas/`);
      await expect(admin.locator(`#req-${instanceId}`)).toBeVisible();
      await expect(admin.locator(`#req-${instanceId}`)).toContainText(user.email);
      await expect(admin.locator('.product-switch a[data-product="haas"]')).toHaveAttribute("aria-current", "true");
      await shoot(admin, "admin-haas-queue");
    });

    await test.step("理由をつけて却下する", async () => {
      await haasAdminReject(admin, instanceId, reason);
      await expect(admin.locator(`#req-${instanceId}`)).toHaveCount(0);
      await admin.goto(`${ADMIN_URL}/haas/instances/${instanceId}`);
      await expect(statusBadge(admin)).toHaveAttribute("data-status", "rejected");
      await expect(admin.locator(".quote-body")).toHaveText(reason);
      await shoot(admin, "admin-haas-instance-rejected");
    });
  } finally {
    await adminCtx.close();
  }

  await test.step("利用者側に理由が出て、却下のメールが届く", async () => {
    await page.goto(`${HAAS_URL}/instances/${instanceId}`);
    await expect(statusBadge(page)).toHaveAttribute("data-status", "rejected");
    await expect(page.locator(".quote-body")).toHaveText(reason);
    await shoot(page, "haas-rejected");
    const mail = await waitForMail(user.email, "haas_request_rejected", { contains: reason });
    expect(mail.text).toContain(headscaleId);
  });

  await test.step("取り下げると一覧から消え、ID がまた使える", async () => {
    await haasConfirmDelete(page, headscaleId);
    await expect(page).toHaveURL(`${HAAS_URL}/instances`);
    await expectFlash(page, "withdrawn");
    await expect(page.locator(`a.irow[href="/instances/${instanceId}"]`)).toHaveCount(0);
    expect((await page.goto(`${HAAS_URL}/instances/${instanceId}`))?.status()).toBe(404);
    await checkHeadscaleId(page, headscaleId, "available");
  });
});

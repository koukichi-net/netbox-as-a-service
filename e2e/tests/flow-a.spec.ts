// 流れ A：登録 → 確認 → ログイン → 空き確認 → 申請 → 管理者が却下 → 利用者に理由とメール → 取り下げ
import { test, expect } from "../helpers/fixtures";
import { adminLogin, login, newAccount, signup, verifyEmail } from "../helpers/auth";
import { ADMIN_EMAIL, ADMIN_URL, ID_URL, USER_URL, newNetboxId, rand } from "../helpers/env";
import { waitForMail } from "../helpers/mailpit";
import {
  adminReject, checkNetboxId, confirmDelete, expectFlash, pluginKeys, requestInstance, statusBadge, submitRequest,
} from "../helpers/portal";
import { shoot } from "../helpers/shots";

test("流れ A：申請して却下され、取り下げる", async ({ page, browser, track }) => {
  const user = newAccount("flowa");
  const netboxId = newNetboxId("fa");
  const reason = `用途の記載がありません ${rand(6)}`;
  let instanceId = "";

  await test.step("トップページの「アカウントを作る」から auth で登録し、確認メールのリンクを開く", async () => {
    await page.goto(`${USER_URL}/`);
    await shoot(page, "user-home");
    await expect(page.locator(`a[href="${ID_URL}/signup"]`).first()).toBeVisible();
    await signup(page, user);
    await shoot(page, "auth-signup-done");
    await verifyEmail(page, user);
    await shoot(page, "auth-verify-ok");
  });

  await test.step("ログインする（auth の画面を経て、最初は空の一覧）", async () => {
    await login(page, user);
    await expect(page).toHaveURL(`${USER_URL}/instances`);
    await expect(page.locator("a.irow")).toHaveCount(0);
    await shoot(page, "user-instances-empty");
  });

  await test.step("NetBox ID の空きを確かめる（規則違反、予約語）", async () => {
    await page.goto(`${USER_URL}/instances/new`);
    await checkNetboxId(page, "ab--cd", "invalid_format");
    await checkNetboxId(page, "-abc", "invalid_format");
    await checkNetboxId(page, "admin", "reserved");
    await checkNetboxId(page, netboxId, "available");
    await shoot(page, "user-new-available");
    // サーバー側でも断る
    expect(await submitRequest(page, "netbox")).toBe(422);
    await expect(page.locator("#netbox_id-error")).toBeVisible();
    await shoot(page, "user-new-error");
  });

  await test.step("申請する", async () => {
    const plugins = (await pluginKeys(page)).slice(0, 2);
    instanceId = await requestInstance(page, netboxId, { plugins, note: "結合試験の申請です" });
    track(instanceId, netboxId);
    await expect(statusBadge(page)).toHaveAttribute("data-status", "pending");
    await shoot(page, "user-pending");
  });

  await test.step("一覧に承認待ちで出る。同じ ID は使用済みになる", async () => {
    await page.goto(`${USER_URL}/instances`);
    const row = page.locator(`a.irow[href="/instances/${instanceId}"]`);
    await expect(row.locator("[data-status]")).toHaveAttribute("data-status", "pending");
    await shoot(page, "user-instances");
    await checkNetboxId(page, netboxId, "taken");
    await shoot(page, "user-new-taken");
    expect(await submitRequest(page, netboxId)).toBe(422);
    await expect(page.locator("#netbox_id-error")).toBeVisible();
  });

  await test.step("受付のメールが利用者と管理者に届く", async () => {
    await waitForMail(user.email, "request_received", { contains: netboxId });
    await waitForMail(ADMIN_EMAIL, "admin_new_request", { contains: netboxId });
  });

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  try {
    await test.step("管理者ポータルの承認待ちに出る", async () => {
      await adminLogin(admin);
      await expect(admin.locator(`#req-${instanceId}`)).toBeVisible();
      await expect(admin.locator(`#req-${instanceId}`)).toContainText(user.email);
      await shoot(admin, "admin-queue");
    });

    await test.step("理由をつけて却下する", async () => {
      await adminReject(admin, instanceId, reason);
      await expect(admin.locator(`#req-${instanceId}`)).toHaveCount(0);
      await admin.goto(`${ADMIN_URL}/instances/${instanceId}`);
      await expect(statusBadge(admin)).toHaveAttribute("data-status", "rejected");
      await expect(admin.locator(".events .event")).toHaveCount(2); // 申請と却下
      await expect(admin.locator(".quote-body")).toHaveText(reason);
      await shoot(admin, "admin-instance-rejected");
    });
  } finally {
    await adminCtx.close();
  }

  await test.step("利用者側に理由が出て、却下のメールが届く", async () => {
    await page.goto(`${USER_URL}/instances/${instanceId}`);
    await expect(statusBadge(page)).toHaveAttribute("data-status", "rejected");
    await expect(page.locator(".quote-body")).toHaveText(reason);
    await shoot(page, "user-rejected");
    const mail = await waitForMail(user.email, "request_rejected", { contains: reason });
    expect(mail.text).toContain(netboxId);
  });

  await test.step("取り下げると一覧から消え、ID がまた使える", async () => {
    await confirmDelete(page, netboxId);
    await expect(page).toHaveURL(`${USER_URL}/instances`);
    await expectFlash(page, "withdrawn");
    await expect(page.locator(`a.irow[href="/instances/${instanceId}"]`)).toHaveCount(0);
    expect((await page.goto(`${USER_URL}/instances/${instanceId}`))?.status()).toBe(404);
    await checkNetboxId(page, netboxId, "available");
  });
});

// 流れ B：申請 → 承認 → 構築 → 稼働 → NetBox にログイン → プラグインの変更 → 削除
// provisioner が動いていないときは skip する（E2E_PROVISIONER=1 で強制的に流せる）。
import { get as httpGet } from "node:http";
import { get as httpsGet } from "node:https";
import type { APIRequestContext, Page, Request, Response } from "@playwright/test";
import { test, expect, provisionerAvailable } from "../helpers/fixtures";
import { adminLogin, login, signupVerified } from "../helpers/auth";
import { USER_URL, newNetboxId, tenantURL } from "../helpers/env";
import { credentialsIn, waitForMail } from "../helpers/mailpit";
import { adminApprove, confirmDelete, csrfOf, expectFlash, pluginKeys, statusBadge } from "../helpers/portal";
import { shoot } from "../helpers/shots";

const MIN = 60_000;

test.skip(!provisionerAvailable(), "provisioner が動いていないため skip（E2E_PROVISIONER=1 で強制）");

// 詳細画面を読み直しながら、状態が want になるまで待つ。
async function waitStatus(page: Page, id: string, want: string, timeout: number) {
  await expect
    .poll(
      async () => {
        // 処理中の画面は自分でも読み直すので、遷移がぶつかったら次の回でやり直す。
        let s: string | null;
        try {
          const res = await page.goto(`${USER_URL}/instances/${id}`);
          if (res?.status() === 404) return "deleted";
          s = await statusBadge(page).getAttribute("data-status", { timeout: 5_000 });
        } catch (e) {
          if (/interrupted by another navigation|Execution context was destroyed|Timeout/.test(String(e))) return "retry";
          throw e;
        }
        if (s === "failed") throw new Error(`構築・変更に失敗しました（${id}）`);
        return s;
      },
      { timeout, intervals: [5_000, 10_000] },
    )
    .toBe(want);
}

// 毎回新しい接続（keep-alive なし）で GET し、状態コードを返す。返らなければ timeout で失敗にする。
function getStatus(url: string, timeout: number): Promise<number | string> {
  return new Promise((resolve) => {
    const get = url.startsWith("https:") ? httpsGet : httpGet;
    const req = get(url, { agent: false, timeout }, (res) => {
      res.resume();
      res.on("end", () => resolve(res.statusCode ?? 0));
    });
    req.on("timeout", () => req.destroy(new Error(`timeout after ${timeout}ms`)));
    req.on("error", (e) => resolve(String(e)));
  });
}

// NetBox に入っているプラグインのモジュール名（/api/status/ の plugins のキー）。
async function netboxPlugins(req: APIRequestContext, base: string): Promise<string[]> {
  const r = await req.get(`${base}/api/status/`, { headers: { Accept: "application/json" } });
  expect(r.status()).toBe(200);
  const body = (await r.json()) as { plugins?: Record<string, string> };
  return Object.keys(body.plugins ?? {});
}

test("流れ B：構築して NetBox にログインし、プラグインを変えて削除する", async ({ page, browser, track }) => {
  test.setTimeout(45 * MIN);
  const user = await signupVerified(page, "flowb");
  await login(page, user);
  const keys = await pluginKeys(page);
  expect(keys.length).toBeGreaterThanOrEqual(2);
  const [first, second] = keys;
  const netboxId = newNetboxId("fb");
  const base = tenantURL(netboxId);

  await page.locator("#netbox_id").fill(netboxId);
  await page.locator(`input[name="plugins"][value="${first}"]`).check();
  await page.locator('form[action="/instances/new"] button[type="submit"]').click();
  await expect(page).toHaveURL(/\/instances\/[0-9A-Z]{26}$/);
  const id = page.url().split("/").pop()!;
  track(id, netboxId);

  await test.step("管理者が承認すると構築中の表示になる", async () => {
    const ctx = await browser.newContext();
    try {
      const admin = await ctx.newPage();
      await adminLogin(admin);
      await adminApprove(admin, id);
    } finally {
      await ctx.close();
    }
    await page.goto(`${USER_URL}/instances/${id}`);
    await expect(statusBadge(page)).toHaveAttribute("data-status", /^(approved|provisioning)$/);
    await expect(page.locator("body")).toHaveAttribute("data-poll-url", `/instances/${id}/status`);
    await shoot(page, "user-provisioning");
  });

  await test.step("稼働中になる（最長 15 分）", async () => {
    await waitStatus(page, id, "running", 15 * MIN);
    await expect(page.locator(`a.live-url[href^="${base}"]`)).toBeVisible();
    await shoot(page, "user-running");
  });

  await test.step("有効期限が出て、構築の直後は延長できない（偽造した POST も断られる）", async () => {
    await page.goto(`${USER_URL}/instances/${id}`);
    const expiry = page.getByTestId("expiry");
    await expect(expiry).toBeVisible();
    await expect(page.getByTestId("expiry-date")).toHaveText(/^\d{4}年\d{1,2}月\d{1,2}日$/);
    await expect(page.getByTestId("extend")).toBeDisabled();
    const csrf = await csrfOf(page);
    const r = await page.request.post(`${USER_URL}/instances/${id}/extend`, { form: { csrf }, maxRedirects: 0 });
    expect(r.status()).toBe(303);
    await page.goto(`${USER_URL}/instances/${id}`);
    await expectFlash(page, "extend_not_available");
    await expect(page.getByTestId("extend")).toBeDisabled();
  });

  // 有効期限は構築の完了から 60 日。延長は期限の 10 日前から（延長そのものは tenant の結合試験で確かめる）。
  // 要素：<time data-testid="expires-at" datetime="RFC 3339">、延長は form[action="/instances/{id}/extend"] のボタン。
  await test.step("有効期限が出て、期限の 10 日前までは延長ボタンが押せない", async () => {
    await page.goto(`${USER_URL}/instances/${id}`);
    const expires = page.getByTestId("expires-at");
    if ((await expires.count()) === 0 && process.env.E2E_REQUIRE_EXPIRY === "0") {
      // 有効期限を表示しない古い portal に対して流すときだけ E2E_REQUIRE_EXPIRY=0 で飛ばす
      test.info().annotations.push({ type: "skipped-step", description: "portal が有効期限をまだ表示しない" });
      return;
    }
    await expect(expires).toBeVisible();
    const at = Date.parse((await expires.getAttribute("datetime")) ?? "");
    const days = (at - Date.now()) / 86_400_000;
    expect(days).toBeGreaterThan(59);
    expect(days).toBeLessThanOrEqual(60);
    await expect(page.locator(`form[action="/instances/${id}/extend"] button[type="submit"]`)).toBeDisabled();
  });

  const nb = await browser.newContext();
  try {
    const np = await nb.newPage();

    await test.step("公開 URL が NetBox のログイン画面を返し、静的ファイルも全部返る", async () => {
      // 静的ファイルが 1 つでも返らないと networkidle にならず、ここで時間切れになる
      const statics: string[] = [];
      const bad: string[] = [];
      const onResponse = (r: Response) => {
        if (!r.url().startsWith(`${base}/static/`)) return;
        statics.push(r.url());
        if (r.status() >= 400) bad.push(`${r.status()} ${r.url()}`);
      };
      const onFailed = (r: Request) => bad.push(`${r.failure()?.errorText} ${r.url()}`);
      np.on("response", onResponse);
      np.on("requestfailed", onFailed);
      const res = await np.goto(`${base}/login/`, { waitUntil: "networkidle", timeout: 30_000 });
      np.off("response", onResponse);
      np.off("requestfailed", onFailed);
      expect(res?.status()).toBe(200);
      expect(bad).toEqual([]);
      expect(statics.length).toBeGreaterThan(0);
      await expect(np.locator('input[name="username"]')).toBeVisible();
      await expect(np.locator('input[name="password"]')).toBeVisible();
      // Traefik（tenant-headers）が granian の Server ヘッダーを消す
      expect(res?.headers()["server"]).toBeUndefined();
      // 開発（http）では NetBox の Cookie に Secure を付けない（付けるとログインできない）
      const cookies = await nb.cookies(base);
      expect(cookies.find((c) => c.name === "csrftoken")?.secure).toBe(false);
    });

    await test.step("ログイン画面に 8 本同時に要求を送っても、全部 200 が返る", async () => {
      // ブラウザーが開いた接続は開いたまま。Granian の backpressure が小さいと、Traefik が開いたままに
      // する上流への接続で上限が埋まり、新しい接続が受け付けられなくなる（docs/design.md 6 章）
      const started = Date.now();
      const codes = await Promise.all(Array.from({ length: 8 }, () => getStatus(`${base}/login/`, 10_000)));
      expect(codes).toEqual(Array(8).fill(200));
      expect(Date.now() - started).toBeLessThan(10_000);
    });

    await test.step("instance_ready のメールの初期パスワードで NetBox にログインできる", async () => {
      const mail = await waitForMail(user.email, "instance_ready", { contains: netboxId, timeout: 2 * MIN });
      const cred = credentialsIn(mail.text, base);
      expect(cred.username).toBe("admin");
      await np.locator('input[name="username"]').fill(cred.username);
      await np.locator('input[name="password"]').fill(cred.password);
      await np.locator('form button[type="submit"]').first().click();
      await np.waitForLoadState("domcontentloaded");
      await expect(np).not.toHaveURL(/\/login\//);
      expect(await netboxPlugins(np.request, base)).toContain(first);
    });

    await test.step("プラグインを変えると、反映後の NetBox に出る", async () => {
      await page.goto(`${USER_URL}/instances/${id}`);
      await page.locator(`input[name="plugins"][value="${first}"]`).uncheck();
      await page.locator(`input[name="plugins"][value="${second}"]`).check();
      await page.locator(`form[action="/instances/${id}/plugins"] button[type="submit"]`).click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, "plugins_updated");
      await expect(statusBadge(page)).toHaveAttribute("data-status", "updating");
      await shoot(page, "user-updating");
      await waitStatus(page, id, "running", 15 * MIN);
      await expect
        .poll(async () => (await netboxPlugins(np.request, base)).sort().join(","), { timeout: 3 * MIN, intervals: [5_000] })
        .toBe(second);
    });
  } finally {
    await nb.close();
  }

  await test.step("削除すると URL が 404 になり、削除のメールが届く", async () => {
    await page.goto(`${USER_URL}/instances/${id}`);
    await confirmDelete(page, netboxId);
    await expectFlash(page, "deleting");
    await waitStatus(page, id, "deleted", 10 * MIN);
    await expect
      .poll(async () => (await page.request.get(`${base}/`, { maxRedirects: 0 })).status(), { timeout: 2 * MIN })
      .toBe(404);
    await waitForMail(user.email, "instance_deleted", { contains: netboxId, timeout: 2 * MIN });
  });
});

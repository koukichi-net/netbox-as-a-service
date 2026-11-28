import { test as base, expect, type Browser } from "@playwright/test";
import { execFileSync } from "node:child_process";
import { ADMIN_URL } from "./env";
import { adminLogin } from "./auth";

type Tracked = { id: string; netboxId: string };

// 作ったインスタンスを試験の終わりに管理者として片付ける（利用者が無効になっていても消せるように）。
async function cleanupInstances(browser: Browser, items: Tracked[]) {
  if (items.length === 0) return;
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  try {
    await adminLogin(page);
    for (const it of items) {
      const res = await page.goto(`${ADMIN_URL}/instances/${it.id}`);
      if (!res || res.status() !== 200) continue;
      if ((await page.locator("#confirm").count()) === 0) continue; // 削除済み・処理中
      await page.locator("#confirm").fill(it.netboxId);
      await page.locator("[data-confirm-button]").click();
      await page.waitForLoadState("domcontentloaded");
    }
  } finally {
    await ctx.close();
  }
}

export const test = base.extend<{ track: (id: string, netboxId: string) => void }>({
  track: async ({ browser }, use) => {
    const items: Tracked[] = [];
    await use((id, netboxId) => items.push({ id, netboxId }));
    await cleanupInstances(browser, items);
  },
});

export { expect };

// provisioner が動いているか。E2E_PROVISIONER=1/0 で強制できる。
export function provisionerAvailable(): boolean {
  if (process.env.E2E_PROVISIONER === "1") return true;
  if (process.env.E2E_PROVISIONER === "0") return false;
  try {
    const out = execFileSync(
      "docker",
      ["ps", "-q", "--filter", `label=com.docker.compose.project=${process.env.E2E_COMPOSE_PROJECT ?? "naas-dev"}`, "--filter", "label=com.docker.compose.service=provisioner", "--filter", "status=running"],
      { encoding: "utf8", env: { ...process.env, PATH: `${process.env.PATH}:/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin` } },
    );
    return out.trim() !== "";
  } catch {
    return false;
  }
}

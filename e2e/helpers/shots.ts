import type { Page } from "@playwright/test";
import { join } from "node:path";

const dir = join(__dirname, "..", "screenshots");

// 主要な画面を PC 幅（1440）とスマートフォン幅（390）で撮る。撮ったあとは元の幅に戻す。
export async function shoot(page: Page, name: string) {
  const orig = page.viewportSize() ?? { width: 1440, height: 900 };
  for (const [key, size] of [["pc", { width: 1440, height: 900 }], ["sp", { width: 390, height: 844 }]] as const) {
    await page.setViewportSize(size);
    await page.evaluate(() => document.fonts.ready);
    await page.screenshot({ path: join(dir, `${name}--${key}.png`), fullPage: true, animations: "disabled" });
  }
  await page.setViewportSize(orig);
}

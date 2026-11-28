// 試験と撮影をまとめて行う。
//   node run.mjs test           パスキーのブラウザー試験
//   node run.mjs shoot [名前]   全画面の撮影（名前を含む画面だけにも絞れる）
//   node run.mjs all            両方
// 環境は毎回作り直し、終わったら片付ける（--keep で残す）。
import { chromium } from "playwright";
import { start, stop, authLogs } from "./lib/env.mjs";
import { runPasskeyTests } from "./passkey.mjs";
import { shoot } from "./shoot.mjs";

const mode = process.argv[2] || "all";
const filter = process.argv[3] && !process.argv[3].startsWith("--") ? process.argv[3] : "";
const keep = process.argv.includes("--keep");
const noBuild = process.argv.includes("--no-build");

let code = 0;
let browser;
try {
  await start({ build: !noBuild });
  browser = await chromium.launch();
  if (mode === "test" || mode === "all") await runPasskeyTests(browser);
  if (mode === "shoot" || mode === "all") await shoot(browser, filter);
} catch (err) {
  code = 1;
  console.error(err);
  console.error("---- auth のログ（末尾） ----");
  console.error(authLogs().split("\n").slice(-40).join("\n"));
} finally {
  if (browser) await browser.close();
  if (!keep) stop();
}
process.exit(code);

// portal の全画面を撮影する。
// devmock（偽の上流と偽の OIDC）と 2 つのポータルを組んで起動し、PC 幅とスマートフォン幅、ライトとダークで撮る。
//   node shoot.mjs            すべて撮る
//   node shoot.mjs user-home  名前に含む画面だけ撮る
import { chromium } from "playwright";
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const root = join(here, "..");
const outDir = join(here, "screenshots");
const filter = process.argv[2] || "";

const MOCK = "127.0.0.1:18510";
const USER = "http://127.0.0.1:18501";
const ADMIN = "http://127.0.0.1:18502";

const viewports = [
  { key: "pc", width: 1440, height: 900, scale: 1 },
  { key: "sp", width: 390, height: 844, scale: 2 },
];
const schemes = ["light", "dark"];

const I = {
  running: "01JINST00000000000LABTOKYO", kobe: "01JINST000000000000LABKOBE", nara: "01JINST000000000000LABNARA",
  sendai: "01JINST00000000000LABSENDA", expired: "01JINST00000000000EXPIREDX", osaka: "01JINST000000000000DCOSAKA",
  branch: "01JINST0000000000BRANCH01A", kyoto: "01JINST000000000000LABKYOT", tmplab: "01JINST0000000000000TMPLAB",
  pending: "01JINST000000000000HOMENET", corenw: "01JINST00000000000COREWNET", failed: "01JINST00000000000EDGELABX",
  rejected: "01JINST000000000000SCRATCH", oldlab: "01JINST0000000000000OLDLAB", others: "01JINST0000000000000NOCHQX",
  campus: "01JINST000000000CAMPUSNETX", fukuoka: "01JINST00000000000LABFUKUO",
};

const SATO = "01JUSER0000000000000000SATO";
const ADMIN_SUB = "01JUSER00000000000000ADMIN1";

const fake = (path) => fetch(`http://${MOCK}${path}`, { method: "POST" });

// 撮る画面。as は anon / user / admin / sato-admin（管理者の権限のない人が管理者ポータルに入ろうとする）。
// act は撮る前の操作、reset は撮ったあとに見本のデータへ戻すかどうか。
const screens = [
  { name: "user-home", base: USER, path: "/", as: "anon" },
  { name: "user-home-in", base: USER, path: "/", as: "user" },
  { name: "user-login-retry", base: USER, path: "/auth/callback?state=expired&code=x", as: "anon" },
  { name: "user-404", base: USER, path: "/nope", as: "anon" },

  { name: "user-instances", base: USER, path: "/instances", as: "user" },
  { name: "user-new", base: USER, path: "/instances/new", as: "user" },
  { name: "user-new-available", base: USER, path: "/instances/new", as: "user", act: async (p) => {
      await p.click("#netbox_id"); await p.keyboard.type("lab-osaka");
      await p.locator('#netbox_id-check[data-state="available"]').waitFor();
      await p.check('input[value="netbox_topology_views"]');
    } },
  { name: "user-new-error", base: USER, path: "/instances/new", as: "user", act: async (p) => {
      await p.fill("#netbox_id", "admin"); await submit(p);
    } },
  { name: "user-new-check-expired", base: USER, path: "/instances/new", as: "user", act: async (p) => {
      // auth でログアウトしたあとの空き確認（401）。portal は userinfo を 30 秒覚えるので、応答を差し替えて作る
      await p.route("**/api/netbox-ids/**", (r) => r.fulfill({ status: 401, contentType: "application/json",
        body: '{"error":{"code":"unauthenticated","message":"ログインしてください"}}' }));
      await p.click("#netbox_id"); await p.keyboard.type("lab-osaka");
      await p.locator('#netbox_id-check[data-state="unauthenticated"]').waitFor();
    } },
  { name: "user-new-check-failed", base: USER, path: "/instances/new", as: "user", act: async (p) => {
      // 空き確認が通信の失敗（5xx）に当たったとき
      await p.route("**/api/netbox-ids/**", (r) => r.fulfill({ status: 502, contentType: "application/json",
        body: '{"error":{"code":"unavailable"}}' }));
      await p.click("#netbox_id"); await p.keyboard.type("lab-osaka");
      await p.locator('#netbox_id-check[data-state="error"]').waitFor();
    } },
  { name: "user-new-restored", base: USER, path: "/instances/new", as: "user", act: async (p) => {
      // 入力したあと auth でログアウトした状態にして送ると、ログインし直したあとの申請画面に入力とお知らせが戻る
      // （偽の auth はログイン済みなので、ログインの画面を出さずに戻ってくる）
      await p.fill("#netbox_id", "lab-osaka");
      await p.check('input[value="netbox_topology_views"]');
      await p.fill("#note", "研究室の検証環境として使います。");
      await fake(`/_fake/revoke?sub=${SATO}`);
      await submit(p);
      await p.locator('[data-flash="session_expired_draft"]').waitFor();
      await p.locator('#netbox_id-check[data-state="available"]').waitFor();
    } },
  { name: "user-running", base: USER, path: `/instances/${I.running}`, as: "user" },
  { name: "user-running-delete", base: USER, path: `/instances/${I.running}`, as: "user", act: async (p) => {
      await p.fill("#confirm", "lab-tokyo"); await p.locator("#confirm").blur();
    }, focus: "#confirm" },
  { name: "user-expiry-warn", base: USER, path: `/instances/${I.kobe}`, as: "user" },
  { name: "user-expiry-bad", base: USER, path: `/instances/${I.nara}`, as: "user" },
  { name: "user-extended", base: USER, path: `/instances/${I.kobe}`, as: "user", reset: true, act: async (p) => {
      await submitForm(p, `form[action="/instances/${I.kobe}/extend"]`);
    } },
  { name: "user-extend-refused", base: USER, path: `/instances/${I.running}`, as: "user", act: async (p) => {
      // 押せないボタンの代わりに、偽造した POST を送る
      await p.evaluate(() => { const b = document.querySelector('[data-testid="extend"]'); b.disabled = false; });
      await submitForm(p, `form[action="/instances/${I.running}/extend"]`);
    } },
  { name: "user-rolled-back", base: USER, path: `/instances/${I.sendai}`, as: "user" },
  { name: "user-expired", base: USER, path: `/instances/${I.expired}`, as: "user" },
  { name: "user-provisioning", base: USER, path: `/instances/${I.osaka}`, as: "user" },
  { name: "user-queued-build", base: USER, path: `/instances/${I.branch}`, as: "user" },
  { name: "user-queued-update", base: USER, path: `/instances/${I.kyoto}`, as: "user" },
  { name: "user-queued-delete", base: USER, path: `/instances/${I.tmplab}`, as: "user" },
  { name: "user-pending", base: USER, path: `/instances/${I.pending}`, as: "user" },
  { name: "user-updating", base: USER, path: `/instances/${I.corenw}`, as: "user" },
  { name: "user-failed", base: USER, path: `/instances/${I.failed}`, as: "user" },
  { name: "user-failed-reconfigure", base: USER, path: `/instances/${I.fukuoka}`, as: "user" },
  { name: "user-plugins-error", base: USER, path: `/instances/${I.running}`, as: "user", act: async (p) => {
      // 一覧にないキーを足して送ると、項目のそばにエラーが出て、選んだ内容が残る
      await p.check('input[value="netbox_floorplan"]');
      await p.evaluate(() => {
        const f = document.querySelector('form[action$="/plugins"]');
        const i = document.createElement("input"); i.type = "hidden"; i.name = "plugins"; i.value = "netbox_unknown"; f.appendChild(i);
      });
      await submitForm(p, `form[action="/instances/${I.running}/plugins"]`);
    } },
  { name: "user-rejected", base: USER, path: `/instances/${I.rejected}`, as: "user" },
  { name: "user-deleting", base: USER, path: `/instances/${I.oldlab}`, as: "user" },
  { name: "user-other-404", base: USER, path: `/instances/${I.others}`, as: "user" },
  { name: "user-logout", base: USER, path: "/logout", as: "user" },

  { name: "admin-no-group", base: ADMIN, path: "/", as: "sato-admin" },
  { name: "admin-queue", base: ADMIN, path: "/", as: "admin" },
  { name: "admin-queue-reject", base: ADMIN, path: "/", as: "admin", act: async (p) => {
      await p.locator(".reject summary").first().click();
      await p.locator(".reject textarea").first().fill("用途を確かめたいため、いったん却下します。");
    } },
  { name: "admin-queue-full", base: ADMIN, path: "/", as: "admin", before: () => fake("/_fake/max_total?n=12"), after: () => fake("/_fake/max_total?n=30"),
    act: async (p) => {
      await submitForm(p, `#req-${I.campus} form[action="/instances/${I.campus}/approve"]`);
    } },
  { name: "admin-session-expired", base: ADMIN, path: "/", as: "admin", act: async (p) => {
      // ログインが切れた状態で承認すると、操作せずに、ログインし直したあとの承認待ちの画面でお知らせを出す
      await fake(`/_fake/revoke?sub=${ADMIN_SUB}`);
      await submitForm(p, `#req-${I.campus} form[action="/instances/${I.campus}/approve"]`);
      await p.locator('[data-flash="session_expired"]').waitFor();
    } },
  { name: "admin-instances", base: ADMIN, path: "/instances", as: "admin" },
  { name: "admin-instances-failed", base: ADMIN, path: "/instances?status=failed", as: "admin" },
  { name: "admin-failed", base: ADMIN, path: `/instances/${I.failed}`, as: "admin" },
  { name: "admin-failed-reconfigure", base: ADMIN, path: `/instances/${I.fukuoka}`, as: "admin" },
  { name: "admin-pending", base: ADMIN, path: `/instances/${I.campus}`, as: "admin" },
  { name: "admin-running", base: ADMIN, path: `/instances/${I.running}`, as: "admin" },
  { name: "admin-rolled-back", base: ADMIN, path: `/instances/${I.sendai}`, as: "admin" },
  { name: "admin-expired", base: ADMIN, path: `/instances/${I.expired}`, as: "admin" },
  { name: "admin-expiry-bad", base: ADMIN, path: `/instances/${I.nara}`, as: "admin" },
  { name: "admin-queued", base: ADMIN, path: `/instances/${I.branch}`, as: "admin" },
  { name: "admin-provisioning", base: ADMIN, path: `/instances/${I.osaka}`, as: "admin" },
  { name: "admin-logout", base: ADMIN, path: "/logout", as: "admin" },
  { name: "admin-users", base: ADMIN, path: "/users", as: "admin" },
  { name: "admin-users-granted", base: ADMIN, path: "/users", as: "admin", reset: true, act: async (p) => {
      await submitForm(p, '[data-email="yamamoto@lab.example.com"] form[action$="/admin"]');
    } },
  { name: "admin-users-last", base: ADMIN, path: "/users?group=naas-admin", as: "admin", reset: true,
    act: async (p) => {
      // もう 1 人の管理者を無効にすると、自分が最後の管理者になる
      await submitForm(p, '[data-email="ops@naas.example"] form[action$="/disabled"]');
    } },
  { name: "admin-plugins", base: ADMIN, path: "/plugins", as: "admin" },
  { name: "admin-mail", base: ADMIN, path: "/mail", as: "admin" },
  { name: "admin-404", base: ADMIN, path: "/nope", as: "admin" },
];

async function submit(p) {
  await Promise.all([p.waitForNavigation(), p.locator('main form button[type="submit"]').last().click()]);
  await p.waitForLoadState("load");
}

async function submitForm(p, sel) {
  await Promise.all([p.waitForNavigation(), p.locator(`${sel} button[type="submit"]`).click()]);
  await p.waitForLoadState("load");
}

function build(dir) {
  for (const [out, pkg] of [["devmock", "./devmock"], ["user-portal", "./cmd/user-portal"], ["admin-portal", "./cmd/admin-portal"]]) {
    execFileSync("go", ["build", "-o", join(dir, out), pkg], { cwd: root, stdio: "inherit" });
  }
}

async function waitHealthy(url) {
  for (let i = 0; i < 100; i++) {
    try {
      const r = await fetch(url + "/healthz");
      if (r.ok) return;
    } catch {}
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error("起動しませんでした: " + url);
}

// 偽の auth の画面で利用者を選んでログインする。
async function login(ctx, base, email) {
  const p = await ctx.newPage();
  await p.goto(base + "/login");
  await Promise.all([p.waitForNavigation(), p.click(`button[data-email="${email}"]`)]);
  if (!p.url().startsWith(base)) throw new Error(`ログインできませんでした: ${email} → ${p.url()}`);
  await p.close();
}

async function main() {
  const bin = mkdtempSync(join(tmpdir(), "naas-portal-shoot-"));
  const procs = [];
  const stopAll = () => { for (const pr of procs) pr.kill("SIGTERM"); };
  process.on("SIGINT", () => { stopAll(); process.exit(130); });
  try {
    build(bin);
    // 開発用のダミー値（Makefile の DEV_* と同じ）
    const common = {
      ...process.env, TENANT_URL: `http://${MOCK}`, OIDC_ISSUER: `http://${MOCK}`,
      SESSION_KEY: "dev-session-key-not-for-production-0123456789", BASE_DOMAIN: "naas.iikanzi.com", COOKIE_SECURE: "false",
      SUPPORT_EMAIL: "naas-admin@iikanzi.com",
    };
    const userEnv = { ...common, LISTEN_ADDR: "127.0.0.1:18501", PUBLIC_URL: USER, TENANT_API_TOKEN: "dev-tenant-user",
      OIDC_CLIENT_ID: "naas-user-portal", OIDC_CLIENT_SECRET: "dev-user-portal-secret" };
    const adminEnv = { ...common, LISTEN_ADDR: "127.0.0.1:18502", PUBLIC_URL: ADMIN, TENANT_API_TOKEN: "dev-tenant-admin",
      OIDC_CLIENT_ID: "naas-admin-portal", OIDC_CLIENT_SECRET: "dev-admin-portal-secret",
      AUTH_ADMIN_URL: `http://${MOCK}`, AUTH_ADMIN_TOKEN: "dev-auth-admin", NOTIFIER_URL: `http://${MOCK}`, NOTIFIER_API_TOKEN: "dev-notifier" };
    const quiet = { stdio: ["ignore", "ignore", "inherit"] };
    procs.push(spawn(join(bin, "devmock"), ["-addr", MOCK, "-advance", "0", "-max-total", "30", "-user-portal", USER, "-admin-portal", ADMIN], quiet));
    procs.push(spawn(join(bin, "user-portal"), [], { ...quiet, env: userEnv }));
    procs.push(spawn(join(bin, "admin-portal"), [], { ...quiet, env: adminEnv }));
    await Promise.all([waitHealthy("http://" + MOCK), waitHealthy(USER), waitHealthy(ADMIN)]);

    if (!filter) rmSync(outDir, { recursive: true, force: true }); // 無くなった画面の古い撮影を残さない
    mkdirSync(outDir, { recursive: true });
    const browser = await chromium.launch();
    const consoleErrors = [];
    let count = 0;
    for (const vp of viewports) {
      for (const scheme of schemes) {
        const mk = async () => browser.newContext({
          viewport: { width: vp.width, height: vp.height }, deviceScaleFactor: vp.scale,
          colorScheme: scheme, locale: "ja-JP", timezoneId: "Asia/Tokyo", reducedMotion: "reduce",
        });
        const ctxs = { anon: await mk(), user: await mk(), admin: await mk(), "sato-admin": await mk() };
        await login(ctxs.user, USER, "sato@example.net");
        await login(ctxs.admin, ADMIN, "admin@naas.example");
        for (const s of screens) {
          if (filter && !s.name.includes(filter)) continue;
          if (s.before) await s.before();
          const page = await ctxs[s.as].newPage();
          page.on("console", (m) => { if (m.type() === "error" && !m.text().startsWith("Failed to load resource")) consoleErrors.push(`${s.name}: ${m.text()}`); });
          page.on("pageerror", (e) => consoleErrors.push(`${s.name}: ${e.message}`));
          if (s.as === "sato-admin") {
            // 管理者の権限のない人：偽の auth の required_group を外し、portal 側の確認で止まる画面（403 の案内）を撮る
            await fake("/_fake/client_group?id=naas-admin-portal&group=");
            await page.goto(s.base + "/login");
            const pick = page.locator('button[data-email="sato@example.net"]');
            if (await pick.count()) await Promise.all([page.waitForNavigation(), pick.click()]);
            await fake("/_fake/client_group?id=naas-admin-portal&group=naas-admin");
          } else {
            await page.goto(s.base + s.path);
          }
          try {
            if (s.act) await s.act(page);
          } catch (e) {
            console.error(`${s.name} (${vp.key}-${scheme}): ${page.url()}\n` + (await page.locator("main").innerText().catch(() => "")).slice(0, 400));
            throw e;
          }
          if (s.focus) await page.focus(s.focus);
          await page.evaluate(() => document.fonts.ready);
          const file = join(outDir, `${s.name}--${vp.key}-${scheme}.png`);
          await page.screenshot({ path: file, fullPage: true });
          await page.close();
          if (s.after) await s.after();
          if (s.reset) await fake("/_fake/reset");
          count++;
        }
        for (const c of Object.values(ctxs)) await c.close();
      }
    }
    await browser.close();
    console.log(`撮影: ${count} 枚 → ${outDir}`);
    if (consoleErrors.length) {
      console.log("ブラウザのエラー:");
      for (const e of consoleErrors) console.log("  " + e);
      process.exitCode = 1;
    }
  } finally {
    stopAll();
    rmSync(bin, { recursive: true, force: true });
  }
}

main().catch((e) => { console.error(e); process.exit(1); });

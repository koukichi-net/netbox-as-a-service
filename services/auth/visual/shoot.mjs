// 全画面を PC 幅（1440）とスマートフォン幅（390）、ライトとダークで撮影する。
import { mkdirSync } from "node:fs";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { PUBLIC, PASSWORD, CLIENTS, waitMail, authorizeURL, sql, findUser } from "./lib/env.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const outDir = join(here, "screenshots");

const viewports = [
  { key: "pc", width: 1440, height: 900, scale: 1 },
  { key: "sp", width: 390, height: 844, scale: 2 },
];
const schemes = ["light", "dark"];

let seq = 0;
const uniq = (prefix) => `${prefix}+${Date.now().toString(36)}${(seq++).toString(36)}@example.net`;

async function submit(p, sel = 'main button[type="submit"]') {
  await Promise.all([p.waitForLoadState("load"), p.locator(sel).first().click()]);
  await p.waitForLoadState("networkidle");
}

async function signupAndVerify(p, email, name) {
  await p.goto(`${PUBLIC}/signup`);
  await p.fill("#display_name", name);
  await p.fill("#email", email);
  await p.fill("#password", PASSWORD);
  await submit(p);
  const m = await waitMail(email, "verify_email");
  return m.data.verify_url;
}

async function addAuthenticator(cdp) {
  const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: { protocol: "ctap2", ctap2Version: "ctap2_1", transport: "internal", hasResidentKey: true,
      hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true },
  });
  return authenticatorId;
}

// 撮影用の利用者を用意し、ログイン済みの状態（Cookie）を返す。
async function prepare(browser) {
  const SATO = "sato@example.net";
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  const cdp = await ctx.newCDPSession(p);
  await cdp.send("WebAuthn.enable", { enableUI: false });
  await p.goto(await signupAndVerify(p, SATO, "佐藤 健"));
  await p.goto(`${PUBLIC}/login`);
  await p.fill("#email", SATO);
  await p.fill("#password", PASSWORD);
  await submit(p, "form[data-login-form] button[type=submit]");
  // パスキーを 2 つ登録し、1 つは名前を変えて一度使う
  let a = await addAuthenticator(cdp);
  await p.goto(`${PUBLIC}/account`);
  await p.click("[data-passkey-register]");
  await p.locator('[data-flash="passkey_added"]').waitFor();
  await cdp.send("WebAuthn.removeVirtualAuthenticator", { authenticatorId: a });
  a = await addAuthenticator(cdp);
  await p.click("[data-passkey-register]");
  await p.locator("[data-passkey-id]").nth(1).waitFor();
  await p.waitForLoadState("networkidle");
  const first = p.locator("[data-passkey-id]").first();
  await first.locator('summary:has-text("名前を変更")').click();
  await first.locator('input[name="name"]').fill("仕事の MacBook");
  await first.locator('button:has-text("変更する")').click();
  await p.locator('[data-flash="passkey_renamed"]').waitFor();
  await p.goto(`${PUBLIC}/reauth?next=/account`);
  await p.click("[data-passkey-reauth]");
  await p.waitForURL(`${PUBLIC}/account`);
  const sato = await ctx.storageState();
  await ctx.close();

  const FRESH = "kobayashi@example.net";
  const c2 = await browser.newContext();
  const p2 = await c2.newPage();
  await p2.goto(await signupAndVerify(p2, FRESH, "小林 真"));
  await p2.goto(`${PUBLIC}/login`);
  await p2.fill("#email", FRESH);
  await p2.fill("#password", PASSWORD);
  await submit(p2, "form[data-login-form] button[type=submit]");
  const fresh = await c2.storageState();
  await c2.close();
  return { sato, fresh, SATO };
}

export async function shoot(browser, filter = "") {
  mkdirSync(outDir, { recursive: true });
  console.log("撮影の準備をしています…");
  const st = await prepare(browser);
  // 再設定のリンク（GET では消費しない）
  const rctx = await browser.newContext();
  const rp = await rctx.newPage();
  await rp.goto(`${PUBLIC}/forgot`);
  await rp.fill("#email", st.SATO);
  await submit(rp);
  const resetURL = (await waitMail(st.SATO, "password_reset")).data.reset_url;
  await rctx.close();

  // as: anon / sato / fresh。act は撮る前の操作。
  const screens = [
    { name: "login", path: "/login", as: "anon" },
    { name: "login-client", as: "anon", act: async (p) => { await p.goto(authorizeURL(CLIENTS.app).url); } },
    { name: "login-error", path: "/login", as: "anon", act: async (p) => {
        await p.fill("#email", "suzuki@example.net"); await p.fill("#password", "wrong-password-1"); await submit(p, "form[data-login-form] button[type=submit]");
      } },
    { name: "signup", path: "/signup", as: "anon" },
    // 登録済みのアドレスでも画面は「確認メールを送りました」と同じになるので、入力の誤りで撮る
    { name: "signup-error", path: "/signup", as: "anon", act: async (p) => {
        await p.fill("#display_name", "佐藤 健"); await p.fill("#email", "sato@example"); await p.fill("#password", "short"); await submit(p);
      } },
    { name: "signup-done", path: "/signup", as: "anon", act: async (p) => {
        await p.fill("#display_name", "山本 彩"); await p.fill("#email", uniq("yamamoto")); await p.fill("#password", PASSWORD); await submit(p);
      } },
    { name: "verify-done", as: "anon", act: async (p) => { await p.goto(await signupAndVerify(p, uniq("ito"), "伊藤 大輔")); } },
    { name: "verify-invalid", path: "/verify?token=expired", as: "anon" },
    { name: "resend", path: "/verify/resend", as: "anon" },
    { name: "forgot", path: "/forgot", as: "anon" },
    { name: "forgot-done", path: "/forgot", as: "anon", act: async (p) => { await p.fill("#email", "someone@example.net"); await submit(p); } },
    { name: "reset", as: "anon", act: async (p) => { await p.goto(resetURL); } },
    { name: "reset-error", as: "anon", act: async (p) => {
        await p.goto(resetURL); await p.fill("#password", "another-password-1"); await p.fill("#password_confirm", "different-password"); await submit(p);
      } },
    { name: "reset-done", as: "anon", act: async (p) => {
        const email = uniq("reset");
        await p.goto(await signupAndVerify(p, email, "中村 葵"));
        await p.goto(`${PUBLIC}/forgot`); await p.fill("#email", email); await submit(p);
        await p.goto((await waitMail(email, "password_reset")).data.reset_url);
        await p.fill("#password", "another-password-1"); await p.fill("#password_confirm", "another-password-1"); await submit(p);
      } },
    { name: "reset-invalid", path: "/reset?token=expired", as: "anon" },
    // 同じ宛先への再設定の依頼を続けると、宛先ごとの回数の上限（既定 10 分に 5 回）で 429 になる
    { name: "too-many-requests", path: "/forgot", as: "anon", act: async (p) => {
        for (let i = 0; i < 8; i++) {
          await p.goto(`${PUBLIC}/forgot`);
          await p.fill("#email", "busy@example.net");
          await submit(p);
          if (await p.locator('[data-code="too_many_requests"]').count()) return;
        }
        throw new Error("429 の画面になりません");
      } },
    { name: "account", path: "/account", as: "sato" },
    { name: "account-rename", path: "/account", as: "sato", act: async (p) => {
        await p.locator("[data-passkey-id]").first().locator('summary:has-text("名前を変更")').click();
      } },
    { name: "account-delete", path: "/account", as: "sato", act: async (p) => {
        await p.locator("[data-passkey-id]").nth(1).locator('summary:has-text("削除")').click();
      } },
    { name: "account-error", path: "/account", as: "sato", act: async (p) => {
        await p.fill("#new_password", "short"); await p.fill("#new_password_confirm", "short");
        await submit(p, "#password button[type=submit]");
      } },
    { name: "account-empty", path: "/account", as: "fresh" },
    { name: "forbidden", as: "sato", act: async (p) => { await p.goto(authorizeURL(CLIENTS.admin).url); } },
    { name: "logout", path: "/logout", as: "sato" },
    { name: "logged-out", path: "/logged-out", as: "anon" },
    { name: "error-404", path: "/nope", as: "anon" },
    { name: "error-client", as: "anon", act: async (p) => {
        await p.goto(`${PUBLIC}/authorize?client_id=unknown-app&redirect_uri=https%3A%2F%2Fapp.example.com%2Fcb&response_type=code&scope=openid`);
      } },
    { name: "error-expired", path: "/login?ar=01JEXP1REDAUTHREQUEST00000", as: "anon" },
    // 本人確認が古くなった状態（ここからあとは sato の確認時刻を 1 時間前にする）
    { name: "account-reauth", path: "/account", as: "sato", before: async () => {
        sql(`UPDATE auth_sessions s JOIN users u ON u.id = s.user_id SET s.verified_at = s.verified_at - INTERVAL 1 HOUR WHERE u.email = '${st.SATO}'`);
      } },
    { name: "reauth", path: "/reauth?next=%2Faccount%23passkeys", as: "sato" },
    { name: "reauth-error", path: "/reauth?next=%2Faccount", as: "fresh", act: async (p) => {
        await p.fill("#password", "wrong-password-1"); await submit(p, "form[action='/reauth'] button[type=submit]");
      } },
  ];

  let n = 0;
  for (const s of screens) {
    if (filter && !s.name.includes(filter)) continue;
    if (s.before) await s.before();
    for (const vp of viewports) {
      for (const scheme of schemes) {
        const ctx = await browser.newContext({
          viewport: { width: vp.width, height: vp.height }, deviceScaleFactor: vp.scale, colorScheme: scheme,
          storageState: s.as === "sato" ? st.sato : s.as === "fresh" ? st.fresh : undefined,
          isMobile: vp.key === "sp", hasTouch: vp.key === "sp", locale: "ja-JP",
        });
        const p = await ctx.newPage();
        // パスキーのボタンを出すため、撮影でも仮想認証器を付けておく（操作はしない）
        const cdp = await ctx.newCDPSession(p);
        await cdp.send("WebAuthn.enable", { enableUI: false });
        await addAuthenticator(cdp);
        if (s.path) await p.goto(PUBLIC + s.path, { waitUntil: "networkidle" });
        if (s.act) await s.act(p);
        await p.waitForLoadState("networkidle");
        await p.evaluate(() => document.fonts.ready);
        await p.mouse.move(0, 0);
        const file = join(outDir, `${s.name}--${vp.key}-${scheme}.png`);
        await p.screenshot({ path: file, fullPage: true });
        await ctx.close();
        n++;
      }
    }
    console.log(`  ${s.name}`);
  }
  console.log(`${n} 枚を ${outDir} に保存しました`);
}

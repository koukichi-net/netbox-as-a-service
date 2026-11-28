// portal と実物の auth（OIDC）・notifier・MySQL・Mailpit をつないで、ブラウザーで確かめる。
// tenant は fakeupstream（devmock）で代用する。環境は毎回作り直し、終わったら片付ける（--keep で残す）。
//   node integration.mjs [--keep] [--no-build]
// コンテナは compose プロジェクト naas-portal-test、ホストのポートは 18500〜18525 だけを使う。
import { chromium } from "playwright";
import { execFileSync } from "node:child_process";
import { mkdtempSync, writeFileSync, rmSync, chmodSync, mkdirSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { randomBytes } from "node:crypto";
import assert from "node:assert/strict";

const here = dirname(fileURLToPath(import.meta.url));
const keep = process.argv.includes("--keep");
const noBuild = process.argv.includes("--no-build");
const PROJECT = "naas-portal-test";

export const ID = "http://id.localhost:18500";
export const USER = "http://naas.localhost:18501";
export const ADMIN = "http://naas.localhost:18502";
const MAILPIT = "http://127.0.0.1:18525";
const ADMIN_EMAIL = "admin@naas.localhost";

const env = { ...process.env, PATH: `${process.env.PATH}:/Applications/Docker.app/Contents/Resources/bin` };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const rnd = (n = 24) => randomBytes(n).toString("base64url");

// ---- 秘密の値（試験のたびに乱数で作る） ----
function makeSecrets() {
  const dir = mkdtempSync(join(tmpdir(), "naas-portal-it-"));
  chmodSync(dir, 0o755);
  const s = {
    mysql_root_password: rnd(), internal_api_token: rnd(), auth_admin_token: rnd(), notifier_readonly_token: rnd(),
    oidc_user_portal_secret: rnd(36), oidc_admin_portal_secret: rnd(36), user_session_key: rnd(36), admin_session_key: rnd(36),
    bootstrap_admin_password: `it-${rnd(12)}`, auth_master_key: rnd(48),
  };
  s.dsn_auth = `root:${s.mysql_root_password}@tcp(mysql:3306)/naas_auth?parseTime=true`;
  s.dsn_notify = `root:${s.mysql_root_password}@tcp(mysql:3306)/naas_notify?parseTime=true`;
  for (const [k, v] of Object.entries(s)) writeFileSync(join(dir, k), v + "\n", { mode: 0o644 });
  writeFileSync(join(dir, "mysql-init.sql"),
    "CREATE DATABASE IF NOT EXISTS naas_auth CHARACTER SET utf8mb4;\nCREATE DATABASE IF NOT EXISTS naas_notify CHARACTER SET utf8mb4;\n", { mode: 0o644 });
  // auth の clients.yaml（compose・Traefik の担当に渡す形と同じ）
  writeFileSync(join(dir, "clients.yaml"), `clients:
  - id: naas-user-portal
    name: NetBox as a Service
    secret_file: /secrets/oidc_user_portal_secret
    redirect_uris: ["${USER}/auth/callback"]
    post_logout_redirect_uris: ["${USER}/"]
  - id: naas-admin-portal
    name: NaaS 管理
    secret_file: /secrets/oidc_admin_portal_secret
    redirect_uris: ["${ADMIN}/auth/callback"]
    post_logout_redirect_uris: ["${ADMIN}/login"]
    required_group: naas-admin
    access_token_ttl: 8h
`, { mode: 0o644 });
  return { dir, s };
}

function compose(secretsDir, ...args) {
  return execFileSync("docker", ["compose", "-p", PROJECT, "-f", join(here, "compose.integration.yaml"), ...args], {
    env: { ...env, SECRETS_DIR: secretsDir }, encoding: "utf8", stdio: ["ignore", "pipe", "inherit"],
  });
}

async function waitOK(url, label, service) {
  for (let i = 0; i < 180; i++) {
    if (service && i % 5 === 4) {
      const st = compose(secretsDir, "ps", "-a", "--format", "{{.State}}", service).trim();
      if (st === "exited") throw new Error(`${label} が終了しました`);
    }
    try {
      const r = await fetch(url, { redirect: "manual" });
      if (r.status < 500) return;
    } catch { /* まだ */ }
    await sleep(1000);
  }
  throw new Error(`${label} が起動しません（${url}）`);
}

// ---- Mailpit ----
async function waitMail(to, pathPart) {
  for (let i = 0; i < 60; i++) {
    const r = await fetch(`${MAILPIT}/api/v1/search?query=${encodeURIComponent(`to:"${to}"`)}&limit=20`);
    const list = await r.json();
    for (const m of list.messages ?? []) {
      const full = await (await fetch(`${MAILPIT}/api/v1/message/${m.ID}`)).json();
      const re = new RegExp(`https?://\\S*${pathPart.replace(/[?]/g, "\\?")}\\S*`);
      const hit = (full.Text || "").match(re);
      if (hit) return hit[0];
    }
    await sleep(1000);
  }
  throw new Error(`メールが届きません: ${pathPart} → ${to}`);
}

// ---- 画面の操作 ----
const results = [];
async function step(name, fn) {
  const t0 = Date.now();
  try {
    await fn();
    results.push({ name, ok: true });
    console.log(`  ok   ${name}（${Date.now() - t0}ms）`);
  } catch (err) {
    results.push({ name, ok: false });
    console.log(`  FAIL ${name}\n       ${err.stack || err}`);
    throw err;
  }
}

async function expect429(page) {
  if ((await page.locator("body").innerText()).includes("429")) throw new Error("auth が 429（回数の上限）を返しました");
}

async function signupVerified(page, email, password, name) {
  await page.goto(`${USER}/`);
  await Promise.all([page.waitForURL(`${ID}/signup`), page.click(`header a[href="${ID}/signup"]`)]);
  await page.fill("#display_name", name);
  await page.fill("#email", email);
  await page.fill("#password", password);
  await page.click('form[action="/signup"] button[type="submit"]');
  await page.getByText("確認メールを送りました").waitFor();
  const link = await waitMail(email, "/verify?token=");
  assert.ok(link.startsWith(`${ID}/verify?token=`), link);
  await page.goto(link);
  await page.getByText("メールアドレスを確認しました").waitFor();
}

// portal の /login から auth のログイン画面でパスワードを入れ、portal に戻る。
async function portalLogin(page, base, email, password, landing) {
  await page.goto(`${base}/login`);
  await page.waitForURL(`${ID}/login?**`);
  await expect429(page);
  await page.fill("#email", email);
  await page.fill("#password", password);
  await Promise.all([page.waitForURL(landing), page.click('form[data-login-form] button[type="submit"]')]);
}

// portal からログアウトする。portal は ID トークンを持たないので、auth の確認の画面を経て戻る。
async function portalLogout(page, landing) {
  await Promise.all([page.waitForURL(`${ID}/logout?**`), page.click('header form[action="/logout"] button')]);
  await page.getByText("ログアウトしますか").waitFor();
  await Promise.all([page.waitForURL(landing), page.click('form.actions[action="/logout"] button[type="submit"]')]);
}

async function addAuthenticator(cdp) {
  const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: { protocol: "ctap2", ctap2Version: "ctap2_1", transport: "internal", hasResidentKey: true,
      hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true },
  });
  return authenticatorId;
}

async function run(browser) {
  const user = { email: `it-${rnd(4).toLowerCase()}@example.com`, password: `pw-${rnd(12)}`, name: "結合 試験" };
  const shotsDir = join(here, "screenshots-integration");
  mkdirSync(shotsDir, { recursive: true });
  const shot = (p, n) => p.screenshot({ path: join(shotsDir, `${n}.png`), fullPage: true });

  const ctx = await browser.newContext({ locale: "ja-JP", viewport: { width: 1280, height: 900 } });
  const page = await ctx.newPage();

  await step("登録してメールのリンクで確認する（auth の画面）", async () => {
    await signupVerified(page, user.email, user.password, user.name);
  });

  await step("portal からログインすると auth の画面を経て一覧に戻る", async () => {
    await portalLogin(page, USER, user.email, user.password, `${USER}/instances`);
    await page.getByText("まだ NetBox はありません").waitFor();
    // メニューのアカウントは auth のアカウントの画面
    assert.equal(await page.getAttribute('[data-testid="account-link"]', "href"), `${ID}/account`);
    const cookies = await ctx.cookies(USER);
    const sess = cookies.find((c) => c.name === "naas_session");
    assert.ok(sess && sess.httpOnly && sess.sameSite === "Lax", JSON.stringify(cookies));
    await shot(page, "user-instances-empty");
  });

  await step("申請すると、userinfo の名前とメールアドレスで tenant に送る", async () => {
    await page.goto(`${USER}/instances/new`);
    await page.fill("#netbox_id", `it-${rnd(4).toLowerCase().replace(/[^a-z0-9]/g, "x")}`);
    await Promise.all([page.waitForURL(/\/instances\/[0-9A-Z]+$/), page.click('form[action="/instances/new"] button[type="submit"]')]);
    await page.locator('[data-flash="requested"]').waitFor();
  });

  await step("ログアウトすると auth の end_session を経てトップに戻り、auth のセッションも切れる", async () => {
    await page.goto(`${USER}/instances`);
    const old = (await ctx.cookies(USER)).find((c) => c.name === "naas_session");
    assert.ok(old);
    // portal のログアウトの直後（auth の確認の画面の前）に、アクセストークンはもう失効している（revocation）。
    // 古いセッションの Cookie を別のブラウザーに入れても、ログインしていない扱いになる
    await Promise.all([page.waitForURL(`${ID}/logout?**`), page.click('header form[action="/logout"] button')]);
    const stolen = await browser.newContext();
    await stolen.addCookies([old]);
    const r = await stolen.request.get(`${USER}/instances`, { maxRedirects: 0 });
    assert.equal(r.status(), 303);
    assert.match(r.headers()["location"], /^\/login/);
    await stolen.close();
    await page.getByText("ログアウトしますか").waitFor();
    await Promise.all([page.waitForURL(`${USER}/`), page.click('form.actions[action="/logout"] button[type="submit"]')]);
    await page.locator('[data-flash="signed_out"]').waitFor();
    await shot(page, "user-after-logout");
    await page.goto(`${USER}/instances`);
    await page.waitForURL(`${ID}/login?**`); // 自動ではログインしない
  });

  await step("グループの無い利用者は管理者ポータルに入れない", async () => {
    await portalLogin(page, USER, user.email, user.password, `${USER}/instances`);
    await page.goto(`${ADMIN}/`);
    await page.getByText("このサービスを使う権限がありません").waitFor();
    assert.equal(new URL(page.url()).origin, ID);
    await shot(page, "admin-forbidden-at-auth");
  });

  const actx = await browser.newContext({ locale: "ja-JP", viewport: { width: 1280, height: 900 } });
  const admin = await actx.newPage();
  const adminPassword = execFileSync("cat", [join(secretsDir, "bootstrap_admin_password")], { encoding: "utf8" }).trim();

  await step("管理者でログインし、利用者の画面に登録した人が出る", async () => {
    await portalLogin(admin, ADMIN, ADMIN_EMAIL, adminPassword, `${ADMIN}/`);
    await admin.getByRole("heading", { name: /承認待ち/ }).waitFor();
    await admin.goto(`${ADMIN}/users?q=${encodeURIComponent(user.email)}`);
    const row = admin.locator(`[data-testid="user-row"][data-email="${user.email}"]`);
    await row.waitFor();
    assert.equal((await row.locator('[data-testid="passkey-count"]').innerText()).trim(), "0");
    assert.equal(await row.getAttribute("data-admin"), "false");
    // 自分の行と最後の管理者：ボタンを出さない
    await admin.goto(`${ADMIN}/users?group=naas-admin`);
    const self = admin.locator(`[data-testid="user-row"][data-email="${ADMIN_EMAIL}"]`);
    assert.equal(await self.locator("form").count(), 0);
    await shot(admin, "admin-users");
  });

  await step("管理者にすると、その人も管理者ポータルに入れる。外すと入れなくなる", async () => {
    await admin.goto(`${ADMIN}/users?q=${encodeURIComponent(user.email)}`);
    const row = admin.locator(`[data-testid="user-row"][data-email="${user.email}"]`);
    await Promise.all([admin.waitForURL(/\/users/), row.locator('form[action$="/admin"] button').click()]);
    await admin.locator('[data-flash="admin_granted"]').waitFor();
    // 利用者の側：auth のセッションがあるので、そのまま管理者ポータルに入れる
    await page.goto(`${ADMIN}/`);
    await page.waitForURL(`${ADMIN}/`);
    await page.getByRole("heading", { name: /承認待ち/ }).waitFor();
    await admin.goto(`${ADMIN}/users?q=${encodeURIComponent(user.email)}`);
    await Promise.all([admin.waitForURL(/\/users/), admin.locator(`[data-testid="user-row"][data-email="${user.email}"] form[action$="/admin"] button`).click()]);
    await admin.locator('[data-flash="admin_revoked"]').waitFor();
    // userinfo の結果は 30 秒まで使い回すので、それを過ぎてから確かめる
    await sleep(31_000);
    const res = await page.goto(`${ADMIN}/users`);
    assert.equal(res.status(), 403);
    await page.getByText("管理者の権限がありません").waitFor();
  });

  await step("自分自身は管理者から外せない（偽造した要求も断る）", async () => {
    await admin.goto(`${ADMIN}/users?group=naas-admin`);
    const selfId = await admin.locator(`[data-testid="user-row"][data-email="${ADMIN_EMAIL}"]`).getAttribute("data-user-id");
    const csrf = await admin.locator('input[name="csrf"]').first().inputValue();
    const r = await admin.request.post(`${ADMIN}/users/${selfId}/admin`, { form: { csrf, admin: "false", back: "/users" }, maxRedirects: 0 });
    assert.equal(r.status(), 303);
    await admin.goto(`${ADMIN}/users`);
    await admin.locator('[data-flash="self_revoke"]').waitFor();
  });
  await actx.close();
  await ctx.close();

  // パスキー：Chromium の仮想認証器（CDP）で登録し、パスキーで portal にログインする
  const pctx = await browser.newContext({ locale: "ja-JP", viewport: { width: 1280, height: 900 } });
  const pk = await pctx.newPage();
  const cdp = await pctx.newCDPSession(pk);
  await cdp.send("WebAuthn.enable", { enableUI: false });
  // 自動入力の候補（conditional UI）を止め、ボタンで試す
  await pctx.addInitScript(() => {
    if (window.PublicKeyCredential) PublicKeyCredential.isConditionalMediationAvailable = async () => false;
  });
  const pkUser = { email: `it-pk-${rnd(4).toLowerCase()}@example.com`, password: `pw-${rnd(12)}`, name: "パスキー 試験" };

  await step("パスキーを登録する（portal のメニューから auth のアカウントの画面へ）", async () => {
    await addAuthenticator(cdp);
    await signupVerified(pk, pkUser.email, pkUser.password, pkUser.name);
    await portalLogin(pk, USER, pkUser.email, pkUser.password, `${USER}/instances`);
    await Promise.all([pk.waitForURL(`${ID}/account`), pk.click('[data-testid="account-link"]')]);
    await pk.click("[data-passkey-register]");
    await pk.locator('[data-flash="passkey_added"]').waitFor();
  });

  await step("ログアウトして、パスキーで portal にログインする", async () => {
    await pk.goto(`${USER}/instances`);
    await portalLogout(pk, `${USER}/`);
    await pk.goto(`${USER}/login?next=${encodeURIComponent("/instances/new")}`);
    await pk.waitForURL(`${ID}/login?**`);
    await Promise.all([pk.waitForURL(`${USER}/instances/new`), pk.click("[data-passkey-login]")]);
    await pk.getByRole("heading", { name: "NetBox を申請する" }).waitFor();
    await shot(pk, "user-new-after-passkey");
  });
  await pctx.close();
}

let secretsDir;
let code = 0;
let browser;
try {
  const { dir } = makeSecrets();
  secretsDir = dir;
  console.log("環境を起動しています…");
  compose(dir, "down", "-v", "--remove-orphans");
  compose(dir, "up", "-d", ...(noBuild ? [] : ["--build"]));
  await waitOK(`${ID}/healthz`, "auth", "auth");
  await waitOK(`${USER}/healthz`, "user-portal", "user-portal");
  await waitOK(`${ADMIN}/healthz`, "admin-portal", "admin-portal");
  await waitOK(`${MAILPIT}/api/v1/info`, "mailpit");
  for (const u of [USER, ADMIN]) {
    for (let i = 0; ; i++) {
      const r = await fetch(`${u}/readyz`);
      if (r.ok) break;
      if (i > 60) throw new Error(`${u}/readyz が通りません`);
      await sleep(1000);
    }
  }
  browser = await chromium.launch();
  console.log("ブラウザーの試験");
  await run(browser);
  console.log(`すべて通りました（${results.length} 件）`);
} catch (err) {
  code = 1;
  console.error(err);
  try {
    console.error(compose(secretsDir, "logs", "--tail", "40", "auth", "user-portal", "admin-portal", "notifier"));
  } catch { /* ログを取れない */ }
} finally {
  if (browser) await browser.close();
  if (!keep && secretsDir) {
    try { compose(secretsDir, "down", "-v", "--remove-orphans"); } catch { /* すでに無い */ }
    rmSync(secretsDir, { recursive: true, force: true });
  } else if (secretsDir) {
    console.log(`残しました。片付け：SECRETS_DIR=${secretsDir} docker compose -p ${PROJECT} -f compose.integration.yaml down -v`);
  }
}
process.exit(code);

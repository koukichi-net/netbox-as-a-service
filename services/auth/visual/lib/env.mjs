// 試験用の環境：MySQL 8.4 と auth のコンテナ、偽の notifier、偽の利用側（OIDC のクライアント）。
// 共有の Docker を使うので、コンテナ名は naas-id-test を前置し、ホストのポートは 18700〜18799 だけを使う。
import { execFileSync } from "node:child_process";
import { createServer } from "node:http";
import { mkdtempSync, writeFileSync, rmSync, chmodSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { createHash, randomBytes } from "node:crypto";

const here = dirname(fileURLToPath(import.meta.url));
const root = join(here, "..", "..");

export const AUTH_PORT = 18700;
export const ADMIN_PORT = 18701;
export const NOTIFIER_PORT = 18725;
export const RP_PORT = 18726;
export const PUBLIC = `http://id.localhost:${AUTH_PORT}`;
export const INTERNAL = `http://127.0.0.1:${AUTH_PORT}`;
// 管理 API と /readyz は別の待ち受け（コンテナの 8081）
export const ADMIN = `http://127.0.0.1:${ADMIN_PORT}`;
export const RP = `http://127.0.0.1:${RP_PORT}`;
export const BRAND = "iikanzi ID";
// 試験専用のダミー値
export const API_TOKEN = "visual-internal-token"; // auth → notifier
export const ADMIN_TOKEN = "visual-admin-token"; // 管理 API
export const MASTER_KEY = "visual-master-key-0123456789abcdef0123456789";
export const ADMIN_EMAIL = "admin@example.net";
export const PASSWORD = "correct-horse-battery";
export const CLIENTS = {
  app: { id: "naas-user-portal", secret: "visual-secret-user-0123456789abcdef0123", name: "NetBox as a Service", cb: `${RP}/cb` },
  admin: { id: "naas-admin-portal", secret: "visual-secret-admin-0123456789abcdef012", name: "NaaS 管理", cb: `${RP}/admin/cb` },
};

const NET = "naas-id-test-net";
const DB = "naas-id-test-vmysql";
const AUTH = "naas-id-test-auth";
const IMAGE = "naas-id-test-auth:dev";

const env = { ...process.env, PATH: `${process.env.PATH}:/Applications/Docker.app/Contents/Resources/bin` };
function docker(...args) {
  return execFileSync("docker", args, { env, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
}
function dockerQuiet(...args) {
  try { return docker(...args); } catch { return ""; }
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// ---- 偽の notifier ----
export const mails = [];
function startNotifier() {
  const srv = createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      if (req.headers.authorization !== `Bearer ${API_TOKEN}`) { res.writeHead(401).end(); return; }
      try { mails.push(JSON.parse(body)); } catch { res.writeHead(400).end(); return; }
      res.writeHead(202, { "Content-Type": "application/json" }).end('{"id":"01HZZZZZZZZZZZZZZZZZZZZZZZ"}');
    });
  });
  return new Promise((r) => srv.listen(NOTIFIER_PORT, "0.0.0.0", () => r(srv)));
}

export function lastMail(to, template) {
  for (let i = mails.length - 1; i >= 0; i--) {
    if (mails[i].to === to && mails[i].template === template) return mails[i];
  }
  return null;
}

export async function waitMail(to, template, timeout = 5000) {
  const until = Date.now() + timeout;
  while (Date.now() < until) {
    const m = lastMail(to, template);
    if (m) return m;
    await sleep(100);
  }
  throw new Error(`メールが届きません: ${template} → ${to}`);
}

// ---- 偽の利用側 ----
// /cb と /admin/cb で受けた code を覚え、画面には「戻りました」とだけ出す。
export const callbacks = [];
function startRP() {
  const srv = createServer((req, res) => {
    const u = new URL(req.url, RP);
    if (u.pathname.endsWith("/cb")) callbacks.push(Object.fromEntries(u.searchParams));
    res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
    res.end(`<!doctype html><title>RP</title><p id="rp">利用側に戻りました ${u.pathname}</p>`);
  });
  return new Promise((r) => srv.listen(RP_PORT, "127.0.0.1", () => r(srv)));
}

// PKCE 付きの認可 URL を作る。
export function authorizeURL(client, extra = {}) {
  const verifier = randomBytes(32).toString("base64url");
  const challenge = createHash("sha256").update(verifier).digest("base64url");
  const state = randomBytes(8).toString("base64url");
  const nonce = randomBytes(8).toString("base64url");
  const q = new URLSearchParams({
    client_id: client.id, redirect_uri: client.cb, response_type: "code", scope: "openid profile email groups",
    state, nonce, code_challenge: challenge, code_challenge_method: "S256", ...extra,
  });
  return { url: `${PUBLIC}/authorize?${q}`, verifier, state, nonce };
}

// 利用側と同じく、内部の URL で token と userinfo を呼ぶ。
export async function exchange(client, code, verifier) {
  const res = await fetch(`${INTERNAL}/oauth/token`, {
    method: "POST",
    headers: {
      "Content-Type": "application/x-www-form-urlencoded",
      Authorization: "Basic " + Buffer.from(`${client.id}:${client.secret}`).toString("base64"),
    },
    body: new URLSearchParams({ grant_type: "authorization_code", code, redirect_uri: client.cb, code_verifier: verifier }),
  });
  const body = await res.json();
  if (!res.ok) throw new Error(`token: ${res.status} ${JSON.stringify(body)}`);
  return body;
}

export async function userinfo(accessToken) {
  const res = await fetch(`${INTERNAL}/userinfo`, { headers: { Authorization: `Bearer ${accessToken}` } });
  return { status: res.status, body: await res.json().catch(() => ({})) };
}

export async function adminAPI(method, path, body) {
  const res = await fetch(`${ADMIN}${path}`, {
    method,
    headers: { Authorization: `Bearer ${ADMIN_TOKEN}`, "Content-Type": "application/json" },
    body: body ? JSON.stringify(body) : undefined,
  });
  return { status: res.status, body: await res.json().catch(() => ({})) };
}

export async function findUser(email) {
  const r = await adminAPI("GET", `/v1/users?q=${encodeURIComponent(email)}`);
  return r.body.items.find((u) => u.email === email);
}

// SQL を実行する（撮影の準備で、本人確認の時刻を古くするのに使う）。
export function sql(query) {
  return docker("exec", DB, "mysql", "-uroot", "-pvisual-root", "-N", "naas_auth", "-e", query);
}

// ---- 起動と停止 ----
let tmp, notifier, rp;

export async function start({ build = true } = {}) {
  stop();
  if (build) {
    console.log("auth のイメージを組んでいます…");
    execFileSync("docker", ["build", "-q", "-t", IMAGE, root], { env, stdio: ["ignore", "ignore", "inherit"] });
  }
  notifier = await startNotifier();
  rp = await startRP();
  tmp = mkdtempSync(join(tmpdir(), "naas-id-visual-"));
  chmodSync(tmp, 0o755);
  writeFileSync(join(tmp, "user_secret"), CLIENTS.app.secret + "\n", { mode: 0o644 });
  writeFileSync(join(tmp, "admin_secret"), CLIENTS.admin.secret + "\n", { mode: 0o644 });
  writeFileSync(join(tmp, "clients.yaml"), `clients:
  - id: ${CLIENTS.app.id}
    name: ${CLIENTS.app.name}
    secret_file: /config/user_secret
    redirect_uris: ["${CLIENTS.app.cb}"]
    post_logout_redirect_uris: ["${RP}/"]
  - id: ${CLIENTS.admin.id}
    name: ${CLIENTS.admin.name}
    secret_file: /config/admin_secret
    redirect_uris: ["${CLIENTS.admin.cb}"]
    post_logout_redirect_uris: ["${RP}/admin/login"]
    required_group: naas-admin
    access_token_ttl: 8h
`, { mode: 0o644 });

  docker("network", "create", NET);
  docker("run", "-d", "--name", DB, "--network", NET, "-e", "MYSQL_ROOT_PASSWORD=visual-root", "-e", "MYSQL_DATABASE=naas_auth",
    "--tmpfs", "/var/lib/mysql:rw", "mysql:8.4");
  console.log("MySQL の起動を待っています…");
  for (let i = 0; ; i++) {
    if (dockerQuiet("exec", DB, "mysql", "-h127.0.0.1", "-uroot", "-pvisual-root", "-e", "SELECT 1") !== "") break;
    if (i > 90) throw new Error("MySQL が起動しません");
    await sleep(1000);
  }
  docker("run", "-d", "--name", AUTH, "--network", NET, "-p", `127.0.0.1:${AUTH_PORT}:8080`, "-p", `127.0.0.1:${ADMIN_PORT}:8081`,
    "--add-host", "host.docker.internal:host-gateway",
    "-v", `${tmp}:/config:ro`,
    "-e", `DB_DSN=root:visual-root@tcp(${DB}:3306)/naas_auth`,
    "-e", `INTERNAL_API_TOKEN=${API_TOKEN}`,
    "-e", `ADMIN_API_TOKEN=${ADMIN_TOKEN}`,
    "-e", `NOTIFIER_URL=http://host.docker.internal:${NOTIFIER_PORT}`,
    "-e", `PUBLIC_URL=${PUBLIC}`,
    "-e", "OIDC_CLIENTS_FILE=/config/clients.yaml",
    "-e", `DEFAULT_RETURN_URL=${RP}/`,
    "-e", `BOOTSTRAP_ADMIN_EMAIL=${ADMIN_EMAIL}`,
    "-e", `BOOTSTRAP_ADMIN_PASSWORD=${PASSWORD}`,
    "-e", `MASTER_KEY=${MASTER_KEY}`,
    // 撮影と試験は同じ接続元から何度も登録・ログインするので、接続元 IP ごとの上限は大きくする。
    // 宛先ごとの上限（既定）は 429 の画面の撮影に使う
    "-e", "RATE_LIMIT_LOGIN_PER_IP=10000",
    "-e", "RATE_LIMIT_AUTHORIZE_PER_IP=10000",
    "-e", "RATE_LIMIT_MAIL_PER_IP=10000",
    IMAGE);
  console.log("auth の起動を待っています…");
  for (let i = 0; ; i++) {
    try {
      const r = await fetch(`${ADMIN}/readyz`);
      if (r.ok) break;
    } catch { /* まだ */ }
    if (i > 60) {
      console.error(dockerQuiet("logs", AUTH));
      throw new Error("auth が起動しません");
    }
    await sleep(500);
  }
}

export function authLogs() { return dockerQuiet("logs", AUTH); }

export function stop() {
  dockerQuiet("rm", "-f", "-v", AUTH);
  dockerQuiet("rm", "-f", "-v", DB);
  dockerQuiet("network", "rm", NET);
  if (notifier) { notifier.close(); notifier = null; }
  if (rp) { rp.close(); rp = null; }
  if (tmp) { rmSync(tmp, { recursive: true, force: true }); tmp = null; }
}

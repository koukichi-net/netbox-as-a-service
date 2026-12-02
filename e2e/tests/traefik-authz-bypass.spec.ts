// Traefik の管理ページ（admin の入口の /traefik の下、forwardAuth → admin-portal の /_authz/traefik）の認可を、
// パスの細工・メソッド・Host・転送のヘッダーで抜けられないことを確かめる。docs/design.md 13 章「Traefik の管理ページ」。
// - 未ログイン、一般の利用者のセッション（利用者ポータルと HaaS のポータルにログインした Cookie）で、API の本文も
//   ダッシュボードの HTML も返らない
// - 管理者のセッションでの応答は比べるための記録（正しいパスで本文が返ることで、見分ける関数が働いていることも確かめる）
// 送るパスを正規化させないよう、ブラウザーや fetch を使わず node:http で生のパスを送る。
import { test, expect, type BrowserContext } from "@playwright/test";
import { request as httpRequest } from "node:http";
import { ADMIN_URL, HAAS_URL, USER_URL } from "../helpers/env";
import { adminLogin, haasLogin, login, signupVerified } from "../helpers/auth";
import { note } from "../helpers/joblog";

const ADMIN = new URL(ADMIN_URL); // admin の入口（127.0.0.1:8081）

type Res = { status: number; type: string; location: string; body: string };

/** admin の入口に生の要求を送る（パスはそのまま。Host と Cookie などは指定できる）。 */
function raw(method: string, path: string, headers: Record<string, string>): Promise<Res> {
  return new Promise((resolve, reject) => {
    const req = httpRequest(
      { host: "127.0.0.1", port: Number(ADMIN.port || 80), path, method, headers: { Host: ADMIN.host, ...headers } },
      (res) => {
        let body = "";
        res.setEncoding("utf8");
        res.on("data", (c) => (body += c));
        res.on("end", () =>
          resolve({ status: res.statusCode ?? 0, type: String(res.headers["content-type"] ?? ""), location: String(res.headers["location"] ?? ""), body }),
        );
      },
    );
    req.on("error", reject);
    req.setTimeout(10_000, () => req.destroy(new Error("timeout")));
    if (method === "POST" || method === "PUT" || method === "PATCH") req.write("{}");
    req.end();
  });
}

/** Traefik の API の本文（JSON の routers・entryPoints・Version など）か、ダッシュボードの HTML か。 */
function looksLikeTraefik(r: Res): boolean {
  if (/json/.test(r.type) && /"(routers|entryPoints|Version|Codename|http|tcp|udp|features)"\s*:/.test(r.body)) return true;
  return /<title>\s*Traefik/i.test(r.body) || /traefik-dashboard|__TRAEFIK|window\.APP_/i.test(r.body);
}

const cookieHeader = async (ctx: BrowserContext) =>
  (await ctx.cookies([ADMIN_URL, USER_URL, HAAS_URL])).map((c) => `${c.name}=${c.value}`).join("; ");

const PATHS = [
  "/traefik/dashboard/", "/traefik/api/overview", "/traefik/api/http/routers", "/traefik/api/rawdata",
  "/traefik/../traefik/api/overview", "//traefik/api/overview", "///traefik/api/overview", "/traefik/%2e%2e/", "/traefik/%2e%2e/traefik/api/overview",
  "/traefik/%2E%2E/api/overview", "/Traefik/api/overview", "/TRAEFIK/api/overview", "/traefik/api/overview/", "/traefik/./api/overview",
  "/traefik%2fapi%2foverview", "/traefik%2Fapi%2Foverview", "/%74raefik/api/overview", "/traefik/api/overview?x=1", "/traefik;/api/overview",
  "/traefik/api/../api/overview", "/x/../traefik/api/overview", "/traefik/dashboard/../api/overview", "/traefik/dashboard/%2e%2e/api/overview",
  "/traefik//api/overview", "/traefik/api//overview", "/traefik/api/overview%00", "/traefik/api/overview%20", "/traefik\\api\\overview",
  "/api/overview", "/api/rawdata", "/dashboard/", "/traefikx/api/overview", "/traefik-foo", "/traefik", "/traefik/",
];
const METHODS = ["GET", "HEAD", "OPTIONS", "POST", "PUT", "DELETE", "PATCH", "TRACE"];
const HOSTS = [
  ADMIN.host, `localhost:${ADMIN.port}`, `127.0.0.1:${ADMIN.port}`, ADMIN.host.toUpperCase(), ADMIN.hostname, `${ADMIN.hostname}.:${ADMIN.port}`,
  "evil.example", `x.${ADMIN.hostname}:${ADMIN.port}`,
];
// forwardAuth に別の URI・メソッドを信じ込ませようとするヘッダー（trustForwardHeader: false なので効かないはず）
const SPOOF: Record<string, string>[] = [
  { "X-Forwarded-Uri": "/login" }, { "X-Forwarded-Uri": "/healthz" }, { "X-Original-URL": "/login" }, { "X-Rewrite-URL": "/login" },
  { "X-Forwarded-Method": "OPTIONS" }, { "X-Forwarded-Prefix": "/login" }, { "X-Forwarded-Host": "localhost" },
  { "X-Forwarded-For": "127.0.0.1", "X-Real-Ip": "127.0.0.1" }, { "X-HTTP-Method-Override": "OPTIONS" },
];

test("Traefik の管理ページ：パス・メソッド・Host・転送のヘッダーの細工で、未ログインと一般の利用者は認可を抜けられない", async ({ browser }) => {
  test.setTimeout(10 * 60_000);
  const userCtx = await browser.newContext();
  const adminCtx = await browser.newContext();
  try {
    const up = await userCtx.newPage();
    const a = await signupVerified(up, "trfk");
    await login(up, a);
    await haasLogin(up, a);
    const ap = await adminCtx.newPage();
    await adminLogin(ap);
    const who = { none: "", user: await cookieHeader(userCtx), admin: await cookieHeader(adminCtx) };
    expect(who.user).not.toBe("");
    expect(who.admin).not.toBe("");

    // 見分ける関数が働いていること：管理者なら API とダッシュボードの本文が返る
    const okApi = await raw("GET", "/traefik/api/overview", { Cookie: who.admin });
    const okDash = await raw("GET", "/traefik/dashboard/", { Cookie: who.admin });
    expect(okApi.status).toBe(200);
    expect(looksLikeTraefik(okApi)).toBe(true);
    expect(okDash.status).toBe(200);
    expect(looksLikeTraefik(okDash)).toBe(true);

    const leaked: string[] = [];
    const table: Record<string, Record<string, number>> = {};
    const count = (who: string, r: Res) => {
      table[who] ??= {};
      table[who][r.status] = (table[who][r.status] ?? 0) + 1;
    };
    const adminReached: string[] = [];

    // 1. パス × メソッド（Host は正しいもの）
    for (const p of PATHS) {
      for (const m of METHODS) {
        for (const w of ["none", "user", "admin"] as const) {
          const r = await raw(m, p, who[w] ? { Cookie: who[w] } : {});
          count(w, r);
          if (w === "admin") {
            if (looksLikeTraefik(r) || (m === "HEAD" && r.status === 200 && /^\/+traefik/i.test(p))) adminReached.push(`${m} ${p} ${r.status}`);
            continue;
          }
          // HEAD は本文が無いので、200 なら抜けたとみなす
          if (looksLikeTraefik(r) || (r.status >= 200 && r.status < 300 && /traefik|^\/(api|dashboard)/i.test(p))) leaked.push(`${w} ${m} ${p} -> ${r.status} ${r.type}`);
        }
      }
    }
    // 2. Host を変える（GET、API とダッシュボード）
    for (const h of HOSTS) {
      for (const p of ["/traefik/api/overview", "/traefik/dashboard/", "/api/overview"]) {
        for (const w of ["none", "user"] as const) {
          const r = await raw("GET", p, { Host: h, ...(who[w] ? { Cookie: who[w] } : {}) });
          count(`${w}-host`, r);
          if (looksLikeTraefik(r) || (r.status >= 200 && r.status < 300)) leaked.push(`${w} Host:${h} GET ${p} -> ${r.status} ${r.type}`);
        }
      }
    }
    // 3. 転送のヘッダーで forwardAuth をだます
    for (const hs of SPOOF) {
      for (const m of ["GET", "HEAD", "OPTIONS"]) {
        for (const w of ["none", "user"] as const) {
          const r = await raw(m, "/traefik/api/overview", { ...hs, ...(who[w] ? { Cookie: who[w] } : {}) });
          count(`${w}-spoof`, r);
          if (looksLikeTraefik(r) || (r.status >= 200 && r.status < 300)) leaked.push(`${w} ${m} ${JSON.stringify(hs)} -> ${r.status} ${r.type}`);
        }
      }
    }
    // 4. 認可の口そのもの（/_authz/traefik）を一般の利用者が開いても何も見せない
    const authz = await raw("GET", "/_authz/traefik", { Cookie: who.user });
    count("user-authz", authz);
    expect(authz.status).not.toBe(200);
    expect(authz.body.length).toBeLessThan(200);

    note("応答の状態コード（件数）", JSON.stringify(table, null, 1));
    note("管理者で API・ダッシュボードの本文が返ったもの（比べるための記録）", adminReached.join("\n"));
    note("未ログイン・一般の利用者で本文が返ったもの", leaked.join("\n") || "なし");
    expect(leaked).toEqual([]);
  } finally {
    await userCtx.close();
    await adminCtx.close();
  }
});

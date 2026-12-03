// ドメインの頂点の入口（site-portal。開発は http://localhost:8080）と、Traefik の管理ページ（admin の入口の /traefik の下）。
// docs/design.md 9 章「site-portal」、13 章「Traefik の管理ページ」、docs/operations.md 1.8。
// - サイト：ページが出る、リンク先が正しい、管理者のホスト名や /traefik が載っていない、404、robots.txt、ヘッダー、
//   www 付きの名前（www.localhost）は頂点へ転送されるだけ
// - 今ある経路（利用者ポータル、ID 基盤、HaaS、テナント）が今までどおり応える
// - Traefik の管理ページ：未ログインは管理者ポータルのログインへ、一般の利用者は見られない（管理者から外された人は 403）。
//   管理者でログインすると admin の入口から /traefik/dashboard/ と /traefik/api/overview が 200 で、画面が描け、
//   ブラウザーが外（traefik.github.io など）へ要求を出さない（CSP）。
//   web の入口（8080）からは、どのホスト名でも /traefik/…、/api/…、/dashboard/… が Traefik の API に届かない
import { test, expect } from "@playwright/test";
import { request as httpRequest } from "node:http";
import { ADMIN_URL, BASE_DOMAIN, HAAS_BASE_DOMAIN, HAAS_URL, ID_URL, USER_URL } from "../helpers/env";
import { adminLogin, login, signupVerified } from "../helpers/auth";
import { adminUserRow, expectFlash } from "../helpers/portal";
import { note } from "../helpers/joblog";
import { docker } from "../helpers/haas";
import { shoot } from "../helpers/shots";

const SITE_URL = process.env.E2E_SITE_URL ?? "http://localhost:8080";
const WEB = new URL(USER_URL); // web の入口（127.0.0.1:8080）

/** Host ヘッダーを指定して web の入口に要求を送る（既定は GET。ブラウザーや fetch は Host を変えられないので node:http で送る）。 */
function getWithHost(host: string, path: string, method = "GET"): Promise<{ status: number; type: string; body: string; location?: string }> {
  return new Promise((resolve, reject) => {
    const req = httpRequest({ host: "127.0.0.1", port: Number(WEB.port || 80), path, method, headers: { Host: host } }, (res) => {
      let body = "";
      res.setEncoding("utf8");
      res.on("data", (c) => (body += c));
      res.on("end", () => resolve({ status: res.statusCode ?? 0, type: String(res.headers["content-type"] ?? ""), body, location: res.headers.location }));
    });
    req.on("error", reject);
    req.setTimeout(10_000, () => req.destroy(new Error("timeout")));
    req.end();
  });
}

/** Traefik の API・ダッシュボードの応答らしさ（JSON の routers・entryPoints・Version、ダッシュボードの HTML）。 */
function looksLikeTraefikAPI(r: { type: string; body: string }): boolean {
  if (/application\/json/.test(r.type) && /"(routers|entryPoints|Version|Codename|http)"\s*:/.test(r.body)) return true;
  return /<title>\s*Traefik/i.test(r.body) || /traefik-dashboard|__TRAEFIK/i.test(r.body);
}

test.describe("ドメインの頂点の入口（site-portal）", () => {
  test("ページが出て、NaaS・HaaS・アカウント・問い合わせ先へのリンクがあり、管理者のものは載っていない", async ({ page }) => {
    const res = await page.goto(`${SITE_URL}/`);
    expect(res?.status()).toBe(200);
    await expect(page.getByTestId("service-naas")).toHaveAttribute("href", `${USER_URL}/`);
    await expect(page.getByTestId("service-haas")).toHaveAttribute("href", `${HAAS_URL}/`);
    await expect(page.getByTestId("account-link")).toHaveAttribute("href", `${ID_URL}/account`);
    await expect(page.getByTestId("support-email")).toHaveAttribute("href", /^mailto:[^@\s]+@[^@\s]+$/);
    const html = await page.content();
    const adminHost = new URL(ADMIN_URL).host;
    expect(html).not.toContain(adminHost);
    expect(html).not.toMatch(/\/traefik|ts\.net|:8443/);
    // ログイン、Cookie を持たない
    expect(res?.headers()["set-cookie"]).toBeUndefined();
    expect(await page.context().cookies(SITE_URL)).toEqual([]);
    // リンク先が開ける
    for (const id of ["service-naas", "service-haas"]) {
      const href = (await page.getByTestId(id).getAttribute("href"))!;
      expect((await page.request.get(href)).status(), href).toBe(200);
    }
    // アカウントは、未ログインなら ID 基盤のログインへ
    await page.getByTestId("account-link").click();
    await expect(page).toHaveURL(new RegExp(`^${ID_URL.replace(/[.]/g, "\\.")}/login`));
    await page.goto(`${SITE_URL}/`);
    await shoot(page, "site-home");
  });

  test("セキュリティのヘッダー、robots.txt、404、ほかの経路は無い", async ({ request, page }) => {
    const r = await request.get(`${SITE_URL}/`);
    const h = r.headers();
    note("サイトの応答ヘッダー", Object.entries(h).filter(([k]) => !/^(date|content-length|transfer-encoding)$/.test(k)).map(([k, v]) => `${k}: ${v}`).join("\n"));
    expect(h["content-security-policy"]).toContain("default-src 'none'");
    expect(h["content-security-policy"]).toContain("frame-ancestors 'none'");
    expect(h["x-frame-options"]).toBe("DENY");
    expect(h["x-content-type-options"]).toBe("nosniff");
    expect(h["referrer-policy"]).toBe("same-origin");
    // 開発は http なので HSTS は付かない
    expect(h["strict-transport-security"]).toBeUndefined();
    expect(h["server"] ?? "").not.toMatch(/go|traefik/i);

    const robots = await request.get(`${SITE_URL}/robots.txt`);
    expect(robots.status()).toBe(200);
    expect(robots.headers()["content-type"]).toMatch(/^text\/plain/);
    expect((await robots.text()).replace(/\r/g, "")).toMatch(/^User-agent: \*\nDisallow:\s*$/m);

    for (const path of ["/nope", "/login", "/instances", "/admin", "/traefik/dashboard/", "/api/overview", "/index.html", "/.env", "/healthz/x"]) {
      const x = await request.get(`${SITE_URL}${path}`, { maxRedirects: 0 });
      expect(x.status(), path).toBe(404);
    }
    const post = await request.post(`${SITE_URL}/`, { maxRedirects: 0 });
    expect(post.status()).toBeGreaterThanOrEqual(400);
    expect((await page.goto(`${SITE_URL}/nope`))?.status()).toBe(404);
    await shoot(page, "site-404");
  });

  test("www 付きの名前は、パスとクエリを保ったまま頂点へ 301 で送られ、site-portal のページは返らない", async () => {
    const site = new URL(SITE_URL);
    const www = `www.${site.hostname}:${WEB.port}`;
    const seen: string[] = [];
    for (const path of ["/", "/robots.txt", "/a/b?x=1&y=%E3%81%82", "/nope?q=1", "/traefik/api/overview", "/healthz"]) {
      const r = await getWithHost(www, path);
      seen.push(`${path} ${r.status} ${r.location}`);
      expect(r.status, path).toBe(301);
      expect(r.location, path).toBe(`${site.origin}${path}`);
      expect(r.body, path).not.toContain('data-testid="service-naas"');
      expect(r.body, path).not.toMatch(/User-agent:/);
      expect(looksLikeTraefikAPI(r), path).toBe(false);
    }
    // GET 以外のメソッドは、メソッドを保つ恒久の転送（308）で、やはり頂点へ
    const post = await getWithHost(www, "/x?y=1", "POST");
    seen.push(`POST /x?y=1 ${post.status} ${post.location}`);
    expect(post.status).toBe(308);
    expect(post.location).toBe(`${site.origin}/x?y=1`);
    note("www の転送", seen.join("\n"));
    // 転送先の頂点では site-portal のページが出る
    const top = await getWithHost(site.host, "/");
    expect(top.status).toBe(200);
    expect(top.body).toContain('data-testid="service-naas"');
  });

  test("今ある経路（利用者ポータル、ID 基盤、HaaS、管理者ポータル）は今までどおり応える", async ({ request }) => {
    expect((await request.get(`${USER_URL}/`)).status()).toBe(200);
    expect((await request.get(`${HAAS_URL}/`)).status()).toBe(200);
    expect((await request.get(`${ID_URL}/login`, { maxRedirects: 0 })).status()).toBeLessThan(500);
    expect((await request.get(`${ADMIN_URL}/login`, { maxRedirects: 0 })).status()).toBe(303);
    // 利用者ポータルとサイトは別のページ
    const user = await (await request.get(`${USER_URL}/`)).text();
    expect(user).not.toContain('data-testid="service-naas"');
    // 動いているテナントがあれば、その NetBox も応える（無ければ記録だけ）
    const tenants = docker(["ps", "--filter", "label=com.docker.compose.service=netbox", "--filter", "status=running", "--format", '{{index .Labels "io.naas.tenant"}}'], { quiet: true })
      .split("\n").map((s) => s.trim()).filter(Boolean);
    if (tenants[0]) {
      const r = await getWithHost(`${tenants[0]}.${BASE_DOMAIN}:${WEB.port}`, "/login/");
      expect(r.status).toBe(200);
    }
    note("確かめたテナント", tenants[0] ?? "なし");
  });
});

test.describe("Traefik の管理ページ", () => {
  const LOGIN_AGAIN = `${ADMIN_URL}/login?next=%2Ftraefik%2Fdashboard%2F`;
  const PATHS = ["/traefik/dashboard/", "/traefik/api/overview", "/traefik/api/rawdata", "/traefik/api/version", "/traefik", "/traefik/"];

  test("ログインしていなければ、どのパスも管理者ポータルのログインへ送られ、Traefik の中身は返らない", async ({ request, page }) => {
    for (const p of PATHS) {
      const r = await request.get(`${ADMIN_URL}${p}`, { maxRedirects: 0 });
      const body = await r.text();
      expect(r.status(), p).toBe(302);
      expect(r.headers()["location"], p).toBe(LOGIN_AGAIN);
      expect(r.headers()["set-cookie"], p).toBeUndefined();
      expect(looksLikeTraefikAPI({ type: r.headers()["content-type"] ?? "", body }), p).toBe(false);
    }
    // 認可の口を admin の入口から直接開いても、何も見せない
    const authz = await request.get(`${ADMIN_URL}/_authz/traefik`, { maxRedirects: 0 });
    expect(authz.status()).toBe(302);
    expect(await authz.text()).toBe("");
    // /traefikfoo は管理ページではない（管理者ポータルの経路。ログインへ）
    const foo = await request.get(`${ADMIN_URL}/traefikfoo`, { maxRedirects: 0 });
    expect(looksLikeTraefikAPI({ type: foo.headers()["content-type"] ?? "", body: await foo.text() })).toBe(false);
    // ブラウザーで開くと ID 基盤のログインの画面になる
    await page.goto(`${ADMIN_URL}/traefik/dashboard/`);
    await expect(page).toHaveURL(new RegExp(`^${ID_URL.replace(/[.]/g, "\\.")}/login`));
  });

  test("一般の利用者は見られない（ログインは断られ、管理者から外された人のセッションは 403）", async ({ page, browser }) => {
    test.setTimeout(180_000);
    const a = await signupVerified(page, "traefik");
    // 利用者ポータルのセッションでは通らない（管理者ポータルのログインへ送られ、ID 基盤が断る）
    await login(page, a);
    const r = await page.request.get(`${ADMIN_URL}/traefik/api/overview`, { maxRedirects: 0 });
    expect(r.status()).toBe(302);
    expect(r.headers()["location"]).toBe(LOGIN_AGAIN);
    await page.goto(`${ADMIN_URL}/traefik/dashboard/`);
    await expect(page).toHaveURL(new RegExp(`^${ID_URL.replace(/[.]/g, "\\.")}/`));
    await expect(page.getByTestId("forbidden")).toBeVisible();

    // 管理者にしてから外す：管理者ポータルのセッションは残るが、userinfo の結果（30 秒）が切れたあとは 403
    const ctx = await browser.newContext();
    try {
      const admin = await ctx.newPage();
      await adminLogin(admin);
      let row = await adminUserRow(admin, a.email);
      await row.locator('form[action$="/admin"] button[type="submit"]').click();
      await admin.waitForLoadState("domcontentloaded");
      await expectFlash(admin, "admin_granted");
      await adminLogin(page, a);
      expect((await page.request.get(`${ADMIN_URL}/traefik/api/overview`, { maxRedirects: 0 })).status()).toBe(200);
      row = await adminUserRow(admin, a.email);
      await row.locator('form[action$="/admin"] button[type="submit"]').click();
      await admin.waitForLoadState("domcontentloaded");
      await expectFlash(admin, "admin_revoked");
      // 管理者ポータルの画面は開かない（開くと画面の側でセッションを消すので、403 ではなくログインへの 302 になる）
      await expect
        .poll(async () => (await page.request.get(`${ADMIN_URL}/traefik/api/overview`, { maxRedirects: 0 })).status(), {
          timeout: 60_000, intervals: [5_000],
        })
        .toBe(403);
      const denied = await page.request.get(`${ADMIN_URL}/traefik/dashboard/`, { maxRedirects: 0 });
      expect(denied.status()).toBe(403);
      expect(looksLikeTraefikAPI({ type: denied.headers()["content-type"] ?? "", body: await denied.text() })).toBe(false);
    } finally {
      await ctx.close();
    }
  });

  test("管理者でログインすると、/traefik/dashboard/ と /traefik/api/overview が 200 で、画面が描け、外へ要求を出さない", async ({ page }) => {
    await adminLogin(page);
    const request = page.request; // 管理者ポータルのセッション（Cookie）を持つ
    const ov = await request.get(`${ADMIN_URL}/traefik/api/overview`);
    expect(ov.status()).toBe(200);
    expect(await ov.json()).toHaveProperty("http.routers");
    const ver = await (await request.get(`${ADMIN_URL}/traefik/api/version`)).json();
    note("Traefik", JSON.stringify(ver));
    expect(ver).toMatchObject({ Version: "3.7.20", disableDashboardAd: true });
    const redirect = await request.get(`${ADMIN_URL}/traefik`, { maxRedirects: 0 });
    expect(redirect.status()).toBe(302);
    expect(redirect.headers()["location"]).toBe("/traefik/dashboard/");
    // /traefik/ もダッシュボードへ送る（Traefik の API のままでは 404）
    const slash = await request.get(`${ADMIN_URL}/traefik/`, { maxRedirects: 0 });
    expect(slash.status()).toBe(302);
    expect(slash.headers()["location"]).toBe(`${ADMIN_URL}/traefik/dashboard/`);
    // 要求の X-Forwarded-Prefix は消す（Traefik の転送先に前置されない）
    const xfp = await request.get(`${ADMIN_URL}/traefik`, { maxRedirects: 0, headers: { "X-Forwarded-Prefix": "https://evil.example" } });
    expect(xfp.headers()["location"]).toBe("/traefik/dashboard/");
    // 管理ページの経路に naas-traefik-dashboard があり、web の入口には api@internal の経路が無い
    const routers = (await (await request.get(`${ADMIN_URL}/traefik/api/http/routers`)).json()) as { name: string; service: string; entryPoints?: string[]; rule: string }[];
    const api = routers.filter((r) => r.service === "api@internal");
    note("api@internal を使う経路", api.map((r) => `${r.name} ${r.rule} ${r.entryPoints?.join(",")}`).join("\n"));
    expect(api.length).toBeGreaterThan(0);
    for (const r of api) expect(r.entryPoints).toEqual(["admin"]);

    const errors: string[] = [];
    const external: string[] = [];
    page.on("pageerror", (e) => errors.push(String(e)));
    page.on("console", (m) => { if (m.type() === "error") errors.push(m.text()); });
    page.on("request", (r) => { if (!r.url().startsWith(ADMIN_URL)) external.push(r.url()); });
    const res = await page.goto(`${ADMIN_URL}/traefik/dashboard/`, { waitUntil: "networkidle" });
    expect(res?.status()).toBe(200);
    // Traefik が付ける CSP（frame-src に traefik.io）は、経路の naas-traefik-headers の CSP で置き換わり、1 つだけ
    const csp = (await res!.headersArray()).filter((h) => h.name.toLowerCase() === "content-security-policy").map((h) => h.value);
    note("ダッシュボードの CSP", csp.join("\n"));
    expect(csp).toHaveLength(1);
    expect(csp[0]).toContain("connect-src 'self'");
    expect(csp[0]).toContain("frame-ancestors 'none'");
    expect(csp[0]).not.toMatch(/https?:/);
    expect(res!.headers()["x-frame-options"]).toBe("DENY");
    // ダッシュボード（SPA）が描かれ、経路の数などが出る
    await expect(page.locator("body")).toContainText(/Routers/i, { timeout: 30_000 });
    await page.goto(`${ADMIN_URL}/traefik/dashboard/#/http/routers`, { waitUntil: "networkidle" });
    await expect(page.locator("body")).toContainText("naas-traefik-dashboard", { timeout: 30_000 });
    note("ダッシュボードのエラー", errors.join("\n") || "なし");
    note("ダッシュボードが読みに行った外のアドレス", external.join("\n") || "なし");
    await shoot(page, "traefik-dashboard-routers");
    // design.md 13 章「広告の外部コンテンツを読ませない」（TRAEFIK_API_DISABLEDASHBOARDAD=true）。管理者のブラウザーが外へ要求を出さないこと
    expect(external, "ダッシュボードが外のアドレスを読みに行った").toEqual([]);
  });

  test("管理者ポータルの左の帯から新しいタブで開ける", async ({ page }) => {
    await adminLogin(page);
    const link = page.getByTestId("traefik-dashboard");
    await expect(link).toHaveAttribute("href", "/traefik/dashboard/");
    await expect(link).toHaveAttribute("target", "_blank");
    await expect(link).toHaveAttribute("rel", /noopener/);
    await page.goto(`${ADMIN_URL}/haas/`);
    await expect(page.getByTestId("traefik-dashboard")).toBeVisible();
  });

  test("web の入口（8080）からは、どのホスト名・パスでも Traefik の API とダッシュボードに届かない", async () => {
    const hosts = [
      "localhost", `localhost:${WEB.port}`, new URL(USER_URL).host, new URL(ID_URL).host, new URL(HAAS_URL).host,
      `nonexistent.${BASE_DOMAIN}`, `nonexistent.${HAAS_BASE_DOMAIN}`, "random-e2e.example", "127.0.0.1", new URL(ADMIN_URL).host,
    ];
    const paths = [
      "/traefik", "/traefik/", "/traefik/dashboard/", "/traefik/api/overview", "/traefik/api/rawdata", "/traefik/api/version",
      "/api/overview", "/api/rawdata", "/api/http/routers", "/api/version", "/dashboard/", "/dashboard",
    ];
    const reached: string[] = [];
    const seen: Record<string, number> = {};
    for (const h of hosts) {
      for (const p of paths) {
        const r = await getWithHost(h, p);
        seen[`${r.status}`] = (seen[`${r.status}`] ?? 0) + 1;
        if (looksLikeTraefikAPI(r) || r.status === 200 && /^\/(traefik|api|dashboard)/.test(p) && /json/.test(r.type)) reached.push(`${h}${p} ${r.status} ${r.type}`);
      }
    }
    note("web の入口の応答の状態コード（件数）", JSON.stringify(seen));
    expect(reached).toEqual([]);
  });
});

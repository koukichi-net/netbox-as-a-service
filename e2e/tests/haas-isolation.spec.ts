// HaaS の隔離：テナントの Headscale に Traefik 越しで届くパス、NaaS と HaaS で同じ ID のインスタンス。
import { get as httpGet } from "node:http";
import { adminLogin, haasLogin, login, signupVerified } from "../helpers/auth";
import { ADMIN_URL, BASE_DOMAIN, HAAS_URL, TENANT_PORT, USER_URL, haasTenantURL, newHeadscaleId, tenantURL } from "../helpers/env";
import { adminApprove, confirmDelete, expectFlash, requestInstance, statusBadge } from "../helpers/portal";
import { provisionerAvailable } from "../helpers/fixtures";
import {
  MIN, test, expect, approveAsAdmin, createHsUser, docker, haasConfirmDelete, haasProvisionerAvailable, haasRequest, tabURL,
  tenantContainers, waitHaasStatus,
} from "../helpers/haas";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");

// Host ヘッダーを自由に付けて 127.0.0.1 の Traefik に送る（*.localhost の名前解決に頼らない）。
function rawGet(host: string, path: string, headers: Record<string, string> = {}): Promise<{ status: number; body: string }> {
  return new Promise((resolve, reject) => {
    const req = httpGet({ host: "127.0.0.1", port: Number(TENANT_PORT), path, headers: { Host: host, ...headers }, agent: false, timeout: 10_000 }, (res) => {
      let body = "";
      res.setEncoding("utf8");
      res.on("data", (c) => (body += c));
      res.on("end", () => resolve({ status: res.statusCode ?? 0, body }));
    });
    req.on("timeout", () => req.destroy(new Error("timeout")));
    req.on("error", reject);
  });
}

test("テナントの Headscale：/api/v1/* はキーなしで 401、/metrics や /debug は外から見えない", async ({ page, haasTrack }) => {
  test.setTimeout(10 * MIN);
  const user = await signupVerified(page, "hsiso");
  await haasLogin(page, user);
  const hsId = newHeadscaleId("iso");
  const id = await haasRequest(page, hsId);
  haasTrack(id, hsId);
  await approveAsAdmin(page.context().browser()!, id);
  await waitHaasStatus(page, id, "running", 5 * MIN);
  const host = `${hsId}.haas.localhost:${TENANT_PORT}`;

  expect((await rawGet(host, "/health")).status).toBe(200);
  for (const p of ["/api/v1/user", "/api/v1/node", "/api/v1/apikey", "/api/v1/preauthkey", "/api/v1/policy"]) {
    expect((await rawGet(host, p)).status, `${p} キーなし`).toBe(401);
    expect((await rawGet(host, p, { Authorization: "Bearer hskey-api-AAAAAAAAAAAA-bogusbogusbogusbogusbogus" })).status, `${p} 偽のキー`).toBe(401);
  }
  for (const p of ["/metrics", "/debug/pprof/", "/debug/", "/debug/pprof/heap"]) {
    const r = await rawGet(host, p);
    expect(r.status, p).not.toBe(200);
    expect(r.body).not.toMatch(/go_goroutines|headscale_|pprof/);
  }
  // 運営の待ち受け（gRPC の 50443、metrics の 9090）はコンテナの外に出ていない
  const ports = docker(["ps", "--filter", `label=io.haas.tenant=${hsId}`, "--format", "{{.Ports}}"]).trim();
  expect(ports).not.toMatch(/->/);
  // HaaS のテナントは NaaS のドメインでは届かず、HaaS の利用者ポータルのホストにも出ない
  expect((await rawGet(`${hsId}.${BASE_DOMAIN}:${TENANT_PORT}`, "/health")).status).toBe(404);
  expect((await rawGet(`haas.localhost:${TENANT_PORT}`, "/health")).body).not.toContain('"status":"pass"');
});

test.describe("NaaS と HaaS で同じ ID", () => {
  test.skip(!provisionerAvailable(), "provisioner が動いていないため skip（E2E_PROVISIONER=1 で強制）");

  test("同じ ID のインスタンスを両方作っても互いに影響せず、片方を消してももう片方が残る", async ({ page, browser, track, haasTrack }) => {
    test.setTimeout(30 * MIN);
    const user = await signupVerified(page, "hsboth");
    const sameId = newHeadscaleId("same");
    const naasBase = tenantURL(sameId);
    const haasBase = haasTenantURL(sameId);

    // NaaS で申請して承認する（構築には数分かかる）
    await login(page, user);
    const naasInst = await requestInstance(page, sameId);
    track(naasInst, sameId);
    const adminCtx = await browser.newContext();
    try {
      const admin = await adminCtx.newPage();
      await adminLogin(admin);
      await adminApprove(admin, naasInst);
    } finally {
      await adminCtx.close();
    }

    // HaaS でも同じ ID が空いていて、申請と構築ができる
    await haasLogin(page, user);
    const haasInst = await haasRequest(page, sameId);
    haasTrack(haasInst, sameId);
    await approveAsAdmin(browser, haasInst);
    await waitHaasStatus(page, haasInst, "running", 15 * MIN); // NaaS の構築の後ろに並ぶことはない（別の順番待ち）
    await createHsUser(page, haasInst, "bob");

    // NaaS の構築が終わるのを待つ
    await expect
      .poll(async () => {
        // 処理中の画面は自分でも読み直すので、遷移がぶつかったら次の回でやり直す（flow-b の waitStatus と同じ）
        let s: string | null;
        try {
          await page.goto(`${USER_URL}/instances/${naasInst}`);
          s = await statusBadge(page).getAttribute("data-status", { timeout: 5_000 });
        } catch (e) {
          if (/interrupted by another navigation|Execution context was destroyed|Timeout/.test(String(e))) return "retry";
          throw e;
        }
        if (s === "failed") throw new Error("NaaS の構築に失敗しました");
        return s;
      }, { timeout: 20 * MIN, intervals: [5_000, 10_000] })
      .toBe("running");

    // 名前（compose プロジェクト、Traefik の設定）はぶつからない
    const naasProjects = docker(["ps", "--filter", `label=io.naas.tenant=${sameId}`, "--format", '{{.Label "com.docker.compose.project"}}']).trim().split("\n").filter(Boolean);
    const haasProjects = docker(["ps", "--filter", `label=io.haas.tenant=${sameId}`, "--format", '{{.Label "com.docker.compose.project"}}']).trim().split("\n").filter(Boolean);
    expect(new Set(haasProjects)).toEqual(new Set([`haas-t-${sameId}`]));
    expect(naasProjects.length).toBeGreaterThan(0);
    expect(naasProjects.every((p) => p !== `haas-t-${sameId}`)).toBe(true);
    const dyn = docker(["exec", "platform-dev-traefik-1", "ls", "/dynamic"]);
    expect(dyn).toContain(`haas-tenant-${sameId}.yml`);

    expect((await page.request.get(`${naasBase}/login/`)).status()).toBe(200);
    expect((await page.request.get(`${haasBase}/health`)).status()).toBe(200);

    // NaaS の方を消す → HaaS は残る
    await page.goto(`${USER_URL}/instances/${naasInst}`);
    await confirmDelete(page, sameId);
    await expectFlash(page, "deleting");
    await expect
      .poll(async () => (await page.request.get(`${naasBase}/login/`, { maxRedirects: 0 })).status(), { timeout: 10 * MIN, intervals: [5_000] })
      .toBe(404);
    await expect
      .poll(() => docker(["ps", "-a", "--filter", `label=io.naas.tenant=${sameId}`, "-q"]).trim(), { timeout: 5 * MIN, intervals: [5_000] })
      .toBe("");
    expect((await page.request.get(`${haasBase}/health`)).status()).toBe(200);
    expect(tenantContainers(sameId).length).toBe(1);
    await page.goto(tabURL(haasInst, "users"));
    await expect(page.locator('[data-testid="users"] a.rowlink')).toHaveText("bob");
    expect(docker(["exec", "platform-dev-traefik-1", "ls", "/dynamic"])).toContain(`haas-tenant-${sameId}.yml`);

    // HaaS の方も消す
    await page.goto(`${HAAS_URL}/instances/${haasInst}`);
    await haasConfirmDelete(page, sameId);
    await waitHaasStatus(page, haasInst, "deleted", 5 * MIN);
    // Traefik が設定ファイルの削除を反映するまでは、消えたコンテナへの経路が残って 502 になることがある。
    // 502 は途中の状態として許し、短い間隔で 404 になるまで待つ（それ以外の状態コードは失敗にする）
    const seen = new Set<number>();
    await expect
      .poll(async () => {
        const st = (await page.request.get(`${haasBase}/health`, { maxRedirects: 0 })).status();
        seen.add(st);
        return st;
      }, { timeout: 30_000, intervals: [250, 500, 1_000] })
      .toBe(404);
    expect([...seen].filter((st) => st !== 404 && st !== 502), "途中の状態コード").toEqual([]);
    void ADMIN_URL;
  });
});

// HaaS の隔離：テナントの Headscale に Traefik 越しで届くパス。
// NaaS と HaaS で同じ ID のインスタンスの確かめは flow-b.spec.ts（NetBox の構築を 1 回で済ませるため、流れ B のインスタンスを使う）。
// 実際にインスタンスを構築するので、遅い組（タグ @slow。make e2e-slow）に入る。
import { get as httpGet } from "node:http";
import { haasLogin, signupVerified } from "../helpers/auth";
import { BASE_DOMAIN, TENANT_PORT, newHeadscaleId } from "../helpers/env";
import { MIN, test, expect, approveAsAdmin, docker, haasProvisionerAvailable, haasRequest, waitHaasStatus } from "../helpers/haas";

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

test("テナントの Headscale：/api/v1/* はキーなしで 401、/metrics や /debug は外から見えない", { tag: "@slow" }, async ({ page, haasTrack }) => {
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

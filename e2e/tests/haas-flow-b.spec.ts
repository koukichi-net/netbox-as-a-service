// HaaS の流れ B：申請 → 承認 → 構築 → 稼働 → 構築完了のメール → ユーザー → 事前認証キー → 本物の Tailscale クライアントをつなぐ
// → 端末の名前 → ACL → DNS（再起動）→ 誤った設定の拒否と巻き戻し → 設定ファイルの取り込みと書き出し → API キー → 削除
// haas-provisioner が動いていないときは skip する（E2E_HAAS_PROVISIONER=1 で強制的に流せる）。
// 開発環境は http の 8080 番で、Tailscale のクライアントは Headscale の再起動のあと https の 443 番でしかつなぎ直さないので、
// 再起動のあとは「データと設定が残り、新しいクライアントがつなげる」を確かめる（つなぎ直しは haas-provisioner の結合試験が確かめる）。
import { adminLogin, haasLogin, signupVerified } from "../helpers/auth";
import { ADMIN_URL, HAAS_URL, haasTenantURL, newHeadscaleId, rand } from "../helpers/env";
import { waitForMail } from "../helpers/mailpit";
import { csrfOf, expectFlash, statusBadge } from "../helpers/portal";
import {
  MIN, test, expect, approveAsAdmin, createHsUser, createPreAuthKey, haasConfirmDelete, haasProvisionerAvailable, haasRequest,
  mailFrom, tabURL, tenantContainers, waitHaasStatus, waitNode,
} from "../helpers/haas";
import { shoot } from "../helpers/shots";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");

const policy = `{
  // e2e: alice の端末どうしだけを通す
  "acls": [
    {"action": "accept", "src": ["alice@"], "dst": ["alice@:*"]},
  ],
}
`;

test("HaaS 流れ B：構築して Tailscale のクライアントをつなぎ、設定を変えて削除する", { tag: "@slow" }, async ({ page, browser, haasTrack, tailscale }) => {
  test.setTimeout(40 * MIN);
  const user = await signupVerified(page, "haasb");
  await haasLogin(page, user);
  const headscaleId = newHeadscaleId("hb");
  const base = haasTenantURL(headscaleId);
  const id = await haasRequest(page, headscaleId);
  haasTrack(id, headscaleId);

  await test.step("管理者が /haas/ で承認すると構築中の表示になる", async () => {
    await approveAsAdmin(browser, id);
    await page.goto(`${HAAS_URL}/instances/${id}`);
    await expect(statusBadge(page)).toHaveAttribute("data-status", /^(approved|provisioning|running)$/);
    if ((await statusBadge(page).getAttribute("data-status")) !== "running") {
      await expect(page.locator("body")).toHaveAttribute("data-poll-url", `/instances/${id}/status`);
      await shoot(page, "haas-provisioning");
    }
  });

  await test.step("稼働中になり、ログインサーバーの URL とつなぎ方が出る", async () => {
    await waitHaasStatus(page, id, "running", 5 * MIN);
    await expect(page.getByTestId("login-server")).toHaveText(base);
    await expect(page.getByTestId("connect-command")).toContainText(`--login-server ${base}`);
    // 稼働中はタブが全部開ける
    for (const t of ["users", "nodes", "keys", "acl", "dns", "oidc", "apikeys", "config"]) {
      await expect(page.locator(`[data-testid="tabs"] a[data-tab="${t}"]`)).toBeVisible();
    }
    await shoot(page, "haas-running");
    expect((await page.request.get(`${base}/health`)).status()).toBe(200);
  });

  await test.step("haas_instance_ready のメールに URL があり、鍵や秘密は書かれていない", async () => {
    const mail = await waitForMail(user.email, "haas_instance_ready", { contains: headscaleId, timeout: 2 * MIN });
    expect(mail.text).toContain(base);
    expect(await mailFrom(mail.id)).toBe("Headscale as a Service <haas-admin@iikanzi.com>");
    expect(mail.text).not.toMatch(/hskey-/i);
    expect(mail.text).not.toMatch(/パスワード|password|api[_ ]?key/i);
    // 32 文字以上の英数字の並び（鍵らしいもの）が無い
    expect(mail.text).not.toMatch(/[A-Za-z0-9_-]{32,}/);
  });

  await test.step("有効期限が出て、構築の直後は延長できない（偽造した POST も断られる）", async () => {
    await page.goto(`${HAAS_URL}/instances/${id}`);
    await expect(page.getByTestId("expiry")).toBeVisible();
    await expect(page.getByTestId("extend")).toBeDisabled();
    const csrf = await csrfOf(page);
    const r = await page.request.post(`${HAAS_URL}/instances/${id}/extend`, { form: { csrf }, maxRedirects: 0 });
    expect(r.status()).toBe(303);
    await page.goto(`${HAAS_URL}/instances/${id}`);
    await expectFlash(page, "extend_not_available");
  });

  await test.step("管理者ポータルのインスタンスの画面に、版とイメージが出る", async () => {
    const ctx = await browser.newContext();
    try {
      const admin = await ctx.newPage();
      await adminLogin(admin);
      await admin.goto(`${ADMIN_URL}/haas/instances/${id}`);
      await expect(statusBadge(admin)).toHaveAttribute("data-status", "running");
      await expect(admin.getByTestId("headscale-image")).toContainText("ghcr.io/juanfont/headscale:0.29.8@sha256:");
      await shoot(admin, "admin-haas-instance-running");
      await admin.goto(`${ADMIN_URL}/haas/instances`);
      await expect(admin.locator(`a[href="/haas/instances/${id}"]`).first()).toBeVisible();
      await shoot(admin, "admin-haas-instances");
      await admin.goto(`${ADMIN_URL}/haas/jobs`);
      await shoot(admin, "admin-haas-jobs");
    } finally {
      await ctx.close();
    }
  });

  await test.step("ユーザー：空のときは案内が出て、作ると一覧に出る", async () => {
    await page.goto(tabURL(id, "users"));
    await expect(page.getByTestId("users-empty")).toBeVisible();
    await shoot(page, "haas-users-empty");
    // 規則に合わない名前は断られる
    await page.locator("#name").fill("Alice!");
    await page.locator(`form[action="/instances/${id}/users"] button[type="submit"]`).click();
    await expect(page.locator("#name-error")).toBeVisible();
    await createHsUser(page, id, "alice", { displayName: "Alice", email: "alice@example.com" });
    await expect(page.locator('[data-testid="users"] a.rowlink', { hasText: "alice" })).toBeVisible();
    await shoot(page, "haas-users");
  });

  let key = "";
  await test.step("事前認証キー：作った直後だけ見え、読み直すと消える", async () => {
    key = await createPreAuthKey(page, id, { user: "alice", reusable: false });
    expect(key.length).toBeGreaterThan(20);
    await expect(page.getByTestId("created-command")).toContainText(`--login-server ${base}`);
    await expect(page.locator("body")).toHaveAttribute("data-replace-url", `/instances/${id}/keys`);
    await shoot(page, "haas-keys-created");
    await page.reload();
    await expect(page).toHaveURL(tabURL(id, "keys"));
    await expect(page.getByTestId("created-key")).toHaveCount(0);
    expect(await page.content()).not.toContain(key);
    await expect(page.locator('[data-testid="keys"] tbody tr')).toHaveCount(1);
    await shoot(page, "haas-keys");
  });

  const client1 = `e2e-c1-${rand(4)}`;
  await test.step("本物の Tailscale クライアントをそのキーでつなぐと、端末のタブにオンラインで出る", async () => {
    await page.goto(tabURL(id, "nodes"));
    await expect(page.getByTestId("nodes-empty")).toBeVisible();
    const ts = tailscale(headscaleId, client1);
    ts.start(key);
    try {
      await expect.poll(() => ts.status()?.backend ?? "", { timeout: 2 * MIN, intervals: [2_000] }).toBe("Running");
    } catch (e) {
      throw new Error(`Tailscale のクライアントがつながりません:\n${ts.logs()}\n${e}`);
    }
    expect(ts.status()?.magicDNSSuffix).toBe(`${headscaleId}.tailnet.internal`);
    await waitNode(page, id, client1, true);
    const row = page.locator(`[data-testid="nodes"] tr[data-node="${client1}"]`);
    await expect(row).toContainText("alice");
    await expect(row).toContainText(/100\.64\.\d+\.\d+/);
    await shoot(page, "haas-nodes");
  });

  const renamed = `e2e-renamed-${rand(4)}`;
  await test.step("端末の名前を変える", async () => {
    await page.locator(`[data-testid="nodes"] tr[data-node="${client1}"] a.rowlink`).click();
    await expect(page.getByTestId("node-name")).toHaveText(client1);
    await shoot(page, "haas-node");
    await page.locator("#new_name").fill(renamed);
    await page.locator('form[action$="/rename"] button[type="submit"]').click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_renamed");
    await expect(page.getByTestId("node-name")).toHaveText(renamed);
    await page.goto(tabURL(id, "nodes"));
    await expect(page.locator(`[data-testid="nodes"] tr[data-node="${renamed}"]`)).toBeVisible();
  });

  await test.step("ACL：最初は全許可の注意が出る。空や全許可に落ちるものは断られ、確かめてから保存できる", async () => {
    await page.goto(tabURL(id, "acl"));
    await expect(page.getByTestId("acl-empty")).toBeVisible();
    await shoot(page, "haas-acl-empty");
    const submit = async (text: string, action: "check" | "save") => {
      await page.locator("#policy").fill(text);
      await page.locator(`form[action="/instances/${id}/acl"] button[value="${action}"]`).click();
      await page.waitForLoadState("domcontentloaded");
    };
    for (const bad of ["   ", "{}", '{"hosts": {"x": "100.64.0.1/32"}}', '{"acls": ['] as const) {
      await submit(bad, "save");
      await expect(page.locator("#policy-error, [data-testid='form-message']").first()).toBeVisible();
      await expect(page.getByTestId("acl-empty")).toBeVisible(); // 保存されていない
    }
    await shoot(page, "haas-acl-error");
    await submit(policy, "check");
    await expect(page.getByTestId("acl-checked")).toBeVisible();
    await expect(page.getByTestId("acl-empty")).toBeVisible(); // 確かめただけでは保存しない
    await submit(policy, "save");
    await expectFlash(page, "hs_acl_saved");
    await expect(page.getByTestId("acl-empty")).toHaveCount(0);
    await expect(page.locator("#policy")).toHaveValue(/e2e: alice の端末どうしだけを通す/);
    await shoot(page, "haas-acl");
    // 保存したあとに誤ったものを送っても、保存済みのポリシーは変わらない
    await submit("{}", "save");
    await page.goto(tabURL(id, "acl"));
    await expect(page.locator("#policy")).toHaveValue(/e2e: alice の端末どうしだけを通す/);
  });

  await test.step("DNS：誤ったベースドメインは検査で断られ、再起動しない", async () => {
    for (const bad of ["haas.localhost", `${headscaleId}.haas.localhost`, `sub.${headscaleId}.haas.localhost`]) {
      await page.goto(tabURL(id, "dns"));
      await page.locator("#base_domain").fill(bad);
      await page.locator(`form[action="/instances/${id}/dns"] button[type="submit"]`).click();
      await page.waitForLoadState("domcontentloaded");
      await expect(page.locator("#base_domain-error")).toBeVisible();
    }
    await shoot(page, "haas-dns-error");
    await page.goto(`${HAAS_URL}/instances/${id}`);
    await expect(statusBadge(page)).toHaveAttribute("data-status", "running");
  });

  await test.step("DNS を変えて保存すると再起動し、稼働中に戻る。ユーザー、端末、ACL が残る", async () => {
    await page.goto(tabURL(id, "dns"));
    await shoot(page, "haas-dns");
    await page.locator("#base_domain").fill("office.tailnet.internal");
    await page.locator("#nameservers").fill("9.9.9.9\n1.1.1.1");
    await page.locator("#extra_records").fill("nas.office.tailnet.internal A 100.64.0.50");
    await page.locator(`form[action="/instances/${id}/dns"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_settings_updated");
    await expect(statusBadge(page)).toHaveAttribute("data-status", /^(updating|running)$/);
    if ((await statusBadge(page).getAttribute("data-status")) === "updating") {
      await expect(page.getByTestId("updating")).toBeVisible();
      await shoot(page, "haas-updating");
      // 反映中はタブが開けない
      expect((await page.request.get(tabURL(id, "users"), { maxRedirects: 0 })).status()).not.toBe(200);
    }
    await waitHaasStatus(page, id, "running", 5 * MIN);
    await page.goto(tabURL(id, "dns"));
    await expect(page.locator("#base_domain")).toHaveValue("office.tailnet.internal");
    await expect(page.locator("#extra_records")).toHaveValue(/nas\.office\.tailnet\.internal A 100\.64\.0\.50/);
    await page.goto(tabURL(id, "users"));
    await expect(page.locator('[data-testid="users"] a.rowlink', { hasText: "alice" })).toBeVisible();
    await page.goto(tabURL(id, "nodes"));
    await expect(page.locator(`[data-testid="nodes"] tr[data-node="${renamed}"]`)).toBeVisible();
    await page.goto(tabURL(id, "acl"));
    await expect(page.locator("#policy")).toHaveValue(/e2e: alice の端末どうしだけを通す/);
  });

  await test.step("再起動のあとも新しいクライアントがつながり、新しいベースドメインを受け取る", async () => {
    const key2 = await createPreAuthKey(page, id, { user: "alice" });
    const client2 = `e2e-c2-${rand(4)}`;
    const ts2 = tailscale(headscaleId, client2);
    ts2.start(key2);
    try {
      await expect.poll(() => ts2.status()?.backend ?? "", { timeout: 2 * MIN, intervals: [2_000] }).toBe("Running");
    } catch (e) {
      throw new Error(`再起動のあとに Tailscale のクライアントがつながりません:\n${ts2.logs()}\n${e}`);
    }
    expect(ts2.status()?.magicDNSSuffix).toBe("office.tailnet.internal");
    await waitNode(page, id, client2, true);
  });

  const secret = `e2e-secret-${rand(12)}`;
  await test.step("OIDC：届く発行元を保存すると再起動して稼働中に戻り、シークレットは画面に出ない", async () => {
    await page.goto(tabURL(id, "oidc"));
    await expect(page.getByTestId("redirect-uri")).toHaveText(`${base}/oidc/callback`);
    await expect(page.getByTestId("secret-state")).toContainText("まだ設定していません");
    await shoot(page, "haas-oidc");
    // http の発行元はポータルで断る
    await page.locator('input[name="enabled"]').check();
    await page.locator("#issuer").fill("http://accounts.google.com");
    await page.locator("#client_id").fill("e2e-client.apps.googleusercontent.com");
    await page.locator("#client_secret").fill(secret);
    await page.locator(`form[action="/instances/${id}/oidc"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    await expect(page.locator("#issuer-error")).toBeVisible();
    expect(await page.content()).not.toContain(secret);
    // Headscale は起動のときに発行元の discovery を読むだけ（クライアントシークレットは送らない）
    await page.locator('input[name="enabled"]').check();
    await page.locator("#issuer").fill("https://accounts.google.com");
    await page.locator("#client_id").fill("e2e-client.apps.googleusercontent.com");
    await page.locator("#client_secret").fill(secret);
    await page.locator(`form[action="/instances/${id}/oidc"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_settings_updated");
    await waitHaasStatus(page, id, "running", 5 * MIN);
    await expect(page.getByTestId("rolled-back")).toHaveCount(0);
    await page.goto(tabURL(id, "oidc"));
    await expect(page.locator('input[name="enabled"]')).toBeChecked();
    await expect(page.locator("#issuer")).toHaveValue("https://accounts.google.com");
    await expect(page.getByTestId("secret-state")).toContainText("設定済みです");
    expect(await page.content()).not.toContain(secret);
  });

  await test.step("OIDC：届かない発行元を保存すると Headscale が起動できず、元の設定に戻る", async () => {
    await page.goto(tabURL(id, "oidc"));
    await page.locator("#issuer").fill("https://oidc.e2e.invalid");
    await page.locator(`form[action="/instances/${id}/oidc"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_settings_updated");
    await waitHaasStatus(page, id, "running", 8 * MIN);
    await expect(page.getByTestId("rolled-back")).toBeVisible();
    await shoot(page, "haas-rolled-back");
    await page.goto(tabURL(id, "oidc"));
    await expect(page.locator("#issuer")).toHaveValue("https://accounts.google.com");
    await page.goto(tabURL(id, "users"));
    await expect(page.locator('[data-testid="users"] a.rowlink', { hasText: "alice" })).toBeVisible();
    expect((await page.request.get(`${base}/health`)).status()).toBe(200);
  });

  await test.step("設定ファイルの書き出し：固定の値も実際の値で入り、シークレットは伏せてある", async () => {
    await page.goto(tabURL(id, "config"));
    const exp = page.getByTestId("config-export");
    await expect(exp).toContainText(`server_url: ${base}`);
    await expect(exp).toContainText("base_domain: office.tailnet.internal");
    await expect(exp).toContainText("listen_addr: 0.0.0.0:8080");
    await expect(exp).toContainText("********");
    expect(await exp.textContent()).not.toContain(secret);
    const dl = await page.request.get(tabURL(id, "config.yaml"));
    expect(dl.status()).toBe(200);
    expect(dl.headers()["content-type"]).toMatch(/yaml/);
    expect(dl.headers()["content-disposition"] ?? "").toMatch(/attachment/);
    const body = await dl.text();
    expect(body).toContain("base_domain: office.tailnet.internal");
    expect(body).not.toContain(secret);
    await shoot(page, "haas-config");
  });

  await test.step("設定ファイルの取り込み：固定のキー、シークレット、知らないキーが理由つきで並び、保存すると反映される", async () => {
    const yaml = [
      "server_url: https://evil.example.com",
      "listen_addr: 0.0.0.0:443",
      "tls_cert_path: /etc/passwd",
      "policy:",
      "  path: /etc/headscale/acl.hujson",
      "dns:",
      "  magic_dns: true",
      "  base_domain: imported.tailnet.internal",
      "  nameservers:",
      "    global:",
      "      - 8.8.8.8",
      "oidc:",
      "  issuer: https://accounts.google.com",
      "  client_id: e2e-client.apps.googleusercontent.com",
      "  client_secret: imported-secret-value",
      "e2e_unknown_key: 1",
      "",
    ].join("\n");
    await page.goto(tabURL(id, "config"));
    await page.locator("#config_yaml").fill(yaml);
    await page.locator(`form[action="/instances/${id}/config/import"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    const preview = page.getByTestId("import-preview");
    await expect(preview).toBeVisible();
    await expect(preview.locator('tr[data-path="dns.base_domain"]')).toContainText("imported.tailnet.internal");
    const reason = (key: string) => page.locator(`[data-testid="ignored"] li`, { has: page.locator(".mono", { hasText: new RegExp(`^${key.replace(/\./g, "\\.")}$`) }) });
    await expect(reason("server_url")).toHaveAttribute("data-reason", "fixed");
    await expect(reason("listen_addr")).toHaveAttribute("data-reason", "fixed");
    await expect(reason("tls_cert_path")).toHaveAttribute("data-reason", "fixed");
    // policy の節はまとめて 1 行（policy.mode を database に固定している）
    await expect(reason("policy")).toHaveAttribute("data-reason", "fixed");
    await expect(reason("oidc.client_secret")).toHaveAttribute("data-reason", "secret");
    await expect(reason("e2e_unknown_key")).toHaveAttribute("data-reason", "unknown");
    await expect(page.getByTestId("secret-note")).toBeVisible();
    // 貼った本文は利用者自身の入力として入力欄（と保存用の hidden）に戻るが、取り込む項目の表には出ない
    expect(await preview.textContent()).not.toContain("imported-secret-value");
    await shoot(page, "haas-config-import");
    await page.getByTestId("config-save").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_settings_updated");
    await waitHaasStatus(page, id, "running", 5 * MIN);
    await expect(page.getByTestId("rolled-back")).toHaveCount(0);
    await page.goto(tabURL(id, "config"));
    await expect(page.getByTestId("config-export")).toContainText("base_domain: imported.tailnet.internal");
    await expect(page.getByTestId("config-export")).toContainText("8.8.8.8");
    await expect(page.getByTestId("config-export")).toContainText(`server_url: ${base}`);
    // OIDC は無効の状態で取り込まれる。取り込みはシークレットを変えない（前の値が残る）
    await page.goto(tabURL(id, "oidc"));
    await expect(page.locator('input[name="enabled"]')).not.toBeChecked();
    await expect(page.locator("#issuer")).toHaveValue("https://accounts.google.com");
    await expect(page.getByTestId("secret-state")).toContainText("設定済みです");
    await page.goto(tabURL(id, "config"));
    expect(await page.getByTestId("config-export").textContent()).not.toContain("imported-secret-value");
  });

  let apiKey = "";
  let operator = "";
  await test.step("API キー：作ったキーでテナントの /api/v1/user を直接呼べる。運営用のキーは一覧に出ず、操作もできない", async () => {
    await page.goto(tabURL(id, "apikeys"));
    await page.locator(`form[action="/instances/${id}/apikeys"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    await expect(page.getByTestId("created-key")).toBeVisible();
    apiKey = (await page.locator("#created-key").textContent())?.trim() ?? "";
    expect(apiKey.length).toBeGreaterThan(20);
    await shoot(page, "haas-apikeys-created");
    await page.reload();
    await expect(page.getByTestId("created-key")).toHaveCount(0);
    expect(await page.content()).not.toContain(apiKey);
    await expect(page.locator('[data-testid="apikeys"] tbody tr')).toHaveCount(1);
    await shoot(page, "haas-apikeys");

    const headers = { Authorization: `Bearer ${apiKey}` };
    const users = await page.request.get(`${base}/api/v1/user`, { headers });
    expect(users.status()).toBe(200);
    expect(JSON.stringify(await users.json())).toContain('"alice"');
    // Headscale 自身の一覧には、運営用のキーと利用者のキーの 2 つがある
    const all = await page.request.get(`${base}/api/v1/apikey`, { headers });
    expect(all.status()).toBe(200);
    const prefixes = ((await all.json()) as { apiKeys?: { prefix: string }[] }).apiKeys?.map((k) => k.prefix) ?? [];
    expect(prefixes.length).toBe(2);
    // Headscale 0.29 の一覧の接頭辞は "hskey-api-<12 文字>-***"。ポータルの経路は 12 文字の部分を使う
    const short = (p: string) => p.replace(/^hskey-api-/, "").replace(/-\*\*\*$/, "");
    const listed = ((await page.locator('[data-testid="apikeys"] a.rowlink').getAttribute("href")) ?? "").split("/").pop() ?? "";
    const mine = prefixes.find((p) => short(p) === listed);
    expect(mine, `一覧の ${listed} が Headscale の一覧（${prefixes.join(", ")}）にある`).toBeTruthy();
    operator = short(prefixes.find((p) => p !== mine)!);
    expect(await page.content()).not.toContain(operator);
    expect((await page.goto(tabURL(id, `apikeys/${operator}`)))?.status()).toBe(404);
    await page.goto(tabURL(id, "apikeys"));
    const csrf = await csrfOf(page);
    for (const action of ["expire", "delete"]) {
      const r = await page.request.post(tabURL(id, `apikeys/${operator}/${action}`), { form: { csrf }, maxRedirects: 0 });
      expect(r.status(), `運営用のキーの ${action}`).toBe(404);
    }
    // 運営用のキーは使えるまま（ポータルのタブが開ける）
    await page.goto(tabURL(id, "users"));
    await expect(page.locator('[data-testid="users"] a.rowlink', { hasText: "alice" })).toBeVisible();
  });

  await test.step("接続を直す：運営用のキーを利用者が失効させると案内が出て、作り直すと操作できるようになる", async () => {
    // 利用者の API キーは Headscale の全権を持つので、運営用のキーも失効させられる（docs/haas-design.md 9 章）
    const r = await page.request.post(`${base}/api/v1/apikey/expire`, {
      headers: { Authorization: `Bearer ${apiKey}` }, data: { prefix: operator },
    });
    expect(r.status(), await r.text()).toBe(200);
    // haas-control は権限の確認を 30 秒まで覚えるが、Headscale の 401 はそのたびに返る
    await expect
      .poll(async () => {
        await page.goto(tabURL(id, "users"));
        return page.getByTestId("operator-key-rejected").count();
      }, { timeout: MIN, intervals: [2_000, 5_000] })
      .toBe(1);
    await shoot(page, "haas-operator-key-rejected");
    await page.getByTestId("operator-key-rejected").locator("summary").click();
    await page.getByTestId("repair").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_repair_requested");
    await expect(statusBadge(page)).toHaveAttribute("data-status", /^(updating|running)$/);
    await waitHaasStatus(page, id, "running", 5 * MIN);
    await page.goto(tabURL(id, "users"));
    await expect(page.getByTestId("operator-key-rejected")).toHaveCount(0);
    await expect(page.locator('[data-testid="users"] a.rowlink', { hasText: "alice" })).toBeVisible();
    // 作り直したあとも、利用者の API キーは使える。運営用のキーは新しいものに替わり、一覧には出ない
    const all = await page.request.get(`${base}/api/v1/apikey`, { headers: { Authorization: `Bearer ${apiKey}` } });
    expect(all.status()).toBe(200);
    await page.goto(tabURL(id, "apikeys"));
    // 失効させられた古い運営用のキーも、利用者の一覧には出ない（運営用のキーは一覧に出さない。docs/haas-design.md 5.2）。
    // 失敗しても削除の確認は続ける（soft）
    await expect.soft(page.locator('[data-testid="apikeys"] tbody tr'), "古い運営用のキーが一覧に出ている").toHaveCount(1);
    await shoot(page, "haas-apikeys-after-repair");
  });

  await test.step("削除すると URL が 404 になり、コンテナが消え、削除のメールが届く", async () => {
    await page.goto(`${HAAS_URL}/instances/${id}`);
    await haasConfirmDelete(page, headscaleId);
    await expectFlash(page, "deleting");
    await waitHaasStatus(page, id, "deleted", 5 * MIN);
    await expect
      .poll(async () => (await page.request.get(`${base}/health`, { maxRedirects: 0 })).status(), { timeout: 2 * MIN })
      .toBe(404);
    expect(tenantContainers(headscaleId)).toEqual([]);
    const mail = await waitForMail(user.email, "haas_instance_deleted", { contains: headscaleId, timeout: 2 * MIN });
    expect(await mailFrom(mail.id)).toBe("Headscale as a Service <haas-admin@iikanzi.com>");
  });
});

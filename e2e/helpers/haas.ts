// HaaS（Headscale as a Service。docs/haas-design.md）の画面操作と、試験用の Tailscale クライアント。
// 要素は id・name・data 属性で特定し、画面の文言には頼らない（NaaS の helpers/portal.ts と同じ方針）。
import { expect, type Browser, type Page } from "@playwright/test";
import { test as base } from "./fixtures";
import { execFileSync } from "node:child_process";
import { ADMIN_URL, HAAS_BASE_DOMAIN, HAAS_URL, MAILPIT_URL, rand } from "./env";
import { adminLogin } from "./auth";
import { expectFlash, statusBadge } from "./portal";

export const MIN = 60_000;

// ---- docker ----

const dockerEnv = { ...process.env, PATH: `${process.env.PATH}:/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin` };

/** docker を実行して標準出力を返す。引数に秘密（認証キー）を含むことがあるので、失敗しても引数は出さない。 */
export function docker(args: string[], opts: { quiet?: boolean } = {}): string {
  try {
    return execFileSync("docker", args, { encoding: "utf8", env: dockerEnv, stdio: ["ignore", "pipe", "pipe"] });
  } catch (e) {
    if (opts.quiet) return "";
    const err = e as { stderr?: string; status?: number };
    throw new Error(`docker ${args[0]} が失敗しました（終了コード ${err.status}）: ${(err.stderr ?? "").slice(0, 500)}`);
  }
}

// haas-provisioner が動いているか。E2E_HAAS_PROVISIONER=1/0 で強制できる。
export function haasProvisionerAvailable(): boolean {
  if (process.env.E2E_HAAS_PROVISIONER === "1") return true;
  if (process.env.E2E_HAAS_PROVISIONER === "0") return false;
  const project = process.env.E2E_COMPOSE_PROJECT ?? "naas-dev";
  const out = docker(
    ["ps", "-q", "--filter", `label=com.docker.compose.project=${project}`, "--filter", "label=com.docker.compose.service=haas-provisioner", "--filter", "status=running"],
    { quiet: true },
  );
  return out.trim() !== "";
}

/** テナントの Headscale のコンテナ（ラベル io.haas.tenant）の名前の一覧。 */
export function tenantContainers(headscaleId: string): string[] {
  return docker(["ps", "-a", "--filter", `label=io.haas.tenant=${headscaleId}`, "--format", "{{.Names}}"], { quiet: true })
    .split("\n").map((s) => s.trim()).filter(Boolean);
}

// ---- 試験用の Tailscale クライアント ----
// 開発の Headscale の URL は http://<id>.haas.localhost:8080。コンテナの中では *.localhost が自分を指すので、
// socat の中継コンテナ（網 edge で Traefik の 80 番へ）を置き、/etc/hosts でホスト名を 127.0.0.1 にして、
// Tailscale のクライアントはその中継コンテナの網の名前空間に入れる（/etc/hosts も共有される）。

const TS_IMAGE = process.env.E2E_TAILSCALE_IMAGE ?? "tailscale/tailscale:v1.104.7";
const SOCAT_IMAGE = process.env.E2E_SOCAT_IMAGE ?? "alpine/socat:1.8.0.3";
const E2E_LABEL = "io.naas.e2e=haas";

export type TsStatus = { backend: string; hostName: string; dnsName: string; magicDNSSuffix: string; ips: string[] };
export type TsPeer = { HostName?: string; Online?: boolean; PrimaryRoutes?: string[] | null; AllowedIPs?: string[] | null; ExitNodeOption?: boolean; ExitNode?: boolean };
export type TsStatusJSON = { BackendState?: string; Peer?: Record<string, TsPeer> | null; Self?: TsPeer };

export class TailscaleClient {
  readonly proxy: string;
  readonly name: string;
  constructor(readonly headscaleId: string, readonly hostname: string) {
    const tag = `${headscaleId}-${rand(4)}`;
    this.proxy = `e2e-haas-proxy-${tag}`;
    this.name = `e2e-haas-ts-${tag}`;
  }

  /**
   * 中継とクライアントを起動する（認証キーは環境変数で渡し、出力しない）。
   * kernel：ユーザー空間ではなく tun を使う（経路を受け入れたとき、コンテナの網の名前空間の経路表 52 に入る）。
   * 中継のコンテナの網の名前空間の中だけで、開発機の本体の経路は変えない。
   */
  start(authKey: string, opts: { kernel?: boolean } = {}) {
    const host = `${this.headscaleId}.${HAAS_BASE_DOMAIN}`;
    docker([
      "run", "-d", "--rm", "--name", this.proxy, "--label", E2E_LABEL, "--network", "edge", "--add-host", `${host}:127.0.0.1`,
      SOCAT_IMAGE, "TCP-LISTEN:8080,fork,reuseaddr,bind=127.0.0.1", "TCP:traefik:80",
    ]);
    const mode = opts.kernel
      ? ["--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--device", "/dev/net/tun", "-e", "TS_USERSPACE=false"]
      : ["-e", "TS_USERSPACE=true"];
    docker([
      "run", "-d", "--name", this.name, "--label", E2E_LABEL, "--network", `container:${this.proxy}`, ...mode,
      "-e", "TS_STATE_DIR=/var/lib/tailscale", "-e", `TS_AUTHKEY=${authKey}`,
      "-e", `TS_EXTRA_ARGS=--login-server=http://${host}:8080 --hostname=${this.hostname}`,
      TS_IMAGE,
    ]);
  }

  /** クライアントの中で tailscale のコマンドを実行する（引数に秘密を入れないこと）。失敗したら標準エラーつきで例外。 */
  cli(...args: string[]): string {
    return docker(["exec", this.name, "tailscale", ...args]);
  }

  /** クライアントの中でコマンドを実行する（tailscale 以外。ip route など）。 */
  sh(...args: string[]): string {
    return docker(["exec", this.name, ...args], { quiet: true });
  }

  /** tailscale status --json の生の値（Peer の経路などを見る）。 */
  statusJSON(): TsStatusJSON | null {
    const out = docker(["exec", this.name, "tailscale", "status", "--json"], { quiet: true });
    try {
      return out ? (JSON.parse(out) as TsStatusJSON) : null;
    } catch {
      return null;
    }
  }

  /** クライアントを止める（中継は残す）。tailscaled は SIGTERM で制御サーバーとの接続を閉じる。 */
  stop() {
    docker(["stop", "-t", "10", this.name]);
  }

  /** 止めたクライアントをもう一度起動する（状態はコンテナの中に残っているので、同じ端末としてつながる）。 */
  restart() {
    docker(["start", this.name]);
  }

  status(): TsStatus | null {
    const out = docker(["exec", this.name, "tailscale", "status", "--json"], { quiet: true });
    if (!out) return null;
    try {
      const j = JSON.parse(out) as { BackendState?: string; MagicDNSSuffix?: string; Self?: { HostName?: string; DNSName?: string; TailscaleIPs?: string[] } };
      return {
        backend: j.BackendState ?? "", hostName: j.Self?.HostName ?? "", dnsName: j.Self?.DNSName ?? "",
        magicDNSSuffix: j.MagicDNSSuffix ?? "", ips: j.Self?.TailscaleIPs ?? [],
      };
    } catch {
      return null;
    }
  }

  /** クライアントのログ（認証キーの行は落とす）。失敗の調査用。 */
  logs(): string {
    return docker(["logs", "--tail", "40", this.name], { quiet: true })
      .split("\n").filter((l) => !/authkey|hskey/i.test(l)).join("\n");
  }

  remove() {
    docker(["rm", "-f", this.name, this.proxy], { quiet: true });
  }
}

/** 試験で作った Tailscale のコンテナを全部消す（途中で落ちた試験の残りも）。 */
export function removeAllTailscaleClients() {
  const ids = docker(["ps", "-aq", "--filter", `label=${E2E_LABEL}`], { quiet: true }).split("\n").filter(Boolean);
  if (ids.length) docker(["rm", "-f", ...ids], { quiet: true });
}

// ---- フィクスチャ ----

type Tracked = { id: string; headscaleId: string };

// 作った HaaS のインスタンスを試験の終わりに管理者として片付ける。
async function cleanupHaas(browser: Browser, items: Tracked[]) {
  if (items.length === 0) return;
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  try {
    await adminLogin(page);
    for (const it of items) {
      const res = await page.goto(`${ADMIN_URL}/haas/instances/${it.id}`);
      if (!res || res.status() !== 200) continue;
      if ((await page.locator("#confirm").count()) === 0) continue; // 削除済み・処理中
      await page.locator("#confirm").fill(it.headscaleId);
      await page.locator("[data-confirm-button]").click();
      await page.waitForLoadState("domcontentloaded");
    }
  } finally {
    await ctx.close();
  }
}

type HaasFixtures = {
  haasTrack: (id: string, headscaleId: string) => void;
  tailscale: (headscaleId: string, hostname: string) => TailscaleClient;
};

export const test = base.extend<HaasFixtures>({
  haasTrack: async ({ browser }, use) => {
    const items: Tracked[] = [];
    await use((id, headscaleId) => items.push({ id, headscaleId }));
    await cleanupHaas(browser, items);
  },
  tailscale: async ({}, use) => {
    const clients: TailscaleClient[] = [];
    await use((headscaleId, hostname) => {
      const c = new TailscaleClient(headscaleId, hostname);
      clients.push(c);
      return c;
    });
    for (const c of clients) c.remove();
  },
});

export { expect };

// ---- 利用者ポータル ----

/** 申請画面で headscale_id を打ち込み、空き確認の結果（data-state）を待つ。 */
export async function checkHeadscaleId(page: Page, id: string, state: string) {
  if (!page.url().endsWith("/instances/new")) await page.goto(`${HAAS_URL}/instances/new`);
  const input = page.locator("#headscale_id");
  await input.fill("");
  await input.pressSequentially(id);
  await expect(page.locator("#headscale_id-check")).toHaveAttribute("data-state", state);
}

/** 申請する。成功したらインスタンスの ID を返す。 */
export async function haasRequest(page: Page, headscaleId: string, opts: { note?: string; configYaml?: string } = {}): Promise<string> {
  await page.goto(`${HAAS_URL}/instances/new`);
  await page.locator("#headscale_id").fill(headscaleId);
  if (opts.configYaml) await page.locator("#config_yaml").fill(opts.configYaml);
  if (opts.note) await page.locator("#note").fill(opts.note);
  await page.locator('form[action="/instances/new"] button[type="submit"][value="create"]').click();
  await expect(page).toHaveURL(/\/instances\/[0-9A-Z]{26}$/);
  await expectFlash(page, "requested");
  return page.url().split("/").pop()!;
}

/** 申請の送信を試み、応答の状態コードを返す。 */
export async function haasSubmitRequest(page: Page, headscaleId: string): Promise<number> {
  await page.goto(`${HAAS_URL}/instances/new`);
  await page.locator("#headscale_id").fill(headscaleId);
  const [res] = await Promise.all([
    page.waitForResponse((r) => r.url().endsWith("/instances/new") && r.request().method() === "POST"),
    page.locator('form[action="/instances/new"] button[type="submit"][value="create"]').click(),
  ]);
  await page.waitForLoadState("domcontentloaded");
  return res.status();
}

/** 詳細画面を読み直しながら、状態が want になるまで待つ（404 は "deleted"）。 */
export async function waitHaasStatus(page: Page, id: string, want: string, timeout: number) {
  // やり直し（画面の移動がぶつかった、など）が続いたまま時間切れになったときに原因が見えるよう、最後の例外を覚えておく
  let lastRetry = "";
  try {
    await expect
      .poll(
        async () => {
          let s: string | null;
          try {
            const res = await page.goto(`${HAAS_URL}/instances/${id}`);
            if (res?.status() === 404) return "deleted";
            s = await statusBadge(page).getAttribute("data-status", { timeout: 5_000 });
          } catch (e) {
            if (/interrupted by another navigation|net::ERR_ABORTED|Execution context was destroyed|Timeout/.test(String(e))) {
              lastRetry = String(e).split("\n")[0];
              return "retry";
            }
            throw e;
          }
          if (s === "failed" && want !== "failed") throw new Error(`構築・変更に失敗しました（${id}）`);
          return s;
        },
        { timeout, intervals: [2_000, 3_000, 5_000] },
      )
      .toBe(want);
  } catch (e) {
    if (lastRetry && e instanceof Error) e.message += `\n最後にやり直したときの例外: ${lastRetry}`;
    throw e;
  }
}

/** 確認の入力をして取り下げ・削除する（利用者・管理者共通）。 */
export async function haasConfirmDelete(page: Page, headscaleId: string) {
  await page.locator("#confirm").fill(headscaleId);
  await page.locator("[data-confirm-button]").click();
  await page.waitForLoadState("domcontentloaded");
}

export const tabURL = (id: string, tab: string) => `${HAAS_URL}/instances/${id}/${tab}`;

/** ユーザーのタブでユーザーを作る。 */
export async function createHsUser(page: Page, id: string, name: string, opts: { displayName?: string; email?: string } = {}) {
  await page.goto(tabURL(id, "users"));
  await page.locator("#name").fill(name);
  if (opts.displayName) await page.locator("#display_name").fill(opts.displayName);
  if (opts.email) await page.locator("#email").fill(opts.email);
  await page.locator(`form[action="/instances/${id}/users"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expectFlash(page, "hs_user_created");
}

/** 認証キーのタブで事前認証キーを作り、作成の応答の画面に出たキーを返す。 */
export async function createPreAuthKey(page: Page, id: string, opts: { user?: string; reusable?: boolean; ephemeral?: boolean } = {}): Promise<string> {
  await page.goto(tabURL(id, "keys"));
  if (opts.user) await page.locator("#user_id").selectOption({ label: opts.user });
  if (opts.reusable) await page.locator('input[name="reusable"]').check();
  if (opts.ephemeral) await page.locator('input[name="ephemeral"]').check();
  await page.locator(`form[action="/instances/${id}/keys"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expect(page.getByTestId("created-key")).toBeVisible();
  return (await page.locator("#created-key").textContent())?.trim() ?? "";
}

/** 端末のタブを読み直しながら、hostname の端末が state（online / offline / expired）で出るまで待つ。 */
export async function waitNode(page: Page, id: string, name: string, online: boolean, timeout = 2 * MIN) {
  await expect
    .poll(
      async () => {
        await page.goto(tabURL(id, "nodes"));
        const row = page.locator(`[data-testid="nodes"] tr[data-node="${name}"]`);
        if ((await row.count()) === 0) return "absent";
        return (await row.locator(".led-ok").count()) > 0 ? "online" : "offline";
      },
      { timeout, intervals: [2_000, 3_000, 5_000] },
    )
    .toBe(online ? "online" : "offline");
}

// ---- 管理者ポータル（/haas/）----

export async function haasAdminApprove(page: Page, instanceId: string) {
  await page.goto(`${ADMIN_URL}/haas/`);
  await page.locator(`#req-${instanceId} form[action="/haas/instances/${instanceId}/approve"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expectFlash(page, "approved");
}

export async function haasAdminReject(page: Page, instanceId: string, reason: string) {
  await page.goto(`${ADMIN_URL}/haas/`);
  const req = page.locator(`#req-${instanceId}`);
  await req.locator("details.reject summary").click();
  await req.locator(`#reason-${instanceId}`).fill(reason);
  await req.locator(`form[action="/haas/instances/${instanceId}/reject"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expectFlash(page, "rejected");
}

/** 別のブラウザーの文脈で管理者としてログインし、承認する。 */
export async function approveAsAdmin(browser: Browser, instanceId: string) {
  const ctx = await browser.newContext();
  try {
    const admin = await ctx.newPage();
    await adminLogin(admin);
    await haasAdminApprove(admin, instanceId);
  } finally {
    await ctx.close();
  }
}

// ---- Mailpit（HaaS のメールの差出人を確かめる）----

/** メールの From ヘッダー（表示名つき）を返す。 */
export async function mailFrom(id: string): Promise<string> {
  const r = await fetch(`${MAILPIT_URL}/api/v1/message/${id}`);
  if (!r.ok) throw new Error(`mailpit message ${id}: ${r.status}`);
  const m = (await r.json()) as { From?: { Name?: string; Address?: string } };
  return `${m.From?.Name ?? ""} <${m.From?.Address ?? ""}>`;
}

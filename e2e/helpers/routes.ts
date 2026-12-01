// HaaS の経路（サブネットルーターと出口ノード。docs/haas-design.md 6.1）の試験の部品。
// 画面の要素は data-testid・data 属性・フォームの action と hidden の値で特定し、文言には頼らない。
// テナントの Headscale の状態は、利用者が作った API キーで Headscale の REST（/api/v1/node）を直接読んで確かめる。
import { expect, type APIRequestContext, type Browser, type Locator, type Page } from "@playwright/test";
import { haasLogin, signupVerified, type Account } from "./auth";
import { haasTenantURL, newHeadscaleId } from "./env";
import { MIN, approveAsAdmin, createHsUser, createPreAuthKey, haasRequest, tabURL, waitHaasStatus, type TailscaleClient } from "./haas";

export const EXIT_V4 = "0.0.0.0/0";
export const EXIT_V6 = "::/0";

/** Headscale の端末（使う項目だけ）。 */
export type HsNode = {
  id: string;
  name: string;
  givenName?: string;
  online?: boolean;
  approvedRoutes?: string[];
  availableRoutes?: string[];
  subnetRoutes?: string[];
};

/** テナントの Headscale の API を、利用者の API キーで直接呼ぶ（キーは出力しない）。 */
export class HeadscaleAPI {
  constructor(private readonly req: APIRequestContext, private readonly base: string, private readonly key: string) {}

  private get headers() {
    return { Authorization: `Bearer ${this.key}` };
  }

  async nodes(): Promise<HsNode[]> {
    const r = await this.req.get(`${this.base}/api/v1/node`, { headers: this.headers });
    if (r.status() !== 200) throw new Error(`Headscale GET /api/v1/node: ${r.status()}`);
    return ((await r.json()) as { nodes?: HsNode[] }).nodes ?? [];
  }

  async node(name: string): Promise<HsNode> {
    const n = (await this.nodes()).find((x) => x.givenName === name || x.name === name);
    if (!n) throw new Error(`Headscale に端末 ${name} がありません`);
    return n;
  }

  /** approve_routes をそのまま呼ぶ（ポータルを通さない。前提の確かめ用）。状態コードと応答の端末を返す。 */
  async approveRoutes(id: string, routes: string[]): Promise<{ status: number; node?: HsNode; text: string }> {
    const r = await this.req.post(`${this.base}/api/v1/node/${id}/approve_routes`, { headers: this.headers, data: { routes } });
    const text = await r.text();
    let node: HsNode | undefined;
    try {
      node = (JSON.parse(text) as { node?: HsNode }).node;
    } catch {
      /* 本文が JSON でない */
    }
    return { status: r.status(), node, text: text.slice(0, 300) };
  }
}

export const sorted = (xs: string[] | undefined) => [...(xs ?? [])].sort();

// ---- 経路のタブ ----

export const routesTab = (id: string) => tabURL(id, "routes");

/** タブの見出しの承認待ちの件数（無ければ 0）。 */
export async function tabCount(page: Page): Promise<number> {
  const c = page.locator('[data-testid="tabs"] a[data-tab="routes"] [data-testid="tab-count"]');
  if ((await c.count()) === 0) return 0;
  return Number(((await c.textContent()) ?? "").replace(/\D/g, ""));
}

/** サブネットの表の行（経路と端末で特定）。 */
export const subnetRow = (page: Page, route: string, node: string) =>
  page.locator(`[data-testid="route-subnets"] tr[data-route="${route}"][data-node="${node}"]`);

/** 出口ノードの表の行。 */
export const exitRow = (page: Page, node: string) => page.locator(`[data-testid="route-exits"] tr[data-node="${node}"]`);

/** 承認待ちの表の行（端末で特定。経路があればその経路の hidden を持つ行）。 */
export const pendingRows = (page: Page, node: string) => page.locator(`[data-testid="routes-pending"] tbody tr[data-node="${node}"]`);

/** 行の状態（data-state）。 */
export const stateOf = (row: Locator) => row.locator("[data-state]").first().getAttribute("data-state");

/** 行の中の承認・取り消しのボタン（フォームの hidden の op で選ぶ）。 */
export const opButton = (row: Locator, op: "approve" | "unapprove") =>
  row.locator(`form.route-op:has(input[name="op"][value="${op}"]) button[type="submit"]`);

/** 経路のタブを読み直しながら、行の状態が want になるまで待つ。 */
export async function waitRowState(page: Page, id: string, row: () => Locator, want: string, timeout = 60_000) {
  await expect
    .poll(
      async () => {
        await page.goto(routesTab(id));
        const r = row();
        if ((await r.count()) === 0) return "absent";
        return stateOf(r);
      },
      { timeout, intervals: [1_000, 2_000, 3_000] },
    )
    .toBe(want);
}

// ---- 準備 ----

export type RoutesEnv = { user: Account; id: string; headscaleId: string; base: string; authKey: string; hs: HeadscaleAPI };

/**
 * 利用者を作って HaaS のインスタンスを申請し、管理者が承認して稼働させ、ユーザー alice、使い回せる事前認証キー、
 * Headscale を直接読むための API キーを作る。
 */
export async function routesInstance(
  page: Page, browser: Browser, haasTrack: (id: string, headscaleId: string) => void, tag: string,
): Promise<RoutesEnv> {
  const user = await signupVerified(page, tag);
  await haasLogin(page, user);
  const headscaleId = newHeadscaleId(tag.slice(0, 3));
  const id = await haasRequest(page, headscaleId);
  haasTrack(id, headscaleId);
  await approveAsAdmin(browser, id);
  await waitHaasStatus(page, id, "running", 5 * MIN);
  await createHsUser(page, id, "alice");
  const authKey = await createPreAuthKey(page, id, { user: "alice", reusable: true });
  await page.goto(tabURL(id, "apikeys"));
  await page.locator(`form[action="/instances/${id}/apikeys"] button[type="submit"]`).click();
  await page.waitForLoadState("domcontentloaded");
  await expect(page.getByTestId("created-key")).toBeVisible();
  const apiKey = (await page.locator("#created-key").textContent())?.trim() ?? "";
  expect(apiKey.length).toBeGreaterThan(20);
  const base = haasTenantURL(headscaleId);
  return { user, id, headscaleId, base, authKey, hs: new HeadscaleAPI(page.request, base, apiKey) };
}

/** クライアントを並べて起動し、どれもつながるまで待つ。 */
export async function startClients(clients: TailscaleClient[], authKey: string, opts: { kernel?: boolean } = {}) {
  for (const c of clients) c.start(authKey, opts);
  for (const c of clients) {
    try {
      await expect.poll(() => c.status()?.backend ?? "", { timeout: 2 * MIN, intervals: [2_000] }).toBe("Running");
    } catch (e) {
      throw new Error(`Tailscale のクライアント ${c.hostname} がつながりません:\n${c.logs()}\n${e}`);
    }
  }
}

/** Headscale の端末の値が条件を満たすまで待つ（経路の広告や承認が届くまで）。 */
export async function waitHs(hs: HeadscaleAPI, name: string, cond: (n: HsNode) => boolean, what: string, timeout = MIN) {
  await expect.poll(async () => cond(await hs.node(name)), { message: what, timeout, intervals: [500, 1_000, 2_000] }).toBe(true);
}

/** 1 つの経路のフォームを POST する（画面を通さない。権限や入力の試験用）。 */
export async function postRoutes(page: Page, id: string, nid: string, form: Record<string, string | string[]>, csrf?: string) {
  const entries: [string, string][] = [];
  for (const [k, v] of Object.entries(form)) for (const x of Array.isArray(v) ? v : [v]) entries.push([k, x]);
  if (csrf !== undefined) entries.push(["csrf", csrf]);
  return postForm(page, tabURL(id, `nodes/${nid}/routes`), entries);
}

/** 同じ名前を繰り返せるフォームの POST（転送は追わない）。 */
export async function postForm(page: Page, url: string, entries: [string, string][]) {
  return page.request.post(url, {
    headers: { "Content-Type": "application/x-www-form-urlencoded" }, data: new URLSearchParams(entries).toString(), maxRedirects: 0,
  });
}

/** 横にはみ出していないか（ページ全体の幅が表示の幅を超えない）。 */
export async function horizontalOverflow(page: Page): Promise<number> {
  return page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
}

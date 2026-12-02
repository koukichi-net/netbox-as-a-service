// インスタンスの再起動（docs/design.md 5・6・9 章、docs/haas-design.md 3.4・6.1・6.2）の試験の部品。
// コンテナの ID と StartedAt を docker inspect で取り、再起動の前後で比べる。ジョブと履歴の数は MySQL を直接数える。
// 画面の要素は data-testid・data 属性・フォームの action で特定し、文言には頼らない（文言を確かめる試験を除く）。
import { expect, type Page } from "@playwright/test";
import { docker } from "./haas";
import { ADMIN_URL } from "./env";

const project = () => process.env.E2E_COMPOSE_PROJECT ?? "naas-dev";

// ---- コンテナ ----

export type Ctr = { id: string; name: string; project: string; startedAt: string; status: string; e2e: string; created: string };
export type Snapshot = Map<string, Ctr>;

/** いまある全コンテナ（止まっているものを含む）の ID、名前、compose のプロジェクト、StartedAt、状態。 */
export function snapshot(): Snapshot {
  const ids = docker(["ps", "-aq", "--no-trunc"]).split("\n").map((s) => s.trim()).filter(Boolean);
  const out: Snapshot = new Map();
  if (ids.length === 0) return out;
  const fmt = '{{.Id}}|{{.Name}}|{{index .Config.Labels "com.docker.compose.project"}}|{{.State.StartedAt}}|{{.State.Status}}|{{index .Config.Labels "io.naas.e2e"}}|{{.Created}}';
  // 調べるあいだに消えたコンテナがあっても止まらないよう、1 つずつではなくまとめて調べ、失敗したら 1 つずつ
  let text = docker(["inspect", "--format", fmt, ...ids], { quiet: true });
  if (!text) text = ids.map((id) => docker(["inspect", "--format", fmt, id], { quiet: true })).join("");
  for (const line of text.split("\n")) {
    const [id, name, proj, startedAt, status, e2e, created] = line.trim().split("|");
    if (!id) continue;
    out.set(id, { id, name: name.replace(/^\//, ""), project: proj ?? "", startedAt, status, e2e: e2e ?? "", created: created ?? "" });
  }
  return out;
}

export type Diff = {
  /** 両方にあり、StartedAt が変わったもの */
  restarted: { before: Ctr; after: Ctr }[];
  /** 後にだけあるもの・前にだけあるもの */
  added: Ctr[];
  removed: Ctr[];
};

export function diff(before: Snapshot, after: Snapshot): Diff {
  const d: Diff = { restarted: [], added: [], removed: [] };
  for (const [id, b] of before) {
    const a = after.get(id);
    if (!a) d.removed.push(b);
    else if (a.startedAt !== b.startedAt) d.restarted.push({ before: b, after: a });
  }
  for (const [id, a] of after) if (!before.has(id)) d.added.push(a);
  return d;
}

/** compose のプロジェクトのコンテナ（スナップショットから）。 */
export const inProject = (s: Snapshot, proj: string) => [...s.values()].filter((c) => c.project === proj);

/** 表にして注記に残す（名前、ID の先頭 12 桁、前後の StartedAt）。 */
export function describeRestarted(d: Diff): string {
  return d.restarted
    .map((r) => `${r.after.name} ${r.after.id.slice(0, 12)} ${r.before.startedAt} -> ${r.after.startedAt}`)
    .sort()
    .join("\n");
}

/**
 * 再起動の前後で、変わったのが target のプロジェクトのコンテナだけ（ID は同じで StartedAt だけ新しい）であることを確かめる。
 * watched：変わってはいけないプロジェクト（基盤、ほかのテナント）。ここに無いプロジェクト（並んで流れているほかの試験が作ったもの）の
 * 変化は注記に残すだけにする。
 */
export function expectOnlyProjectRestarted(before: Snapshot, after: Snapshot, target: string, watched: Set<string>) {
  const d = diff(before, after);
  const targetBefore = inProject(before, target);
  expect(targetBefore.length, `${target} のコンテナが無い`).toBeGreaterThan(0);
  // target のコンテナは、全部が同じ ID のまま残り、StartedAt が前より新しい。増えも減りもしない
  const targetAfter = inProject(after, target);
  expect(targetAfter.map((c) => c.id).sort(), `${target} のコンテナが作り直された`).toEqual(targetBefore.map((c) => c.id).sort());
  for (const b of targetBefore) {
    const a = after.get(b.id)!;
    expect(Date.parse(a.startedAt), `${b.name} が起動し直されていない（${b.startedAt} -> ${a.startedAt}）`).toBeGreaterThan(Date.parse(b.startedAt));
    expect(a.status, `${b.name} が動いていない`).toBe("running");
  }
  // target 以外で、見張っているプロジェクトのコンテナは何も変わらない
  const bad = [
    ...d.restarted.filter((r) => r.after.project !== target && watched.has(r.after.project)).map((r) => `restarted ${r.after.name}`),
    ...d.added.filter((c) => watched.has(c.project)).map((c) => `added ${c.name}`),
    ...d.removed.filter((c) => watched.has(c.project)).map((c) => `removed ${c.name}`),
  ];
  expect(bad, "再起動したインスタンス以外のコンテナが変わった").toEqual([]);
  return d;
}

/** 見張るプロジェクト：基盤（naas-dev、platform-dev）と、渡したプロジェクト（ほかのテナント）。 */
export function watchedProjects(extra: string[]): Set<string> {
  return new Set([project(), project().replace(/^naas-/, "platform-"), ...extra]);
}

/** 試験の始まりにあったテナントのプロジェクト（naas-t-* と haas-t-*）。
 * provisioner・haas-provisioner の結合試験が作るテナント（naas-t-ptest-*、haas-t-htest-*）は、その試験が変えるので除く。
 * make e2e では並んで流れるほかの試験がテナントを作り、設定を変え、消すので、olderThanMs より前に作られたコンテナだけの
 * プロジェクト（ほかの試験が触らない、前からあるもの）に絞る。 */
export function tenantProjects(s: Snapshot, olderThanMs = 30 * 60_000): string[] {
  const limit = Date.now() - olderThanMs;
  const all = [...s.values()].filter((c) => /^(naas|haas)-t-/.test(c.project) && !/^(naas-t-ptest-|haas-t-htest-)/.test(c.project));
  const fresh = new Set(all.filter((c) => !(Date.parse(c.created) < limit)).map((c) => c.project));
  return [...new Set(all.map((c) => c.project))].filter((p) => !fresh.has(p));
}

// ---- MySQL ----

const safeId = (id: string) => id.replace(/[^0-9A-Z]/g, "");

function mysql(sql: string): string[] {
  const c = docker(["ps", "-q", "--filter", `label=com.docker.compose.project=${project()}`, "--filter", "label=com.docker.compose.service=mysql"]).trim().split("\n")[0];
  if (!c) throw new Error("mysql のコンテナが動いていません");
  const out = docker(["exec", "-i", c, "sh", "-c", `MYSQL_PWD="$(cat /run/secrets/mysql_root_password)" exec mysql -uroot -N -B -e "${sql.replace(/"/g, '\\"')}"`]);
  return out.split("\n").map((l) => l.trim()).filter((l) => l !== "");
}

export type Db = "naas_tenant" | "haas_tenant";

/** インスタンスのジョブ・履歴の数と状態（DB の値）。 */
export function instanceRecord(db: Db, id: string): { status: string; jobs: number; events: number; restarts: number } {
  const i = safeId(id);
  const [status, jobs, events, restarts] = mysql(
    `SELECT (SELECT status FROM ${db}.instances WHERE id='${i}'), (SELECT COUNT(*) FROM ${db}.jobs WHERE instance_id='${i}'), ` +
      `(SELECT COUNT(*) FROM ${db}.instance_events WHERE instance_id='${i}'), (SELECT COUNT(*) FROM ${db}.jobs WHERE instance_id='${i}' AND type='restart')`,
  )[0].split("\t");
  return { status, jobs: Number(jobs), events: Number(events), restarts: Number(restarts) };
}

/** インスタンスの restart のジョブ（新しい順）。started_at・finished_at は DB の値（UTC）。 */
export function restartJobs(db: Db, id: string): { id: string; status: string; createdAt: string; startedAt: string; finishedAt: string; attempts: number }[] {
  return mysql(
    `SELECT id, status, created_at, IFNULL(started_at,''), IFNULL(finished_at,''), attempts FROM ${db}.jobs WHERE instance_id='${safeId(id)}' AND type='restart' ORDER BY created_at DESC, id DESC`,
  ).map((l) => {
    const [jid, status, createdAt, startedAt, finishedAt, attempts] = l.split("\t");
    return { id: jid, status, createdAt, startedAt, finishedAt, attempts: Number(attempts) };
  });
}

/** 履歴の種類（古い順）。 */
export function eventTypes(db: Db, id: string): string[] {
  return mysql(`SELECT type FROM ${db}.instance_events WHERE instance_id='${safeId(id)}' ORDER BY created_at, id`);
}

/** DB の時刻（UTC、'YYYY-MM-DD HH:MM:SS.ffffff'）どうしの差（秒）。 */
export function seconds(from: string, to: string): number {
  const p = (s: string) => Date.parse(s.replace(" ", "T") + "Z");
  return (p(to) - p(from)) / 1000;
}

// ---- 画面 ----

/** 確認の画面を開き、「再起動する」を押す。押したあとの応答の状態コードを返す（転送は追う）。 */
export async function pressRestart(page: Page, detailURL: string): Promise<number> {
  await page.goto(`${detailURL}/restart`);
  await expect(page.getByTestId("restart-confirm")).toBeVisible();
  const [res] = await Promise.all([
    page.waitForResponse((r) => r.url() === `${detailURL}/restart` && r.request().method() === "POST"),
    page.getByTestId("restart").click(),
  ]);
  await page.waitForLoadState("domcontentloaded");
  return res.status();
}

/** いま開いている詳細の画面の状態の表示（バッジの文と、updating の欄の data-job）。updating でなければ null。 */
export async function updatingWording(page: Page): Promise<{ badge: string; job: string; text: string } | null> {
  const badge = page.locator(".inst-head [data-status]");
  if ((await badge.getAttribute("data-status")) !== "updating") return null;
  const sec = page.getByTestId("updating");
  const job = (await sec.count()) ? ((await sec.getAttribute("data-job")) ?? "") : "";
  const text = (await sec.count()) ? (await sec.innerText()).replace(/\s+/g, " ") : "";
  return { badge: (await badge.innerText()).trim(), job, text };
}

/** 再起動の途中の表示：バッジが「再起動の順番待ち」か「再起動中」。利用者の画面なら、欄の data-job が restart で、文に「変更」が出ない。 */
export async function expectRestartWording(page: Page, opts: { section: boolean }) {
  const badge = page.locator(".inst-head [data-status]");
  await expect(badge).toHaveText(/^(再起動の順番待ち|再起動中)$/);
  if (opts.section) {
    const sec = page.getByTestId("updating");
    await expect(sec).toHaveAttribute("data-job", "restart");
    await expect(sec).toContainText("再起動");
    await expect(sec).not.toContainText("変更");
  }
}

/** 設定の変更の途中の表示：バッジが「変更の順番待ち」か「変更中」。利用者の画面なら、欄の data-job が reconfigure。 */
export async function expectReconfigureWording(page: Page, opts: { section: boolean }) {
  const badge = page.locator(".inst-head [data-status]");
  await expect(badge).toHaveText(/^(変更の順番待ち|変更中)$/);
  if (opts.section) await expect(page.getByTestId("updating")).toHaveAttribute("data-job", "reconfigure");
}

/** 詳細の画面を 1 秒ごとに読み直し、updating のあいだに出たバッジの文を、出た順に集める（updating でなくなるか timeout まで）。 */
export async function badgeLabelsWhileUpdating(page: Page, detailURL: string, timeout: number): Promise<string[]> {
  const seen: string[] = [];
  const until = Date.now() + timeout;
  let lastRetry = "";
  let done = false;
  while (Date.now() < until) {
    try {
      await page.goto(detailURL);
      const badge = page.locator(".inst-head [data-status]");
      if ((await badge.getAttribute("data-status", { timeout: 5_000 })) !== "updating") {
        done = true;
        break;
      }
      const label = (await badge.innerText()).trim();
      if (seen[seen.length - 1] !== label) seen.push(label);
    } catch (e) {
      if (!/interrupted by another navigation|net::ERR_ABORTED|Execution context was destroyed|Timeout/.test(String(e))) throw e;
      lastRetry = String(e).split("\n")[0];
    }
    await page.waitForTimeout(1_000);
  }
  // 時間切れで抜けたとき、やり直しが続いていたなら原因を出しておく（集めた文の確かめは呼び出し側がする）
  if (!done && lastRetry) console.warn(`badgeLabelsWhileUpdating: updating のまま時間切れ。最後にやり直したときの例外: ${lastRetry}`);
  return seen;
}

/** フォームの POST（転送を追わない）。 */
export async function postRestart(page: Page, url: string, csrf: string | undefined) {
  return page.request.post(url, { form: csrf === undefined ? {} : { csrf }, maxRedirects: 0 });
}

/** 管理者ポータルのジョブの履歴の先頭（新しい順）のリンク。 */
export async function latestJobLink(page: Page, instancePath: string, base: "/jobs/" | "/haas/jobs/"): Promise<string> {
  await page.goto(`${ADMIN_URL}${instancePath}`);
  await expect(page.getByTestId("job-history")).toBeVisible();
  const links = await page.locator(`[data-testid="job-history"] a[href^="${base}"]`).evaluateAll((els) => els.map((e) => e.getAttribute("href") ?? ""));
  return links[0] ?? "";
}

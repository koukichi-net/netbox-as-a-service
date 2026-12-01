// 構築ジョブのログ（管理者ポータル。docs/job-log-design.md）の画面操作と、秘密が漏れていないことの確かめ。
// 秘密の値は変数に入れたまま照合し、出力しない（失敗の文にも値は入れず、種類の名前だけを出す）。
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { execFileSync } from "node:child_process";
import { expect, test, type Page, type Response } from "@playwright/test";
import { ADMIN_URL } from "./env";

const repoRoot = join(__dirname, "..", "..");
const project = () => process.env.E2E_COMPOSE_PROJECT ?? "naas-dev";
const dockerEnv = { ...process.env, PATH: `${process.env.PATH}:/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin` };

/** docker を実行する。引数や標準入力に秘密を含むことがあるので、失敗しても引数と入力は出さない。 */
function docker(args: string[], input?: string): string {
  try {
    return execFileSync("docker", args, { encoding: "utf8", env: dockerEnv, input, stdio: ["pipe", "pipe", "pipe"] });
  } catch (e) {
    const err = e as { stderr?: string; status?: number };
    throw new Error(`docker ${args[0]} が失敗しました（終了コード ${err.status}）: ${(err.stderr ?? "").slice(0, 300)}`);
  }
}

/** compose のサービスのコンテナ名（開発環境の naas-dev）。 */
export function serviceContainer(service: string): string {
  const out = docker(["ps", "--filter", `label=com.docker.compose.project=${project()}`, "--filter", `label=com.docker.compose.service=${service}`,
    "--filter", "status=running", "--format", "{{.Names}}"]).trim().split("\n")[0];
  if (!out) throw new Error(`${service} のコンテナが動いていません`);
  return out;
}

// ---- 秘密 ----

/** 名前つきの秘密（name は失敗の文に出す種類の名前。value は出さない）。 */
export type Secret = { name: string; value: string };

/** 開発環境の secrets/dev にある運営の秘密（トークン、DB のパスワード、DSN など）。8 文字未満は除く。 */
export function operatorSecrets(): Secret[] {
  const dir = join(repoRoot, "secrets", "dev");
  return readdirSync(dir)
    .map((f) => ({ name: `secrets/dev/${f}`, value: readFileSync(join(dir, f), "utf8").trim() }))
    .filter((s) => s.value.length >= 8);
}

/** コンテナの中のファイルを読む（JSON を解いて返す。中身は出力しない）。 */
function readJSONIn(container: string, path: string): Record<string, unknown> {
  return JSON.parse(docker(["exec", container, "cat", path])) as Record<string, unknown>;
}

/** NaaS のテナントの秘密（provisioner の状態のボリュームの secrets.json と admin.json）。 */
export function naasTenantSecrets(netboxId: string): Secret[] {
  const c = serviceContainer("provisioner");
  const dir = `/var/lib/naas/tenants/${netboxId}`;
  const sec = readJSONIn(c, `${dir}/secrets.json`);
  const out: Secret[] = [];
  for (const [k, v] of Object.entries(sec)) if (typeof v === "string" && v.length >= 8) out.push({ name: `secrets.json:${k}`, value: v });
  const admin = readJSONIn(c, `${dir}/admin.json`);
  if (typeof admin.password === "string" && admin.password.length >= 8) out.push({ name: "admin.json:password", value: admin.password });
  return out;
}

/** HaaS のテナントの運営用の API キー（haas-provisioner の状態のボリュームの api_key.json）。 */
export function haasOperatorKey(headscaleId: string): Secret[] {
  const k = readJSONIn(serviceContainer("haas-provisioner"), `/var/lib/haas/tenants/${headscaleId}/api_key.json`);
  return typeof k.key === "string" ? [{ name: "api_key.json:key", value: k.key }] : [];
}

/** text に入っている秘密の種類の名前を返す（値は返さない）。 */
export function leakedIn(text: string, secrets: Secret[]): string[] {
  return secrets.filter((s) => s.value && text.includes(s.value)).map((s) => s.name);
}

/** MySQL の job_logs を直接調べ、秘密ごとに、それを含む行の数を返す（値は標準入力で 16 進にして渡し、出力しない）。 */
export function jobLogRowsContaining(db: "naas_tenant" | "haas_tenant", all: Secret[]): Record<string, number> {
  const secrets = all.filter((s) => s.value.length >= 4);
  if (secrets.length === 0) return {};
  const hay = "CAST(CONCAT(stage, '\\t', source, '\\t', message) AS BINARY)";
  const sql = secrets
    .map((s) => `SELECT COUNT(*) FROM ${db}.job_logs WHERE INSTR(${hay}, UNHEX('${Buffer.from(s.value, "utf8").toString("hex")}')) > 0;`)
    .join("\n");
  const out = docker(
    ["exec", "-i", serviceContainer("mysql"), "sh", "-c", 'MYSQL_PWD="$(cat /run/secrets/mysql_root_password)" exec mysql -uroot -N -B'],
    sql + "\n",
  );
  const counts = out.trim().split("\n").map((l) => Number(l.trim()));
  if (counts.length !== secrets.length || counts.some((n) => Number.isNaN(n))) throw new Error("job_logs の件数を読めませんでした");
  return Object.fromEntries(secrets.map((s, i) => [s.name, counts[i]]));
}

/** job_logs の行数（全体と、ジョブごと）。 */
export function jobLogCounts(db: "naas_tenant" | "haas_tenant", jobIds: string[]): { total: number; perJob: Record<string, number> } {
  const sql = [`SELECT COUNT(*) FROM ${db}.job_logs;`, ...jobIds.map((id) => `SELECT COUNT(*) FROM ${db}.job_logs WHERE job_id = '${id.replace(/[^0-9A-Z]/g, "")}';`)].join("\n");
  const out = docker(
    ["exec", "-i", serviceContainer("mysql"), "sh", "-c", 'MYSQL_PWD="$(cat /run/secrets/mysql_root_password)" exec mysql -uroot -N -B'],
    sql + "\n",
  ).trim().split("\n").map((l) => Number(l.trim()));
  return { total: out[0], perJob: Object.fromEntries(jobIds.map((id, i) => [id, out[i + 1]])) };
}

/** MySQL に文を流し、出力の行（-N -B。1 列目）を返す。秘密は入れない（ID は英数字だけに絞ってから渡す）。 */
function mysqlLines(sql: string): string[] {
  const out = docker(
    ["exec", "-i", serviceContainer("mysql"), "sh", "-c", 'MYSQL_PWD="$(cat /run/secrets/mysql_root_password)" exec mysql -uroot -N -B'],
    sql + "\n",
  );
  return out.split("\n").map((l) => l.trim()).filter((l) => l !== "");
}

const safeId = (id: string) => id.replace(/[^0-9A-Z]/g, "");

/** そのジョブの job_logs で、同じ source・ts・message（バイト列で比べる）の行が 2 つ以上ある組の数（全体と、container の行だけ）。 */
export function duplicateLogRows(db: "naas_tenant" | "haas_tenant", jobId: string): { all: number; container: number } {
  const q = (extra: string) =>
    `SELECT COUNT(*) FROM (SELECT 1 FROM ${db}.job_logs WHERE job_id = '${safeId(jobId)}'${extra} GROUP BY source, ts, CAST(message AS BINARY) HAVING COUNT(*) > 1) d;`;
  const [all, container] = mysqlLines(q("") + "\n" + q(" AND stream = 'container'")).map(Number);
  return { all, container };
}

/** container の行のうち、本文の先頭に docker の --timestamps の時刻（RFC 3339、小数 6〜9 桁）が残っている行の数。 */
export function timestampedContainerRows(db: "naas_tenant" | "haas_tenant", jobIds: string[]): number {
  const ids = jobIds.map((id) => `'${safeId(id)}'`).join(",");
  const re = "^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}[.][0-9]{6,9}(Z|[+-][0-9]{2}:[0-9]{2})";
  return Number(mysqlLines(`SELECT COUNT(*) FROM ${db}.job_logs WHERE job_id IN (${ids}) AND stream = 'container' AND message REGEXP '${re}';`)[0]);
}

/** そのジョブの container の行の出どころ（サービス名）と行数。 */
export function containerSources(db: "naas_tenant" | "haas_tenant", jobId: string): Record<string, number> {
  const rows = mysqlLines(`SELECT CONCAT(source, '|', COUNT(*)) FROM ${db}.job_logs WHERE job_id = '${safeId(jobId)}' AND stream = 'container' GROUP BY source;`);
  return Object.fromEntries(rows.map((r) => { const i = r.lastIndexOf("|"); return [r.slice(0, i), Number(r.slice(i + 1))]; }));
}

/** そのジョブの job_logs の行の試行の回数ごとの数。 */
export function attemptsInRows(db: "naas_tenant" | "haas_tenant", jobId: string): Record<string, number> {
  const rows = mysqlLines(`SELECT CONCAT(attempt, '|', COUNT(*)) FROM ${db}.job_logs WHERE job_id = '${safeId(jobId)}' GROUP BY attempt;`);
  return Object.fromEntries(rows.map((r) => { const [a, n] = r.split("|"); return [a, Number(n)]; }));
}

// ---- tenant / haas-tenant の API（GET /v1/jobs/{id}/logs）を直接読む ----

export type TenantLogLine = { seq: number; attempt: number; ts: string; stage: string; stream: string; source: string; level: string; message: string };
type TenantLogs = { job: { id: string; status: string; attempts: number }; lines: TenantLogLine[]; next_after: number; more: boolean };

const tenantOf = (svc: "naas" | "haas") =>
  svc === "naas"
    ? { url: "http://tenant:8080", via: "provisioner", admin: "admin_portal_api_token", user: "user_portal_api_token" }
    : { url: "http://haas-tenant:8080", via: "haas-provisioner", admin: "haas_admin_portal_api_token", user: "haas_user_portal_api_token" };

/** provisioner のコンテナの中の wget で tenant に GET を送る（トークンは標準入力で渡し、出力しない）。状態コードと本文を返す。 */
function tenantGet(svc: "naas" | "haas", path: string, token: "admin" | "user"): { status: number; body: string } {
  const t = tenantOf(svc);
  const tok = readFileSync(join(repoRoot, "secrets", "dev", t[token]), "utf8").trim();
  const script = 'read -r t; h=$(mktemp); out=$(wget -q -S -O - --header "Authorization: Bearer $t" "$1" 2>"$h"); ' +
    'grep -m1 "HTTP/" "$h"; rm -f "$h"; printf "%s" "$out"';
  const out = docker(["exec", "-i", serviceContainer(t.via), "sh", "-c", script, "sh", `${t.url}${path}`], tok + "\n");
  const nl = out.indexOf("\n");
  const head = nl < 0 ? out : out.slice(0, nl);
  const m = head.match(/HTTP\/1\.[01] (\d{3})/);
  if (!m) throw new Error("tenant の応答の状態コードを読めませんでした");
  return { status: Number(m[1]), body: nl < 0 ? "" : out.slice(nl + 1) };
}

/** GET /v1/jobs/{id}/logs を最初から全部読む（limit=1000）。応答の本文（JSON の文字列）をつなげたものと、行を返す。 */
export function tenantJobLogs(svc: "naas" | "haas", jobId: string): { raw: string; lines: TenantLogLine[]; job: TenantLogs["job"] } {
  let after = 0;
  let raw = "";
  const lines: TenantLogLine[] = [];
  let job!: TenantLogs["job"];
  for (let i = 0; i < 30; i++) {
    const r = tenantGet(svc, `/v1/jobs/${safeId(jobId)}/logs?after=${after}&limit=1000`, "admin");
    if (r.status !== 200) throw new Error(`GET /v1/jobs/{id}/logs が ${r.status} を返しました`);
    raw += r.body + "\n";
    const j = JSON.parse(r.body) as TenantLogs;
    job = j.job;
    lines.push(...j.lines);
    if (!j.more) break;
    after = j.next_after;
  }
  return { raw, lines, job };
}

/** GET /v1/jobs/{id}/logs の状態コード（利用者ポータルのトークンでは 403 のはず）。 */
export function tenantJobLogsStatus(svc: "naas" | "haas", jobId: string, token: "admin" | "user"): number {
  return tenantGet(svc, `/v1/jobs/${safeId(jobId)}/logs?limit=1`, token).status;
}

/** tenant の JSON が <、>、& をエスケープしていないこと（< などが無い）と、各行に attempt があることを確かめる。 */
export function expectTenantJSONShape(t: { raw: string; lines: TenantLogLine[] }, attempt?: number) {
  expect(t.raw, "tenant の JSON に \\u003c などのエスケープがある").not.toMatch(/\\u003[ce]|\\u0026/);
  const bad = t.lines.filter((l) => !Number.isInteger(l.attempt) || l.attempt < 1 || (attempt !== undefined && l.attempt !== attempt));
  expect(bad.length, "attempt の無い（か、違う）行がある").toBe(0);
  // JSON の文字列に、行の本文の < と & がそのまま入っている（あれば）
  const special = t.lines.filter((l) => /[<>&]/.test(l.message));
  for (const l of special.slice(0, 20)) expect(t.raw).toContain(JSON.stringify(l.message).slice(1, -1));
  return special.length;
}

/** 失敗したときのログの末尾（step の行「… のログの末尾（エラー文に付けたもの）」の直後に続く container の行）かどうかを、行ごとに返す。 */
export function tailFlags(lines: TenantLogLine[]): boolean[] {
  let inTail = false;
  return lines.map((l) => {
    if (l.stream !== "container") {
      inTail = l.message.endsWith("のログの末尾（エラー文に付けたもの）");
      return false;
    }
    return inTail;
  });
}

/** 同じ source・ts・本文の行が 2 つ以上ある組（tenant の JSON の行から数える）。末尾の行とそれ以外に分け、組の例（seq）も返す。 */
export function duplicateGroups(lines: TenantLogLine[]): { followed: number[][]; tail: number[][]; mixed: number[][] } {
  const tail = tailFlags(lines);
  const groups = new Map<string, number[]>();
  lines.forEach((l, i) => {
    const k = `${l.source}\u0000${l.ts}\u0000${l.message}`;
    groups.set(k, [...(groups.get(k) ?? []), i]);
  });
  const out = { followed: [] as number[][], tail: [] as number[][], mixed: [] as number[][] };
  for (const idx of groups.values()) {
    if (idx.length < 2) continue;
    const seqs = idx.map((i) => lines[i].seq);
    if (idx.every((i) => tail[i])) out.tail.push(seqs);
    else if (idx.every((i) => !tail[i])) out.followed.push(seqs);
    else out.mixed.push(seqs);
  }
  return out;
}

// ---- インスタンスの詳細 ----

/** インスタンスの詳細で、前に無かったジョブのリンクが出るまで待つ。 */
export async function newJobLink(page: Page, instancePath: string, base: "/jobs/" | "/haas/jobs/", before: string[]): Promise<string> {
  let link = "";
  await expect
    .poll(async () => {
      const res = await page.goto(`${ADMIN_URL}${instancePath}`);
      if (res?.status() !== 200) return "";
      const now = await page.locator(`[data-testid="job-history"] a[href^="${base}"]`).evaluateAll((els) => els.map((e) => e.getAttribute("href") ?? ""));
      link = now.find((h) => !before.includes(h)) ?? "";
      return link;
    }, { timeout: 60_000, intervals: [1_000] })
    .not.toBe("");
  return link;
}

// ---- 試行の回数の表示 ----

export const attemptsField = (page: Page) => page.locator('[data-job-field="attempts"]');

/** 画面を読み直していないことを確かめる印を置く。 */
export async function markPage(page: Page) {
  await page.evaluate(() => { (window as unknown as { __e2eOpen?: number }).__e2eOpen = 1; });
}
export async function stillSamePage(page: Page): Promise<boolean> {
  return page.evaluate(() => (window as unknown as { __e2eOpen?: number }).__e2eOpen === 1);
}

// ---- 追うプロセス ----

/** provisioner のコンテナの中で、そのテナントの docker compose logs --follow が動いている数。 */
export function followProcesses(service: "provisioner" | "haas-provisioner", composeProject: string): number {
  return docker(["top", serviceContainer(service)])
    .split("\n")
    .filter((l) => l.includes("logs") && l.includes("--follow") && l.includes(composeProject)).length;
}

// ---- 管理者ポータルの画面 ----

/** インスタンスの詳細の画面（NaaS は /instances/{id}、HaaS は /haas/instances/{id}）で、ジョブのログの画面へのリンクを返す。 */
export async function jobLinks(page: Page, instancePath: string, base: "/jobs/" | "/haas/jobs/"): Promise<string[]> {
  await page.goto(`${ADMIN_URL}${instancePath}`);
  await expect(page.getByTestId("job-history")).toBeVisible();
  return page.locator(`[data-testid="job-history"] a[href^="${base}"]`).evaluateAll((els) => els.map((e) => e.getAttribute("href") ?? ""));
}

/** ログの画面の行（画面に描かれた文字）。 */
export type ShownLine = { time: string; stage: string; source: string; message: string; container: boolean; kind: string; visible: boolean };

export async function shownLines(page: Page): Promise<ShownLine[]> {
  return page.locator("[data-log-list] > li").evaluateAll((els) =>
    els.map((li) => {
      const t = (c: string) => li.querySelector(c)?.textContent ?? "";
      const kind = (Array.from(li.classList).find((c) => c.startsWith("is-") && c !== "is-container") ?? "").slice(3);
      return {
        time: t(".log-time"), stage: t(".log-stage"), source: t(".log-src"), message: t(".log-msg"),
        container: li.classList.contains("is-container"), kind, visible: (li as HTMLElement).offsetParent !== null,
      };
    }),
  );
}

/** 行の本文（.log-msg）に、印（.log-tag）のほかの要素が入っていないこと（本文が HTML として解釈されていない）。 */
export async function nonTextElementsInMessages(page: Page): Promise<number> {
  return page.locator("[data-log-list] .log-msg").evaluateAll((els) =>
    els.reduce((n, el) => n + Array.from(el.children).filter((c) => !c.classList.contains("log-tag")).length, 0),
  );
}

export const logCount = async (page: Page) => page.locator("[data-log-list] > li").count();
export const jobStatusOf = (page: Page) => page.locator(".inst-head [data-job-status]");

/** ログの画面が続きを取る要求（…/logs/status）を記録する。応答の本文（JSON の文字列）も残す。 */
export class PollRecorder {
  readonly requests: { at: number; url: string }[] = [];
  readonly bodies: string[] = [];
  private pending: Promise<unknown>[] = [];
  constructor(private page: Page, private pathPart = "/logs/status") {
    page.on("request", (r) => {
      if (r.url().includes(this.pathPart)) this.requests.push({ at: Date.now(), url: r.url() });
    });
    page.on("response", (r: Response) => {
      if (!r.url().includes(this.pathPart)) return;
      this.pending.push(r.text().then((t) => this.bodies.push(t)).catch(() => undefined));
    });
  }
  /** 応答の本文を読み終えるまで待つ。 */
  async settle() {
    await Promise.all(this.pending);
  }
  /** 行が 1 つ以上入っていた応答の数。 */
  get withLines(): number {
    return this.bodies.filter((b) => {
      try {
        return ((JSON.parse(b) as { lines?: unknown[] }).lines ?? []).length > 0;
      } catch {
        return false;
      }
    }).length;
  }
  since(t: number): number {
    return this.requests.filter((r) => r.at >= t).length;
  }
}

/** 続きを取る JSON を最初から全部読み、本文（応答の文字列）をつなげて返す。行の数も返す。 */
export async function readAllPolls(page: Page, statusPath: string): Promise<{ text: string; lines: number }> {
  let after = 0;
  let text = "";
  let lines = 0;
  for (let i = 0; i < 20; i++) {
    const r = await page.request.get(`${ADMIN_URL}${statusPath}?after=${after}`, { headers: { Accept: "application/json" } });
    expect(r.status()).toBe(200);
    const body = await r.text();
    text += body + "\n";
    const j = JSON.parse(body) as { lines: unknown[]; next_after: number; more: boolean };
    lines += j.lines.length;
    if (!j.more) break;
    after = j.next_after;
  }
  return { text, lines };
}

/** 試験の注記（レポートに残し、標準出力にも出す。秘密は入れない）。 */
export function note(type: string, description: string) {
  test.info().annotations.push({ type, description });
  console.log(`[${type}] ${description}`);
}

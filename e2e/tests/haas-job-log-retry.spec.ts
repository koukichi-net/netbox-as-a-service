// 構築ジョブのログ（HaaS）：再試行が起きたジョブと、provisioner を止めて返した（release した）ジョブで、実行の区切り
// 「ここから次の実行」が出ること（docs/job-log-design.md 2 章、3.1、5.1）。
// 申請の検査が細かく、利用者の設定だけでは「再試行される失敗」を起こせない（取り込みでは OIDC は無効になり、変更のジョブの失敗は
// 巻き戻すので再試行されない。provisioner を止めて返したジョブは試行の回数が戻るので 2 回目にならない）。そこで構築の途中で、
// この試験のテナントの headscale のコンテナを docker stop で止め、構築を失敗させる（再試行は 30 秒後）。
// release は、構築の途中で haas-provisioner のコンテナを docker restart して起こす（attempts は戻り、runs は増える）。
// 開発環境のコンテナを外から止め（haas-provisioner も再起動する）、数分かかるので、E2E_JOBLOG_RETRY=1 のときだけ、単独で流す。
import { execFileSync } from "node:child_process";
import type { Page } from "@playwright/test";
import { adminLogin, haasLogin, signupVerified } from "../helpers/auth";
import { ADMIN_URL, newHeadscaleId } from "../helpers/env";
import { MIN, test, expect, haasAdminApprove, haasProvisionerAvailable, haasRequest, waitHaasStatus } from "../helpers/haas";
import {
  PollRecorder, attemptsField, attemptsInRows, expectTenantJSONShape, followProcesses, jobLinks, jobStatusOf, markPage,
  logCount, serviceContainer, stillSamePage, tenantJobLogs, jobLogCounts, note,
} from "../helpers/joblog";
import { shoot } from "../helpers/shots";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip");
test.skip(process.env.E2E_JOBLOG_RETRY !== "1", "テナントのコンテナを外から止め、再試行を待つので、E2E_JOBLOG_RETRY=1 のときだけ流す");

// 2 つの試験は同時に流さない（片方は haas-provisioner を再起動する）
test.describe.configure({ mode: "serial" });

const dockerEnv = { ...process.env, PATH: `${process.env.PATH}:/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin` };
const docker = (args: string[]) => execFileSync("docker", args, { encoding: "utf8", env: dockerEnv, stdio: ["ignore", "pipe", "pipe"] });

/** テナントの headscale のコンテナが動き出したら、すぐ止める（構築の wait_healthy を失敗させる）。止めたら true。 */
async function stopWhenRunning(headscaleId: string, timeout: number): Promise<boolean> {
  const until = Date.now() + timeout;
  while (Date.now() < until) {
    const name = docker(["ps", "--filter", `label=io.haas.tenant=${headscaleId}`, "--filter", "status=running", "--format", "{{.Names}}"]).trim().split("\n")[0];
    if (name) {
      docker(["stop", "-t", "1", name]);
      return true;
    }
    await new Promise((r) => setTimeout(r, 50));
  }
  return false;
}

const SEP = "ここから次の実行";
const sep = (page: Page) => page.locator("[data-log-list] .log-attempt");

test("構築ジョブのログ（HaaS）：再試行したジョブに「ここから次の実行」の区切りが出て、試行の表示は「2 回目」になる", { tag: "@slow" }, async ({ page, browser, haasTrack }) => {
  test.setTimeout(20 * MIN);
  const user = await signupVerified(page, "hsjobretry");
  await haasLogin(page, user);
  const hsId = newHeadscaleId("hjr");
  const id = await haasRequest(page, hsId);
  haasTrack(id, hsId);

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  try {
    await adminLogin(admin);
    await haasAdminApprove(admin, id);
    const links = await jobLinks(admin, `/haas/instances/${id}`, "/haas/jobs/");
    const jobId = links[0].split("/").pop()!;
    const polls = new PollRecorder(admin);
    await admin.goto(`${ADMIN_URL}/haas/jobs/${jobId}`);
    await markPage(admin);

    await test.step("1 回目の試行の途中で headscale を止めると、構築が失敗して、再試行を待つ", async () => {
      expect(await stopWhenRunning(hsId, 10 * MIN), "headscale のコンテナが動き出さなかった").toBe(true);
      await expect(admin.locator("[data-log-list] li.is-error").first()).toBeVisible({ timeout: 3 * MIN });
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "queued", { timeout: 2 * MIN });
      note("after-fail", `1 回目の失敗のあと：${await jobStatusOf(admin).getAttribute("data-job-status")}、試行の表示 ${(await attemptsField(admin).textContent())?.trim()}`);
    });

    await test.step("開いたまま、2 回目の実行の行の前に「ここから次の実行」の区切りが出て、試行の表示が「2 回目」になる", async () => {
      await expect(sep(admin)).toHaveCount(1, { timeout: 5 * MIN });
      await expect(sep(admin)).toHaveText(SEP);
      await expect(sep(admin)).toHaveAttribute("data-attempt", "2");
      await expect(attemptsField(admin)).toHaveText("2 回目");
      expect(await stillSamePage(admin), "画面が読み直された").toBe(true);
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 5 * MIN });
      // 最初の行には区切りを付けない
      expect(await admin.locator("[data-log-list] > li").first().getAttribute("class")).not.toContain("log-attempt");
      await polls.settle();
      await shoot(admin, "admin-haas-job-log-retry");
    });

    await test.step("読み直しても（サーバーで描いても）区切りは同じ場所に 1 つ。直後の行は 2 回目の試行の始まり", async () => {
      await admin.goto(`${ADMIN_URL}/haas/jobs/${jobId}`);
      await expect(sep(admin)).toHaveCount(1);
      await expect(sep(admin)).toHaveText(SEP);
      await expect(admin.locator("[data-log-list] .log-attempt + li .log-msg")).toContainText("2 回目の試行");
      await expect(attemptsField(admin)).toHaveText("2 回目");
    });

    await test.step("tenant の JSON：行の attempt は 1 と 2。seq は試行をまたいで通し", async () => {
      const t = tenantJobLogs("haas", jobId);
      expectTenantJSONShape(t);
      const atts = attemptsInRows("haas_tenant", jobId);
      note("retry-attempts", `試行ごとの行：${JSON.stringify(atts)}、ジョブの attempts ${t.job.attempts}`);
      expect(Object.keys(atts).sort()).toEqual(["1", "2"]);
      expect(t.job.attempts).toBe(2);
      for (let i = 1; i < t.lines.length; i++) {
        expect(t.lines[i].seq).toBe(t.lines[i - 1].seq + 1);
        expect(t.lines[i].attempt).toBeGreaterThanOrEqual(t.lines[i - 1].attempt);
      }
      expect(followProcesses("haas-provisioner", `haas-t-${hsId}`)).toBe(0);
    });
    await waitHaasStatus(page, id, "running", 3 * MIN);
  } finally {
    await adminCtx.close();
  }
});

test("構築ジョブのログ（HaaS）：provisioner を止めて返したジョブは、取り直したあとの行が別の実行になり、区切りが出て、試行の表示は増えない", { tag: "@slow" }, async ({ page, browser, haasTrack }) => {
  test.setTimeout(20 * MIN);
  const user = await signupVerified(page, "hsjobrel");
  await haasLogin(page, user);
  const hsId = newHeadscaleId("hjl");
  const id = await haasRequest(page, hsId);
  haasTrack(id, hsId);
  const prov = serviceContainer("haas-provisioner");
  const startedBefore = docker(["inspect", prov, "--format", "{{.State.StartedAt}}"]).trim();

  const adminCtx = await browser.newContext();
  const admin = await adminCtx.newPage();
  try {
    await adminLogin(admin);
    await haasAdminApprove(admin, id);
    const links = await jobLinks(admin, `/haas/instances/${id}`, "/haas/jobs/");
    const jobId = links[0].split("/").pop()!;
    await admin.goto(`${ADMIN_URL}/haas/jobs/${jobId}`);
    await markPage(admin);

    await test.step("1 回目の実行の途中（最初の行が届いたところ）で haas-provisioner を docker restart する", async () => {
      // 行が届き始めたら（job_logs に 1 行以上）すぐ再起動する
      const until = Date.now() + 10 * MIN;
      while (Date.now() < until && (jobLogCounts("haas_tenant", [jobId]).perJob[jobId] ?? 0) === 0) await new Promise((r) => setTimeout(r, 100));
      docker(["restart", "-t", "30", prov]);
      note("restart", `haas-provisioner を再起動した（${startedBefore} → ${docker(["inspect", prov, "--format", "{{.State.StartedAt}}"]).trim()}）`);
    });

    await test.step("中断の行が残り、取り直したあとの行の前に「ここから次の実行」が出る。試行の表示は「1 回目」のまま", async () => {
      await expect(jobStatusOf(admin)).toHaveAttribute("data-job-status", "succeeded", { timeout: 10 * MIN });
      const atts = attemptsInRows("haas_tenant", jobId);
      const t = tenantJobLogs("haas", jobId);
      const interrupted = t.lines.some((l) => l.attempt === 1 && l.message.includes("ジョブを中断して tenant に返す"));
      note("release-attempts", `実行ごとの行：${JSON.stringify(atts)}、ジョブの attempts ${t.job.attempts}、中断の行 ${interrupted}`);
      if (Object.keys(atts).length < 2) {
        note("not-verified", "再起動の前にジョブが終わっていた（release が起きなかった）");
        test.skip(true, "release を起こせなかった");
      }
      expect(Object.keys(atts).sort()).toEqual(["1", "2"]);
      expect(interrupted, "中断して返した行が無い").toBe(true);
      // 試行の回数（jobs.attempts）は release で戻るので、増えない
      expect(t.job.attempts).toBe(1);
      expectTenantJSONShape(t);
      for (let i = 1; i < t.lines.length; i++) expect(t.lines[i].seq).toBe(t.lines[i - 1].seq + 1);
      // 開いたままの画面に区切りが 1 つ（続きで足した）
      await expect(sep(admin)).toHaveCount(1);
      await expect(sep(admin)).toHaveText(SEP);
      await expect(attemptsField(admin)).toHaveText("1 回目");
      expect(await stillSamePage(admin)).toBe(true);
      // 2 回目の実行は「ジョブを始める（provision、1 回目の試行）」から始まる（attempts は 1 のまま）
      await expect(admin.locator("[data-log-list] .log-attempt + li .log-msg")).toContainText("1 回目の試行");
      await shoot(admin, "admin-haas-job-log-release");
      // 読み直しても同じ
      await admin.goto(`${ADMIN_URL}/haas/jobs/${jobId}`);
      await expect(sep(admin)).toHaveCount(1);
      await expect(attemptsField(admin)).toHaveText("1 回目");
      expect(await logCount(admin)).toBeGreaterThan(t.lines.length);
      expect(followProcesses("haas-provisioner", `haas-t-${hsId}`)).toBe(0);
    });
    await waitHaasStatus(page, id, "running", 3 * MIN);
  } finally {
    await adminCtx.close();
  }
});

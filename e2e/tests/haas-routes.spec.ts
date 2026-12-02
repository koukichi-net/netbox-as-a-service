// HaaS の経路のタブ（サブネットルーターと出口ノードの承認。docs/haas-design.md 6.1）。
// 本物の Headscale に本物の Tailscale のクライアント（コンテナ。開発機の本体は tailnet に入れない）を 3 台つなぐ：
//   A（10.99.0.0/24 を広告）、B（同じ経路を広告）、C（出口ノードを広告）。
// 広告は、つなぎ方の案内に書いたコマンド（tailscale set --advertise-routes / --advertise-exit-node）で行う。
// Headscale の状態は、利用者が作った API キーで Headscale の REST を直接読んで確かめる。
// 待機している端末への切り替えと、経路を受け入れる側（D）は haas-routes-failover.spec.ts。
// haas-provisioner が動いていないときは skip する（E2E_HAAS_PROVISIONER=1 で強制的に流せる）。
import { haasLogin, signupVerified } from "../helpers/auth";
import { HAAS_URL, rand } from "../helpers/env";
import { csrfOf, expectFlash, statusBadge } from "../helpers/portal";
import { MIN, test, expect, docker, haasProvisionerAvailable, tabURL, tenantContainers, waitHaasStatus } from "../helpers/haas";
import {
  EXIT_V4, EXIT_V6, exitRow, horizontalOverflow, opButton, pendingRows, postForm, postRoutes, routesInstance, routesTab, sorted, startClients,
  stateOf, subnetRow, tabCount, waitHs, waitRowState,
} from "../helpers/routes";
import { shoot } from "../helpers/shots";
import { join } from "node:path";

test.skip(!haasProvisionerAvailable(), "haas-provisioner が動いていないため skip（E2E_HAAS_PROVISIONER=1 で強制）");

const NET = "10.99.0.0/24";
const R3 = "10.95.0.0/24";
const R4 = "10.94.0.0/24";
const R6 = "10.92.0.0/24";

/** 調べた前提の結果を試験の注記に残す（list の出力と HTML の報告に出る）。 */
function note(type: string, description: string) {
  test.info().annotations.push({ type, description });
  console.log(`[${type}] ${description}`);
}

test("HaaS 経路：サブネットルーターと出口ノードを広告させ、画面で承認・取り消しする", { tag: "@slow" }, async ({ page, browser, haasTrack, tailscale }) => {
  test.setTimeout(25 * MIN);
  const env = await routesInstance(page, browser, haasTrack, "hsroutes");
  const { id, headscaleId, hs } = env;
  const A = `e2e-ra-${rand(4)}`;
  const B = `e2e-rb-${rand(4)}`;
  const C = `e2e-rc-${rand(4)}`;
  const ta = tailscale(headscaleId, A);
  const tb = tailscale(headscaleId, B);
  const tc = tailscale(headscaleId, C);

  await test.step("経路が何も無いときは、空の説明とつなぎ方（開いた形）が出る", async () => {
    await page.goto(routesTab(id));
    await expect(page.getByTestId("routes-empty")).toBeVisible();
    await expect(page.getByTestId("route-howto")).toHaveAttribute("open", "");
    expect(await tabCount(page)).toBe(0);
  });

  await test.step("3 台をつなぎ、案内のコマンド（tailscale set）で経路と出口ノードを広告する", async () => {
    await startClients([ta, tb, tc], env.authKey);
    // つなぎ方の案内のコマンド（sudo は付けない。コンテナの中は root）がこの版で通ること（前提 d）
    ta.cli("set", `--advertise-routes=${NET}`);
    tb.cli("set", `--advertise-routes=${NET}`);
    tc.cli("set", "--advertise-exit-node");
    note("前提d", `tailscale set --advertise-routes / --advertise-exit-node が ${ta.cli("version").split("\n")[0]} で通った`);
    await waitHs(hs, A, (n) => (n.availableRoutes ?? []).includes(NET), "A の広告が Headscale に届く");
    await waitHs(hs, B, (n) => (n.availableRoutes ?? []).includes(NET), "B の広告が Headscale に届く");
    await waitHs(hs, C, (n) => (n.availableRoutes ?? []).includes(EXIT_V4) && (n.availableRoutes ?? []).includes(EXIT_V6), "C の広告が Headscale に届く");
  });
  const nid = async (name: string) => (await hs.node(name)).id;
  const [idA, idB, idC] = [await nid(A), await nid(B), await nid(C)];

  await test.step("承認待ちに A と B の経路、C の出口ノードが出て、タブの見出しと端末の一覧に件数が出る", async () => {
    await page.goto(routesTab(id));
    await expect(page.getByTestId("routes-pending")).toBeVisible();
    await expect(pendingRows(page, A)).toHaveCount(1);
    await expect(pendingRows(page, B)).toHaveCount(1);
    await expect(pendingRows(page, C)).toHaveCount(1);
    await expect(pendingRows(page, A).locator(`input[name="route"][value="${NET}"]`)).toHaveCount(1);
    await expect(pendingRows(page, C).locator(`input[name="route"][value="${EXIT_V4}"]`)).toHaveCount(1);
    await expect(pendingRows(page, C).locator(`input[name="route"][value="${EXIT_V6}"]`)).toHaveCount(1);
    // 「すべて承認する」は 3 件を送る
    await expect(page.locator('form[action$="/routes/approve-all"] input[name="item"]')).toHaveCount(3);
    expect(await tabCount(page)).toBe(3);
    // サブネットの表では経路でまとめ（2 台が広告）、どちらも承認待ち
    expect(await stateOf(subnetRow(page, NET, A))).toBe("pending");
    expect(await stateOf(subnetRow(page, NET, B))).toBe("pending");
    expect(await stateOf(exitRow(page, C))).toBe("pending");
    await expect(page.getByTestId("route-howto")).not.toHaveAttribute("open", "");
    await shoot(page, "haas-routes-pending");
    // 端末の一覧：承認待ちの印と件数、経路のタブへのリンク
    await page.goto(tabURL(id, "nodes"));
    for (const n of [A, B, C]) {
      const row = page.locator(`[data-testid="nodes"] tr[data-node="${n}"]`);
      await expect(row.getByTestId("pending-routes")).toContainText("1");
      await expect(row.getByTestId("route-marks")).toHaveAttribute("href", `/instances/${id}/routes`);
    }
    expect(await tabCount(page)).toBe(3);
  });

  await test.step("権限：他人は 404、未ログインはログインへ、CSRF が無ければ 403、端末に無い経路は 400 で Headscale は変わらない", async () => {
    const before = JSON.stringify((await hs.nodes()).map((n) => [n.id, sorted(n.approvedRoutes)]));
    // 他人
    const ctxB = await browser.newContext();
    try {
      const other = await ctxB.newPage();
      const b = await signupVerified(other, "hsroutesother");
      await haasLogin(other, b);
      const g = await other.request.get(routesTab(id), { maxRedirects: 0 });
      expect(g.status(), "他人の GET /routes").toBe(404);
      await other.goto(`${HAAS_URL}/instances`);
      const csrf = await csrfOf(other);
      expect((await postRoutes(other, id, idA, { op: "approve", route: NET, back: "routes" }, csrf)).status(), "他人の POST routes").toBe(404);
      const all = await other.request.post(tabURL(id, "routes/approve-all"), { form: { csrf, item: `${idA} ${NET}` }, maxRedirects: 0 });
      expect(all.status(), "他人の POST approve-all").toBe(404);
    } finally {
      await ctxB.close();
    }
    // 未ログイン
    const ctxN = await browser.newContext();
    try {
      const anon = await ctxN.newPage();
      const r = await anon.request.get(routesTab(id), { maxRedirects: 0 });
      expect(r.status()).toBe(303);
      expect(r.headers()["location"]).toBe(`/login?next=${encodeURIComponent(`/instances/${id}/routes`)}`);
    } finally {
      await ctxN.close();
    }
    // 持ち主でも CSRF のトークンが無い・偽物なら 403
    await page.goto(routesTab(id));
    expect((await postRoutes(page, id, idA, { op: "approve", route: NET, back: "routes" })).status(), "CSRF なし").toBe(403);
    expect((await postRoutes(page, id, idA, { op: "approve", route: NET, back: "routes" }, "forged")).status(), "CSRF 偽物").toBe(403);
    const noCsrfAll = await postForm(page, tabURL(id, "routes/approve-all"), [["item", `${idA} ${NET}`]]);
    expect(noCsrfAll.status(), "approve-all の CSRF なし").toBe(403);
    // 範囲外・形の誤り
    const csrf = await csrfOf(page);
    for (const [label, form] of [
      ["その端末に無い経路", { op: "approve", route: "10.55.0.0/24", back: "routes" }],
      ["別の端末の出口ノード", { op: "approve", route: EXIT_V4, back: "routes" }],
      ["CIDR でない", { op: "approve", route: "10.99.0.0", back: "routes" }],
      ["ホスト部が 0 でない", { op: "approve", route: "10.99.0.1/24", back: "routes" }],
      ["op の誤り", { op: "delete", route: NET, back: "routes" }],
    ] as [string, Record<string, string>][]) {
      const r = await postRoutes(page, id, idA, form, csrf);
      expect(r.status(), label).toBe(400);
    }
    expect((await postRoutes(page, id, "999999", { op: "approve", route: NET, back: "routes" }, csrf)).status(), "無い端末").toBe(404);
    const allBad = await postForm(page, tabURL(id, "routes/approve-all"), [["csrf", csrf], ["item", `${idA} ${NET}`], ["item", `${idA} 10.55.0.0/24`]]);
    expect(allBad.status(), "approve-all に端末に無い経路が混ざる").toBe(400);
    // 400 の画面にはフォームのエラーが出る
    await page.goto(routesTab(id));
    expect(JSON.stringify((await hs.nodes()).map((n) => [n.id, sorted(n.approvedRoutes)]))).toBe(before);
  });

  await test.step("A の経路を承認すると「有効」になり、Headscale の subnet_routes に入る", async () => {
    await page.goto(routesTab(id));
    await opButton(subnetRow(page, NET, A), "approve").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_routes_approved");
    await expect(page).toHaveURL(routesTab(id));
    await waitHs(hs, A, (n) => (n.subnetRoutes ?? []).includes(NET), "A の subnet_routes に入る");
    await waitRowState(page, id, () => subnetRow(page, NET, A), "active");
    expect(sorted((await hs.node(A)).approvedRoutes)).toEqual([NET]);
    expect(await tabCount(page)).toBe(2);
  });

  await test.step("B を承認すると「待機」になる（A が配っている）", async () => {
    await page.goto(routesTab(id));
    await opButton(subnetRow(page, NET, B), "approve").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_routes_approved");
    await waitHs(hs, B, (n) => (n.approvedRoutes ?? []).includes(NET), "B の承認");
    await waitRowState(page, id, () => subnetRow(page, NET, B), "standby");
    expect(await stateOf(subnetRow(page, NET, A))).toBe("active");
    await expect(subnetRow(page, NET, B)).toContainText(A);
    const [a, b] = [await hs.node(A), await hs.node(B)];
    note("前提a", `サブネット：A（主）subnet_routes=${JSON.stringify(a.subnetRoutes ?? [])}、B（待機）subnet_routes=${JSON.stringify(b.subnetRoutes ?? [])}`);
    expect(a.subnetRoutes ?? []).toContain(NET);
    expect(b.subnetRoutes ?? []).not.toContain(NET);
  });

  await test.step("C の出口ノードを承認すると 0.0.0.0/0 と ::/0 の両方が承認され、取り消すと両方が外れる", async () => {
    await page.goto(routesTab(id));
    await opButton(pendingRows(page, C), "approve").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_exit_approved");
    await waitHs(hs, C, (n) => sorted(n.approvedRoutes).join() === sorted([EXIT_V4, EXIT_V6]).join(), "C の出口ノードの両方が承認される");
    await waitRowState(page, id, () => exitRow(page, C), "active");
    await expect(page.getByTestId("routes-pending")).toHaveCount(0);
    expect(await tabCount(page)).toBe(0);
    await shoot(page, "haas-routes-active");
    const c = await hs.node(C);
    note("前提a", `出口ノード：承認後の C の subnet_routes=${JSON.stringify(c.subnetRoutes ?? [])}`);
    expect.soft(sorted(c.subnetRoutes), "承認済みの出口ノードの経路が subnet_routes に入る").toEqual(sorted([EXIT_V4, EXIT_V6]));

    // 端末の一覧の印（承認済み）
    await page.goto(tabURL(id, "nodes"));
    await expect(page.locator(`[data-testid="nodes"] tr[data-node="${C}"] [data-testid="route-marks"]`)).toBeVisible();
    await expect(page.locator(`[data-testid="nodes"] tr[data-node="${C}"] [data-testid="pending-routes"]`)).toHaveCount(0);

    await page.goto(routesTab(id));
    await opButton(exitRow(page, C), "unapprove").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_exit_unapproved");
    await waitHs(hs, C, (n) => (n.approvedRoutes ?? []).length === 0, "C の出口ノードの両方が外れる");
    await waitRowState(page, id, () => exitRow(page, C), "pending");
  });

  await test.step("前提 c：approve_routes に出口ノードの片方だけを送ったときの Headscale の動き", async () => {
    const r = await hs.approveRoutes(idC, [EXIT_V4]);
    const got = sorted((await hs.node(C)).approvedRoutes);
    note("前提c", `approve_routes に ["0.0.0.0/0"] だけ → 状態 ${r.status}、approvedRoutes=${JSON.stringify(got)}`);
    expect(r.status).toBe(200);
    // 画面は片方だけの承認を「承認待ち」（対のもう片方が未承認）として出し、承認すると対がそろう
    await page.goto(routesTab(id));
    if (got.length === 1) {
      expect(await stateOf(exitRow(page, C))).toBe("pending");
      await opButton(pendingRows(page, C), "approve").click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, "hs_node_exit_approved");
      await waitHs(hs, C, (n) => sorted(n.approvedRoutes).join() === sorted([EXIT_V4, EXIT_V6]).join(), "対がそろう");
    }
    // 片付け（取り消す）
    await page.goto(routesTab(id));
    await opButton(exitRow(page, C), "unapprove").click();
    await page.waitForLoadState("domcontentloaded");
    await waitHs(hs, C, (n) => (n.approvedRoutes ?? []).length === 0, "C の出口ノードが外れる");
  });

  const NET2 = "10.98.0.0/24";
  await test.step("前提 b：広告をやめた承認済みの経路があっても、ほかの経路の取り消し・承認が通る", async () => {
    // B が 2 つ広告 → 両方承認 → 1 つの広告をやめる
    tb.cli("set", `--advertise-routes=${NET},${NET2}`);
    await waitHs(hs, B, (n) => (n.availableRoutes ?? []).includes(NET2), "B の 2 つ目の広告");
    await page.goto(routesTab(id));
    await opButton(subnetRow(page, NET2, B), "approve").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_routes_approved");
    await waitHs(hs, B, (n) => sorted(n.approvedRoutes).join() === sorted([NET, NET2]).join(), "B の 2 つが承認済み");
    tb.cli("set", `--advertise-routes=${NET}`);
    await waitHs(hs, B, (n) => !(n.availableRoutes ?? []).includes(NET2), "B が 10.98 の広告をやめる");
    const b0 = await hs.node(B);
    note("前提b", `広告をやめたあと B approvedRoutes=${JSON.stringify(sorted(b0.approvedRoutes))} availableRoutes=${JSON.stringify(sorted(b0.availableRoutes))}`);
    await waitRowState(page, id, () => subnetRow(page, NET2, B), "unadvertised");

    // Headscale の API に、広告していない経路を含めて送る（ポータルが送るのと同じ形）
    const direct = await hs.approveRoutes(idB, [NET, NET2]);
    note("前提b", `approve_routes に広告していない経路を含めて送る → 状態 ${direct.status}、approvedRoutes=${JSON.stringify(sorted(direct.node?.approvedRoutes))}`);

    // 画面から 10.99 を取り消す（ポータルは広告していない 10.98 を残した一覧を送る）
    await page.goto(routesTab(id));
    await opButton(subnetRow(page, NET, B), "unapprove").click();
    await page.waitForLoadState("domcontentloaded");
    const unapprove = (await page.getByTestId("flash").getAttribute("data-flash").catch(() => null)) ?? "(なし)";
    const b1 = await hs.node(B);
    note("前提b", `10.99 の取り消し → お知らせ ${unapprove}、approvedRoutes=${JSON.stringify(sorted(b1.approvedRoutes))}`);
    expect(unapprove).toBe("hs_node_routes_unapproved");
    expect(sorted(b1.approvedRoutes)).toEqual([NET2]);
    // 承認し直す
    await page.goto(routesTab(id));
    await opButton(subnetRow(page, NET, B), "approve").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_routes_approved");
    const b2 = await hs.node(B);
    note("前提b", `10.99 の承認し直し → approvedRoutes=${JSON.stringify(sorted(b2.approvedRoutes))}`);
    expect(sorted(b2.approvedRoutes)).toEqual(sorted([NET, NET2]));
    // 広告していない承認済みの経路を取り消す
    await page.goto(routesTab(id));
    await opButton(subnetRow(page, NET2, B), "unapprove").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_routes_unapproved");
    expect(sorted((await hs.node(B)).approvedRoutes)).toEqual([NET]);
    await page.goto(routesTab(id));
    await expect(subnetRow(page, NET2, B)).toHaveCount(0);
  });

  await test.step("古い画面から別の経路を承認しても、先の承認は消えない", async () => {
    const [R1, R2] = ["10.97.0.0/24", "10.96.0.0/24"];
    tb.cli("set", `--advertise-routes=${NET},${R1},${R2}`);
    await waitHs(hs, B, (n) => (n.availableRoutes ?? []).includes(R1) && (n.availableRoutes ?? []).includes(R2), "B の広告");
    const p2 = await page.context().newPage();
    const p3 = await page.context().newPage();
    try {
      await page.goto(routesTab(id));
      await p2.goto(routesTab(id));
      await p3.goto(routesTab(id));
      await opButton(subnetRow(page, R1, B), "approve").click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, "hs_node_routes_approved");
      // p2 は R1 が承認待ちのままの古い画面
      expect(await stateOf(subnetRow(p2, R1, B))).toBe("pending");
      await opButton(subnetRow(p2, R2, B), "approve").click();
      await p2.waitForLoadState("domcontentloaded");
      await expectFlash(p2, "hs_node_routes_approved");
      expect(sorted((await hs.node(B)).approvedRoutes)).toEqual(sorted([NET, R1, R2]));
      // 古い画面から、すでに承認済みの経路をもう一度承認しても何も変わらず、「すでに承認されています」のお知らせになる
      expect(await stateOf(subnetRow(p3, R1, B))).toBe("pending");
      await opButton(subnetRow(p3, R1, B), "approve").click();
      await p3.waitForLoadState("domcontentloaded");
      await expectFlash(p3, "hs_node_routes_already_approved");
      expect(sorted((await hs.node(B)).approvedRoutes)).toEqual(sorted([NET, R1, R2]));
    } finally {
      await p2.close();
      await p3.close();
    }
    tb.cli("set", `--advertise-routes=${NET}`);
    await waitHs(hs, B, (n) => !(n.availableRoutes ?? []).includes(R1), "B が広告をやめる");
    // 片付け（広告していない承認済みの経路を取り消す）
    for (const r of [R1, R2]) {
      await page.goto(routesTab(id));
      await opButton(subnetRow(page, r, B), "unapprove").click();
      await page.waitForLoadState("domcontentloaded");
      await expectFlash(page, "hs_node_routes_unapproved");
    }
    expect(sorted((await hs.node(B)).approvedRoutes)).toEqual([NET]);
  });

  await test.step("「すべて承認する」：複数の端末の承認待ちをまとめて承認する（同じ端末の 2 つのサブネットは 2 件と数える）", async () => {
    tb.cli("set", `--advertise-routes=${NET},${R3},${R6}`);
    tc.cli("set", "--advertise-exit-node", `--advertise-routes=${R4}`);
    await waitHs(hs, B, (n) => (n.availableRoutes ?? []).includes(R3) && (n.availableRoutes ?? []).includes(R6), "B の広告");
    await waitHs(hs, C, (n) => (n.availableRoutes ?? []).includes(R4), "C の広告");
    await page.goto(routesTab(id));
    // B の R3 と R6、C の R4、C の出口ノード（出口ノードは端末ごとに 1 件）
    await expect(page.locator('form[action$="/routes/approve-all"] input[name="item"]')).toHaveCount(4);
    await expect(pendingRows(page, B)).toHaveCount(2);
    expect(await tabCount(page)).toBe(4);
    await page.goto(tabURL(id, "nodes"));
    await expect(page.locator(`[data-testid="nodes"] tr[data-node="${B}"] [data-testid="pending-routes"]`)).toContainText("2");
    await page.goto(routesTab(id));
    await page.getByTestId("approve-all").click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_node_routes_approved_all");
    const shown = ((await page.getByTestId("flash").textContent()) ?? "").match(/\d+/)?.[0];
    note("すべて承認する", `承認待ち 4 件（B のサブネット 2、C のサブネット 1、C の出口ノード 1）→ お知らせの件数 ${shown}`);
    expect(shown).toBe("4");
    expect(sorted((await hs.node(B)).approvedRoutes)).toEqual(sorted([NET, R3, R6]));
    expect(sorted((await hs.node(C)).approvedRoutes)).toEqual(sorted([R4, EXIT_V4, EXIT_V6]));
    await expect(page.getByTestId("routes-pending")).toHaveCount(0);
    expect(await tabCount(page)).toBe(0);
    await shoot(page, "haas-routes-approved-all");
  });

  await test.step("JavaScript を切ったブラウザーでも承認と取り消しができる", async () => {
    const R5 = "10.93.0.0/24";
    tb.cli("set", `--advertise-routes=${NET},${R3},${R6},${R5}`);
    await waitHs(hs, B, (n) => (n.availableRoutes ?? []).includes(R5), "B の広告");
    const ctx = await browser.newContext({ javaScriptEnabled: false, storageState: await page.context().storageState() });
    try {
      const p = await ctx.newPage();
      await p.goto(routesTab(id));
      expect(await stateOf(subnetRow(p, R5, B))).toBe("pending");
      await opButton(subnetRow(p, R5, B), "approve").click();
      await p.waitForLoadState("domcontentloaded");
      await expectFlash(p, "hs_node_routes_approved");
      await expect(p).toHaveURL(routesTab(id));
      expect((await hs.node(B)).approvedRoutes ?? []).toContain(R5);
      await opButton(subnetRow(p, R5, B), "unapprove").click();
      await p.waitForLoadState("domcontentloaded");
      await expectFlash(p, "hs_node_routes_unapproved");
      expect((await hs.node(B)).approvedRoutes ?? []).not.toContain(R5);
      // 端末の詳細の画面からも（戻り先は端末の画面）
      await p.goto(tabURL(id, `nodes/${idB}`));
      await expect(p.getByTestId("node-routes")).toBeVisible();
      await opButton(p.locator(`[data-testid="node-routes"] tr[data-route="${R5}"]`), "approve").click();
      await p.waitForLoadState("domcontentloaded");
      await expectFlash(p, "hs_node_routes_approved");
      await expect(p).toHaveURL(new RegExp(`/instances/${id}/nodes/${idB}$`));
      expect((await hs.node(B)).approvedRoutes ?? []).toContain(R5);
      await shoot(p, "haas-node-routes");
    } finally {
      await ctx.close();
    }
  });

  await test.step("スマホの幅（375px）で経路のタブが横にはみ出さない", async () => {
    await page.goto(routesTab(id));
    await page.setViewportSize({ width: 375, height: 812 });
    await page.evaluate(() => document.fonts.ready);
    expect(await horizontalOverflow(page), "経路のタブ").toBeLessThanOrEqual(0);
    await page.screenshot({ path: join(__dirname, "..", "screenshots", "haas-routes-375--sp.png"), fullPage: true, animations: "disabled" });
    await page.goto(tabURL(id, "nodes"));
    expect(await horizontalOverflow(page), "端末のタブ").toBeLessThanOrEqual(0);
    await page.goto(tabURL(id, `nodes/${idB}`));
    expect(await horizontalOverflow(page), "端末の詳細").toBeLessThanOrEqual(0);
    await page.setViewportSize({ width: 1440, height: 900 });
  });

  await test.step("Headscale が応答しないときも、概要や DNS の画面は待たされない（経路の件数は短い期限で諦める）", async () => {
    const hsContainer = tenantContainers(headscaleId).find((n) => /headscale/.test(n));
    expect(hsContainer, "テナントの Headscale のコンテナ").toBeTruthy();
    // 件数を覚えている 5 秒が過ぎてから測る
    await page.goto(`${HAAS_URL}/instances/${id}`);
    await page.waitForTimeout(6_000);
    docker(["pause", hsContainer!]);
    try {
      const times: string[] = [];
      for (const [label, url, limit] of [["概要", `${HAAS_URL}/instances/${id}`, 3_000], ["DNS", tabURL(id, "dns"), 3_000], ["OIDC", tabURL(id, "oidc"), 3_000], ["設定ファイル", tabURL(id, "config"), 3_000]] as const) {
        await page.waitForTimeout(5_500); // 前の画面で覚えた件数を使わない
        const t0 = Date.now();
        const res = await page.goto(url);
        const ms = Date.now() - t0;
        times.push(`${label} ${ms}ms（${res?.status()}）`);
        expect.soft(ms, `${label} の表示が ${limit}ms 以内`).toBeLessThan(limit);
        expect.soft(res?.status(), label).toBe(200);
        await expect.soft(page.locator('[data-testid="tabs"] a[data-tab="routes"] [data-testid="tab-count"]'), `${label} では件数を出さない`).toHaveCount(0);
      }
      // Headscale を読む画面（ACL）は待たされる（参考に時間だけ残す）
      const t0 = Date.now();
      const acl = await page.goto(tabURL(id, "acl")).catch(() => null);
      times.push(`ACL ${Date.now() - t0}ms（${acl?.status() ?? "応答なし"}）`);
      note("Headscale を一時停止", times.join("、"));
    } finally {
      docker(["unpause", hsContainer!]);
    }
    await expect.poll(async () => (await page.request.get(`${env.base}/health`)).status(), { timeout: MIN }).toBe(200);
  });

  await test.step("変更中（updating）のインスタンスでは経路のタブも承認もできない", async () => {
    const before = sorted((await hs.node(B)).approvedRoutes);
    await page.goto(routesTab(id));
    const csrf = await csrfOf(page);
    // DNS を変えて再起動させる（開発環境では、再起動のあと既存のクライアントはつなぎ直さないので最後に行う）
    await page.goto(tabURL(id, "dns"));
    await page.locator("#base_domain").fill("routes.tailnet.internal");
    await page.locator(`form[action="/instances/${id}/dns"] button[type="submit"]`).click();
    await page.waitForLoadState("domcontentloaded");
    await expectFlash(page, "hs_settings_updated");
    const st = await statusBadge(page).getAttribute("data-status");
    note("updating", `DNS の保存の直後の状態 ${st}`);
    if (st === "updating") {
      const g = await page.request.get(routesTab(id), { maxRedirects: 0 });
      expect(g.status(), "updating の GET /routes").toBe(303);
      expect(g.headers()["location"]).toBe(`/instances/${id}`);
      const r = await postRoutes(page, id, idB, { op: "unapprove", route: NET, back: "routes" }, csrf);
      expect(r.status(), "updating の POST").toBe(303);
      expect(r.headers()["location"]).toBe(`/instances/${id}`);
      const all = await page.request.post(tabURL(id, "routes/approve-all"), { form: { csrf, item: `${idB} ${NET}` }, maxRedirects: 0 });
      expect(all.status(), "updating の approve-all").toBe(303);
      await page.goto(`${HAAS_URL}/instances/${id}`);
      await expectFlash(page, "invalid_state");
    }
    await waitHaasStatus(page, id, "running", 5 * MIN);
    expect(sorted((await hs.node(B)).approvedRoutes)).toEqual(before);
  });
});

// パスキーのブラウザー試験。Chromium の仮想認証器（CDP の WebAuthn ドメイン）で、実際の登録とログインを行う。
import assert from "node:assert/strict";
import {
  PUBLIC, RP, PASSWORD, CLIENTS, waitMail, mails, callbacks, authorizeURL, exchange, userinfo, adminAPI, findUser,
} from "./lib/env.mjs";

const results = [];
async function step(name, fn) {
  const t0 = Date.now();
  try {
    await fn();
    results.push({ name, ok: true });
    console.log(`  ok   ${name}（${Date.now() - t0}ms）`);
  } catch (err) {
    results.push({ name, ok: false, err });
    console.log(`  FAIL ${name}\n       ${err.stack || err}`);
    throw err;
  }
}

// 仮想認証器。resident key と UV に対応し、操作を自動で承認する。
async function addAuthenticator(cdp) {
  const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2", ctap2Version: "ctap2_1", transport: "internal",
      hasResidentKey: true, hasUserVerification: true, isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  });
  return authenticatorId;
}

// パスキーの操作の結果（案内ではなく結果の文）が出るまで待つ。
async function waitStatus(page, re) {
  await page.waitForFunction((src) => {
    const el = document.querySelector("[data-passkey-status]");
    return el && !el.hidden && new RegExp(src).test(el.textContent);
  }, re.source, { timeout: 15000 });
  return (await page.locator("[data-passkey-status]").textContent()).trim();
}

// 認証器のない Chromium（仮想認証器を付けない）でログイン画面を開く。自動入力の候補（conditional UI）は
// 始められずに失敗するが、何も操作していないので、エラーの文は出さない。
async function noAuthenticatorTests(browser) {
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  const page = await ctx.newPage();
  try {
    await step("認証器なしでログイン画面を開いても、エラーの文が出ない", async () => {
      let begun = false;
      page.on("request", (r) => { if (r.url().endsWith("/passkeys/login/begin")) begun = true; });
      await page.goto(`${PUBLIC}/login`, { waitUntil: "networkidle" });
      assert.equal(await page.locator("[data-passkey-login]").isVisible(), true);
      // 候補の要求（begin → navigator.credentials.get）が終わるのを待ってから確かめる
      await page.waitForTimeout(1500);
      const st = page.locator("[data-passkey-status]");
      assert.equal(await st.isHidden(), true, `状態の文が出ている：${await st.textContent()}`);
      assert.equal(((await st.textContent()) || "").trim(), "");
      console.log(`       （conditional UI の begin を呼んだか：${begun}）`);
    });

    await step("認証器なしで「パスキーでログイン」を押して失敗すると、状況に合った文が出る", async () => {
      // 認証器がないと Chromium は NotSupportedError か NotAllowedError で断る。どちらにしても「作れません」は出さない
      await page.click("[data-passkey-login]");
      const text = await waitStatus(page, /対応していません|取り消されたか|使えませんでした/);
      assert.doesNotMatch(text, /作れません/);
      assert.equal(await page.locator("[data-passkey-login]").isEnabled(), true);
      console.log(`       （表示：${text}）`);
    });
  } finally {
    await ctx.close();
  }
}

export async function runPasskeyTests(browser) {
  console.log("パスキーのブラウザー試験");
  await noAuthenticatorTests(browser);
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  const page = await ctx.newPage();
  const cdp = await ctx.newCDPSession(page);
  await cdp.send("WebAuthn.enable", { enableUI: false });
  // 仮想認証器は自動入力の候補（conditional UI）にもすぐ応じるので、ボタンを試す手順では候補を止めておく
  await ctx.addInitScript(() => {
    try {
      if (localStorage.getItem("noConditional") === "1" && window.PublicKeyCredential) {
        PublicKeyCredential.isConditionalMediationAvailable = async () => false;
      }
    } catch { /* 読めないページ */ }
  });
  const conditional = async (on) => {
    await page.goto(`${PUBLIC}/static/icon.svg`);
    await page.evaluate((v) => localStorage.setItem("noConditional", v ? "0" : "1"), on);
  };
  const email = "kato@example.net";
  let auth1, auth2, cred1, staleCred1, userID;

  try {
    await step("アカウントを作り、メールで確認してパスワードでログインする", async () => {
      await page.goto(`${PUBLIC}/signup`);
      await page.fill("#display_name", "加藤 美咲");
      await page.fill("#email", email);
      await page.fill("#password", PASSWORD);
      await page.click('button[type="submit"]');
      await page.getByText("確認メールを送りました").waitFor();
      const m = await waitMail(email, "verify_email");
      assert.equal(m.data.brand_name, "iikanzi ID");
      assert.ok(m.data.verify_url.startsWith(`${PUBLIC}/verify?token=`));
      await page.goto(m.data.verify_url);
      await page.getByText("メールアドレスを確認しました").waitFor();
      await page.goto(`${PUBLIC}/login`);
      // パスキーに対応したブラウザーでは、ボタンと自動入力の候補を出す
      assert.equal(await page.locator("[data-passkey-login]").isVisible(), true);
      assert.equal(await page.getAttribute("#email", "autocomplete"), "username webauthn");
      await page.fill("#email", email);
      await page.fill("#password", PASSWORD);
      await page.click('form[data-login-form] button[type="submit"]');
      await page.waitForURL(`${RP}/`);
      userID = (await findUser(email)).id;
    });

    await step("パスキーを登録する（通知メールが届く）", async () => {
      auth1 = await addAuthenticator(cdp);
      await page.goto(`${PUBLIC}/account`);
      await page.getByText("パスキーはまだありません").waitFor();
      mails.length = 0;
      await page.click("[data-passkey-register]");
      await page.locator('[data-flash="passkey_added"]').waitFor();
      assert.equal(await page.locator("[data-passkey-id]").count(), 1);
      assert.match(await page.locator('[data-testid="passkey-count"]').textContent(), /1 \/ 20/);
      const { credentials } = await cdp.send("WebAuthn.getCredentials", { authenticatorId: auth1 });
      assert.equal(credentials.length, 1);
      assert.equal(credentials[0].isResidentCredential, true, "discoverable credential のはず");
      staleCred1 = credentials[0];
      const m = await waitMail(email, "passkey_changed");
      assert.equal(m.data.action, "added");
      assert.equal(m.data.passkey_name, await page.locator('[data-testid="passkey-name"]').first().textContent());
      const u = await findUser(email);
      assert.equal(u.passkey_count, 1);
    });

    await step("同じ認証器の二重登録は excludeCredentials で止まる", async () => {
      await page.click("[data-passkey-register]");
      await waitStatus(page, /すでに登録されています/);
      assert.equal(await page.locator("[data-passkey-id]").count(), 1);
    });

    await step("ログアウトして、自動入力の候補（conditional UI）からパスキーでログインする", async () => {
      await page.click('.topnav button:has-text("ログアウト")');
      await page.waitForURL(`${PUBLIC}/logged-out`);
      await conditional(true);
      // ボタンを押さなくても、ページを開いた時点の候補の要求に認証器が応じてログインできる
      await page.goto(`${PUBLIC}/login`);
      await page.waitForURL(`${RP}/`);
    });

    await step("ログアウトして、「パスキーでログイン」ボタンでログインする", async () => {
      await page.goto(`${PUBLIC}/account`);
      await page.click('.topnav button:has-text("ログアウト")');
      await page.waitForURL(`${PUBLIC}/logged-out`);
      await conditional(false);
      await page.goto(`${PUBLIC}/login`);
      await page.click("[data-passkey-login]");
      await page.waitForURL(`${RP}/`);
      await page.goto(`${PUBLIC}/account`);
      await page.getByText(email).first().waitFor();
      // 最後に使った日時が入る
      await page.getByText("最後に使った日").first().waitFor();
    });

    await step("2 個目のパスキーを登録する", async () => {
      // 1 個目の認証器を外し、別の認証器で登録する（1 個目の秘密鍵と sign_count はあとで戻す）
      cred1 = (await cdp.send("WebAuthn.getCredentials", { authenticatorId: auth1 })).credentials[0];
      await cdp.send("WebAuthn.removeVirtualAuthenticator", { authenticatorId: auth1 });
      auth2 = await addAuthenticator(cdp);
      await page.goto(`${PUBLIC}/account`);
      await page.click("[data-passkey-register]");
      await page.locator("[data-passkey-id]").nth(1).waitFor();
      await page.locator('[data-flash="passkey_added"]').waitFor();
      assert.equal(await page.locator("[data-passkey-id]").count(), 2);
      assert.match(await page.locator('[data-testid="passkey-count"]').textContent(), /2 \/ 20/);
    });

    await step("パスキーの名前を変える", async () => {
      const row = page.locator("[data-passkey-id]").first();
      await row.locator('summary:has-text("名前を変更")').click();
      await row.locator('input[name="name"]').fill("仕事の MacBook");
      await row.locator('button:has-text("変更する")').click();
      await page.locator('[data-flash="passkey_renamed"]').waitFor();
      assert.equal((await page.locator('[data-testid="passkey-name"]').first().textContent()).trim(), "仕事の MacBook");
      // 空の名前は受け付けない
      const r2 = page.locator("[data-passkey-id]").nth(1);
      await r2.locator('summary:has-text("名前を変更")').click();
      await r2.locator('input[name="name"]').fill("   ");
      await r2.locator('button:has-text("変更する")').click();
      await page.getByText("名前を入力してください").waitFor();
    });

    await step("削除したパスキーではログインできない", async () => {
      mails.length = 0;
      await page.goto(`${PUBLIC}/account`);
      const row = page.locator("[data-passkey-id]").nth(1);
      await row.locator('summary:has-text("削除")').click();
      await row.locator('button:has-text("削除する")').click();
      await page.locator('[data-flash="passkey_removed"]').waitFor();
      assert.equal(await page.locator("[data-passkey-id]").count(), 1);
      const m = await waitMail(email, "passkey_changed");
      assert.equal(m.data.action, "removed");
      // 2 個目の認証器にはまだ鍵が残っているが、auth では削除済み
      await page.click('.topnav button:has-text("ログアウト")');
      await page.goto(`${PUBLIC}/login`);
      await page.click("[data-passkey-login]");
      await waitStatus(page, /このパスキーではログインできませんでした/);
      assert.equal(new URL(page.url()).pathname, "/login");
    });

    await step("sign_count が戻ったパスキー（複製の疑い）は拒否する", async () => {
      await cdp.send("WebAuthn.removeVirtualAuthenticator", { authenticatorId: auth2 });
      auth1 = await addAuthenticator(cdp);
      await cdp.send("WebAuthn.addCredential", { authenticatorId: auth1, credential: staleCred1 });
      await page.goto(`${PUBLIC}/login`);
      await page.click("[data-passkey-login]");
      await waitStatus(page, /安全のため使えなくなっています/);
      await cdp.send("WebAuthn.removeVirtualAuthenticator", { authenticatorId: auth1 });
    });

    await step("残したパスキーで、利用側（OIDC）からログインする", async () => {
      auth1 = await addAuthenticator(cdp);
      await cdp.send("WebAuthn.addCredential", { authenticatorId: auth1, credential: cred1 });
      const a = authorizeURL(CLIENTS.app);
      await page.goto(a.url);
      await page.locator('[data-testid="client"]').getByText("NetBox as a Service").waitFor();
      await page.click("[data-passkey-login]");
      await page.waitForURL(`${CLIENTS.app.cb}?**`);
      const cb = callbacks.at(-1);
      assert.equal(cb.state, a.state);
      const tok = await exchange(CLIENTS.app, cb.code, a.verifier);
      const claims = JSON.parse(Buffer.from(tok.id_token.split(".")[1], "base64url").toString());
      assert.equal(claims.sub, userID);
      assert.equal(claims.nonce, a.nonce);
      assert.deepEqual(claims.amr, ["hwk", "user"]);
      const ui = await userinfo(tok.access_token);
      assert.equal(ui.status, 200);
      assert.equal(ui.body.email, email);
    });

    await step("必要なグループがないサービスには、パスキーでも入れない", async () => {
      const a = authorizeURL(CLIENTS.admin);
      await page.goto(a.url);
      await page.getByText("このサービスを使う権限がありません").waitFor();
      assert.equal(new URL(page.url()).origin, PUBLIC);
    });

    await step("無効化された利用者は、パスキーでもログインできない", async () => {
      await page.goto(`${PUBLIC}/logout`);
      await page.click('button:has-text("ログアウトする")');
      const r = await adminAPI("PATCH", `/v1/users/${userID}`, { disabled: true });
      assert.equal(r.status, 200);
      await page.goto(`${PUBLIC}/login`);
      await page.click("[data-passkey-login]");
      await waitStatus(page, /無効にされています/);
      assert.equal(new URL(page.url()).pathname, "/login");
      await adminAPI("PATCH", `/v1/users/${userID}`, { disabled: false });
      await page.reload();
      await page.click("[data-passkey-login]");
      await page.waitForURL(`${RP}/`);
    });

    await step("本人確認の画面で、パスキーで確認できる", async () => {
      await page.goto(`${PUBLIC}/reauth?next=/account`);
      await page.click("[data-passkey-reauth]");
      await page.waitForURL(`${PUBLIC}/account`);
    });

    await step("パスワードを再設定すると、登録済みのパスキーは消え、そのパスキーではログインできない", async () => {
      mails.length = 0;
      await page.goto(`${PUBLIC}/forgot`);
      await page.fill("#email", email);
      await page.click('form[action="/forgot"] button[type="submit"]');
      await page.getByText("再設定の手順をお送りしました").waitFor();
      const m = await waitMail(email, "password_reset");
      await page.goto(m.data.reset_url);
      await page.locator('[data-testid="passkey-notice"]').getByText("登録済みのパスキーはすべて削除されます").waitFor();
      await page.fill("#password", "another-password-1");
      await page.fill("#password_confirm", "another-password-1");
      await page.click('form[action="/reset"] button[type="submit"]');
      await page.getByText("パスワードを再設定しました").waitFor();
      await page.getByText("登録済みのパスキーはすべて削除しました").waitFor();
      const pk = await waitMail(email, "passkey_changed");
      assert.equal(pk.data.action, "removed");
      assert.equal((await findUser(email)).passkey_count, 0);
      // 認証器には鍵が残っているが、auth では消えている
      await conditional(false);
      await page.goto(`${PUBLIC}/login`);
      await page.click("[data-passkey-login]");
      await waitStatus(page, /このパスキーではログインできませんでした/);
      // 新しいパスワードではログインできる
      await page.fill("#email", email);
      await page.fill("#password", "another-password-1");
      await page.click('form[data-login-form] button[type="submit"]');
      await page.waitForURL(`${RP}/`);
    });

    // CSP の form-action は、その画面が扱う認可要求・ログアウトの戻り先のオリジンだけを許す。
    // フォームを送ったあとの利用側への転送が CSP に止められないことを、実際のブラウザーで確かめる
    await step("パスワードで利用側からログインし、ログアウト（end_session）で戻る。CSP に止められない", async () => {
      const violations = [];
      const onConsole = (m) => { if (/Content Security Policy/.test(m.text())) violations.push(m.text()); };
      page.on("console", onConsole);
      try {
        await page.goto(`${PUBLIC}/logout`);
        await page.click('button:has-text("ログアウトする")');
        const a = authorizeURL(CLIENTS.app);
        const res = await page.goto(a.url);
        const fa = (res.headers()["content-security-policy"] || "").match(/form-action ([^;]*)/)?.[1];
        assert.equal(fa, `'self' ${RP}`);
        await page.fill("#email", email);
        await page.fill("#password", "another-password-1");
        await page.click('form[data-login-form] button[type="submit"]');
        await page.waitForURL(`${CLIENTS.app.cb}?**`);
        assert.equal(callbacks.at(-1).state, a.state);
        const q = new URLSearchParams({ client_id: CLIENTS.app.id, post_logout_redirect_uri: `${RP}/`, state: "bye" });
        await page.goto(`${PUBLIC}/end_session?${q}`);
        await page.click('button:has-text("ログアウトする")');
        await page.waitForURL(`${RP}/?state=bye`);
        // 認可要求のない画面は 'self' だけ
        const signup = await page.goto(`${PUBLIC}/signup`);
        assert.equal(signup.headers()["content-security-policy"].match(/form-action ([^;]*)/)[1], "'self'");
        assert.deepEqual(violations, []);
      } finally {
        page.off("console", onConsole);
      }
    });
  } finally {
    await ctx.close();
  }
  return { email, results };
}

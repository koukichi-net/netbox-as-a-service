// パスキー（WebAuthn）の操作：ログイン（ボタンと自動入力の候補）、本人確認、登録。
// パスキーに対応していないブラウザーでは、パスキーのボタンを出さない（パスワードのフォームだけで使える）。
(function () {
  "use strict";

  var csrf = document.body.getAttribute("data-csrf") || "";
  var supported = !!(window.PublicKeyCredential && navigator.credentials && navigator.credentials.get);

  document.querySelectorAll("[data-passkey-only]").forEach(function (el) {
    if (supported) el.hidden = false;
  });
  document.querySelectorAll("[data-passkey-unsupported]").forEach(function (el) {
    if (!supported) el.hidden = false;
  });
  if (!supported) return;

  // ---- base64url と ArrayBuffer ----
  function toBuf(s) {
    s = s.replace(/-/g, "+").replace(/_/g, "/");
    while (s.length % 4) s += "=";
    var bin = atob(s), out = new Uint8Array(bin.length);
    for (var i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out.buffer;
  }
  function toB64(buf) {
    if (!buf) return undefined;
    var bytes = new Uint8Array(buf), bin = "";
    for (var i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function creationOptions(o) {
    if (PublicKeyCredential.parseCreationOptionsFromJSON) return PublicKeyCredential.parseCreationOptionsFromJSON(o);
    var c = Object.assign({}, o);
    c.challenge = toBuf(o.challenge);
    c.user = Object.assign({}, o.user, { id: toBuf(o.user.id) });
    c.excludeCredentials = (o.excludeCredentials || []).map(function (d) { return Object.assign({}, d, { id: toBuf(d.id) }); });
    return c;
  }
  function requestOptions(o) {
    if (PublicKeyCredential.parseRequestOptionsFromJSON) return PublicKeyCredential.parseRequestOptionsFromJSON(o);
    var c = Object.assign({}, o);
    c.challenge = toBuf(o.challenge);
    c.allowCredentials = (o.allowCredentials || []).map(function (d) { return Object.assign({}, d, { id: toBuf(d.id) }); });
    return c;
  }
  function credentialJSON(cred) {
    if (typeof cred.toJSON === "function") {
      try { return cred.toJSON(); } catch (e) { /* 下の方法で組み立てる */ }
    }
    var r = cred.response, out = {
      id: cred.id, rawId: toB64(cred.rawId), type: cred.type,
      authenticatorAttachment: cred.authenticatorAttachment || undefined,
      clientExtensionResults: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {},
      response: { clientDataJSON: toB64(r.clientDataJSON) }
    };
    if (r.attestationObject) {
      out.response.attestationObject = toB64(r.attestationObject);
      if (r.getTransports) out.response.transports = r.getTransports();
    } else {
      out.response.authenticatorData = toB64(r.authenticatorData);
      out.response.signature = toB64(r.signature);
      out.response.userHandle = toB64(r.userHandle);
    }
    return out;
  }

  function post(url, body) {
    return fetch(url, {
      method: "POST", credentials: "same-origin", cache: "no-store",
      headers: { "Content-Type": "application/json", "Accept": "application/json", "X-CSRF-Token": csrf },
      body: JSON.stringify(body || {})
    }).then(function (res) {
      return res.json().catch(function () { return {}; }).then(function (data) {
        return { ok: res.ok, status: res.status, data: data };
      });
    });
  }

  function errorMessage(data) {
    return (data && data.error && data.error.message) || "うまくいきませんでした。しばらくしてから、もう一度お試しください。";
  }

  function domMessage(err, creating) {
    switch (err && err.name) {
      case "AbortError": return "";
      case "NotAllowedError": return "パスキーの操作が取り消されたか、時間切れになりました。";
      case "InvalidStateError": return creating ? "この端末のパスキーはすでに登録されています。" : "パスキーを使えませんでした。";
      case "SecurityError": return "このページではパスキーを使えません。";
      case "NotSupportedError": return "この端末ではパスキーを作れません。";
    }
    return "パスキーを使えませんでした。もう一度お試しください。";
  }

  function statusEl(scope) {
    return (scope && scope.querySelector("[data-passkey-status]")) || document.querySelector("[data-passkey-status]");
  }
  function showStatus(scope, text, tone) {
    var el = statusEl(scope);
    if (!el) return;
    el.textContent = text || "";
    el.hidden = !text;
    if (tone) el.setAttribute("data-tone", tone); else el.removeAttribute("data-tone");
  }

  function busy(btn, on) {
    btn.disabled = on;
    if (on) btn.setAttribute("aria-busy", "true"); else btn.removeAttribute("aria-busy");
  }

  // 同じページへの転送（#passkeys など）は、ハッシュを変えて読み直す
  function go(url) {
    var u = new URL(url, location.href);
    if (u.origin === location.origin && u.pathname === location.pathname && u.search === location.search) {
      location.hash = u.hash;
      location.reload();
      return;
    }
    location.assign(u.href);
  }

  function q(params) {
    return Object.keys(params).filter(function (k) { return params[k]; })
      .map(function (k) { return encodeURIComponent(k) + "=" + encodeURIComponent(params[k]); }).join("&");
  }

  // 認証（ログイン・本人確認）の一連。begin → navigator.credentials.get → finish
  function assert(beginURL, beginBody, finishURL, extra, mediation, signal) {
    return post(beginURL, beginBody).then(function (begin) {
      if (!begin.ok) return begin;
      var opts = { publicKey: requestOptions(begin.data.options.publicKey) };
      if (mediation) opts.mediation = mediation;
      if (signal) opts.signal = signal;
      return navigator.credentials.get(opts).then(function (cred) {
        return post(finishURL + "?" + q(Object.assign({ c: begin.data.ceremony }, extra)), credentialJSON(cred));
      });
    });
  }

  // ---- ログイン ----
  var loginBtn = document.querySelector("[data-passkey-login]");
  if (loginBtn) {
    var ar = loginBtn.getAttribute("data-ar") || "";
    var scope = loginBtn.closest(".card");
    var conditional = null;

    var finish = function (res) {
      if (res.ok && res.data.redirect) { go(res.data.redirect); return true; }
      showStatus(scope, errorMessage(res.data), "bad");
      return false;
    };

    var startConditional = function () {
      if (!PublicKeyCredential.isConditionalMediationAvailable) return;
      PublicKeyCredential.isConditionalMediationAvailable().then(function (ok) {
        if (!ok) return;
        conditional = new AbortController();
        assert("/passkeys/login/begin", { mediation: "conditional" }, "/passkeys/login/finish", { ar: ar }, "conditional", conditional.signal)
          .then(function (res) { if (!finish(res)) startConditional(); })
          .catch(function (err) {
            var m = domMessage(err, false);
            if (m && err.name !== "NotAllowedError") showStatus(scope, m, "bad");
          });
      }).catch(function () {});
    };

    loginBtn.addEventListener("click", function () {
      if (conditional) { conditional.abort(); conditional = null; }
      busy(loginBtn, true);
      showStatus(scope, "パスキーを選んでください…");
      assert("/passkeys/login/begin", {}, "/passkeys/login/finish", { ar: ar })
        .then(function (res) {
          if (!finish(res)) { busy(loginBtn, false); startConditional(); }
        })
        .catch(function (err) {
          busy(loginBtn, false);
          showStatus(scope, domMessage(err, false), "bad");
          startConditional();
        });
    });

    startConditional();
  }

  // ---- 本人確認 ----
  var reauthBtn = document.querySelector("[data-passkey-reauth]");
  if (reauthBtn) {
    var rscope = reauthBtn.closest(".card");
    reauthBtn.addEventListener("click", function () {
      busy(reauthBtn, true);
      showStatus(rscope, "パスキーで確認してください…");
      assert("/passkeys/reauth/begin", {}, "/passkeys/reauth/finish", { next: reauthBtn.getAttribute("data-next") || "" })
        .then(function (res) {
          if (res.ok && res.data.redirect) { go(res.data.redirect); return; }
          if (res.data && res.data.redirect) { go(res.data.redirect); return; }
          busy(reauthBtn, false);
          showStatus(rscope, errorMessage(res.data), "bad");
        })
        .catch(function (err) {
          busy(reauthBtn, false);
          showStatus(rscope, domMessage(err, false), "bad");
        });
    });
  }

  // ---- 登録 ----
  var regBtn = document.querySelector("[data-passkey-register]");
  if (regBtn) {
    var pscope = regBtn.closest(".panel");
    if (!navigator.credentials.create) { regBtn.hidden = true; }
    regBtn.addEventListener("click", function () {
      busy(regBtn, true);
      showStatus(pscope, "画面の案内に沿って、パスキーを作ってください…");
      post("/passkeys/register/begin", {}).then(function (begin) {
        if (!begin.ok) {
          if (begin.data && begin.data.redirect) { go(begin.data.redirect); return null; }
          throw { server: begin.data };
        }
        return navigator.credentials.create({ publicKey: creationOptions(begin.data.options.publicKey) }).then(function (cred) {
          return post("/passkeys/register/finish?" + q({ c: begin.data.ceremony }), credentialJSON(cred));
        });
      }).then(function (res) {
        if (!res) return;
        if (res.ok && res.data.redirect) { go(res.data.redirect); return; }
        if (res.data && res.data.redirect) { go(res.data.redirect); return; }
        busy(regBtn, false);
        showStatus(pscope, errorMessage(res.data), "bad");
      }).catch(function (err) {
        busy(regBtn, false);
        showStatus(pscope, err && err.server ? errorMessage(err.server) : domMessage(err, true), "bad");
      });
    });
  }
})();

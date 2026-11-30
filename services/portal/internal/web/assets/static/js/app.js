// 画面の小さな動き：状態の取り直し、ID（netbox_id、headscale_id）の空き確認、削除の確認、
// 作ったキーを見せた画面の URL の置き換え、コピー、タブの位置。
(function () {
  "use strict";

  // 取得の時間切れ。応答が来ないまま「確かめています」などで止まらないようにする。
  var FETCH_TIMEOUT = 10000;

  // JSON を取る。時間切れ（FETCH_TIMEOUT）で中断する。結果は Response（失敗のときは reject）。
  function getJSON(url) {
    var ctl = typeof AbortController === "function" ? new AbortController() : null;
    var timer = setTimeout(function () { if (ctl) ctl.abort(); }, FETCH_TIMEOUT);
    var req = fetch(url, {
      headers: { Accept: "application/json" }, credentials: "same-origin", cache: "no-store",
      signal: ctl ? ctl.signal : undefined,
    });
    var timeout = new Promise(function (_, reject) {
      // AbortController が無いブラウザーでも、時間切れで先に進める
      setTimeout(function () { reject(new Error("timeout")); }, FETCH_TIMEOUT + 100);
    });
    return Promise.race([req, timeout]).then(
      function (r) { clearTimeout(timer); return r; },
      function (e) { clearTimeout(timer); throw e; });
  }

  // 処理中の画面は 5 秒おきに状態を取り直し、変わっていたら読み直す。
  function startPolling() {
    var body = document.body;
    var url = body.getAttribute("data-poll-url");
    var sig = body.getAttribute("data-poll-sig");
    if (!url) return;
    var stopped = false;
    function tick() {
      if (stopped) return;
      if (document.hidden) { setTimeout(tick, 5000); return; }
      getJSON(url)
        .then(function (r) {
          // ログインが切れた・権限が外れたときは取り直しをやめ、画面を読み直してログインや案内の画面を出す。
          if (r.status === 401 || r.status === 403) { stopped = true; location.reload(); return null; }
          return r.ok ? r.json() : null;
        })
        .then(function (data) {
          if (!data) return;
          if (data.redirect) { location.href = data.redirect; stopped = true; return; }
          if (data.sig !== sig) { stopped = true; location.reload(); }
        })
        // 通信の失敗・時間切れ・5xx は、次の回にもう一度取る
        .catch(function () {})
        .then(function () { if (!stopped) setTimeout(tick, 5000); });
    }
    setTimeout(tick, 5000);
  }

  // 申請画面：入力に合わせてホスト名を表示し、規則と空きを確かめる。
  // 対象は data-check-url を持つ入力欄（NaaS は netbox_id、HaaS は headscale_id）。結果は「<id>-check」に出す。
  var ID_RE = /^[a-z0-9]+(-[a-z0-9]+)*$/;
  function setupIDCheck() {
    var input = document.querySelector("input[data-check-url]");
    if (!input) return;
    var preview = document.querySelector("[data-preview-id]");
    var check = document.getElementById(input.id + "-check");
    var text = check.querySelector("[data-check-text]");
    var retry = check.querySelector("[data-check-retry]");
    var base = input.getAttribute("data-check-url");
    var timer = null;
    var seq = 0;
    // ログインが切れたと分かったら、ログインし直すまで問い合わせずに、その旨を出し続ける。
    var expired = false;

    function show(state) {
      check.setAttribute("data-state", state);
      text.textContent = state === "idle" ? "" : (check.getAttribute("data-msg-" + state) || "");
    }

    function run() {
      var v = input.value.trim().toLowerCase();
      preview.textContent = v;
      if (v === "") { show("idle"); return; }
      if (v.length < 3 || v.length > 30 || !ID_RE.test(v)) {
        // 打ち始めの短い入力ではまだ指摘しない
        show(v.length < 3 && ID_RE.test(v) ? "idle" : "invalid_format");
        return;
      }
      var my = ++seq;
      clearTimeout(timer);
      if (expired) { show("unauthenticated"); return; }
      show("checking");
      timer = setTimeout(function () {
        getJSON(base + encodeURIComponent(v))
          .then(function (r) {
            // 401・403：ログインが切れた（auth でログアウトした、など）。
            if (r.status === 401 || r.status === 403) { expired = true; return { state: "unauthenticated" }; }
            if (!r.ok) return { state: "error" };
            return r.json().then(function (d) {
              return { state: d.available ? "available" : (d.reason || "error") };
            });
          })
          .catch(function () { return { state: "error" }; })
          .then(function (res) {
            if (my !== seq) return;
            // 知らない理由は「確かめられませんでした」にする（文言の無い状態で止まらないように）
            show(res.state === "idle" || check.hasAttribute("data-msg-" + res.state) ? res.state : "error");
          });
      }, 300);
    }

    if (retry) retry.addEventListener("click", function () { run(); input.focus(); });

    input.addEventListener("input", function () {
      var pos = input.selectionStart;
      var lower = input.value.toLowerCase();
      if (lower !== input.value) {
        input.value = lower;
        try { input.setSelectionRange(pos, pos); } catch (e) {}
      }
      run();
    });
    if (input.value) run();
  }

  // 削除：netbox_id を打ち込むまでボタンを押せないようにする（サーバーでも確かめる）。
  function setupConfirm() {
    var forms = document.querySelectorAll("form[data-confirm]");
    Array.prototype.forEach.call(forms, function (form) {
      var want = form.getAttribute("data-confirm");
      var input = form.querySelector("[data-confirm-input]");
      var button = form.querySelector("[data-confirm-button]");
      function sync() { button.disabled = input.value.trim() !== want; }
      input.addEventListener("input", sync);
      sync();
    });
  }

  // 作ったキーを一度だけ見せた画面（POST の応答）は、アドレスバーを一覧の URL に置き換える。
  // 読み直したときに同じ POST を送り直さず、キーの無い画面を開くようにする。
  function setupReplaceURL() {
    var url = document.body.getAttribute("data-replace-url");
    if (url && window.history && history.replaceState) history.replaceState(null, "", url);
  }

  // コピーのボタン：data-copy に書いた id の要素の文字をクリップボードに入れる。
  function setupCopy() {
    var buttons = document.querySelectorAll("button[data-copy]");
    Array.prototype.forEach.call(buttons, function (btn) {
      var target = document.getElementById(btn.getAttribute("data-copy"));
      if (!target || !navigator.clipboard) { btn.hidden = true; return; }
      btn.hidden = false;
      var label = btn.textContent;
      btn.addEventListener("click", function () {
        navigator.clipboard.writeText(target.textContent.trim()).then(function () {
          btn.textContent = btn.getAttribute("data-copied") || label;
          setTimeout(function () { btn.textContent = label; }, 2000);
        }, function () {});
      });
    });
  }

  // 横に並べたタブが画面に収まらないとき、いまのタブが見える位置まで送り、
  // 隠れている側があることを端の薄い影で見せる（.tabs-wrap に has-before・has-after を付ける）。
  function setupTabs() {
    var nav = document.querySelector(".tabs");
    if (!nav) return;
    var wrap = nav.parentNode;
    var cur = nav.querySelector('[aria-current="page"]');
    if (cur && nav.scrollWidth > nav.clientWidth) {
      nav.scrollLeft = Math.max(0, cur.offsetLeft - (nav.clientWidth - cur.offsetWidth) / 2);
    }
    function edges() {
      var more = nav.scrollWidth - nav.clientWidth;
      wrap.classList.toggle("has-before", more > 1 && nav.scrollLeft > 1);
      wrap.classList.toggle("has-after", more > 1 && nav.scrollLeft < more - 1);
    }
    nav.addEventListener("scroll", edges, { passive: true });
    window.addEventListener("resize", edges);
    edges();
  }

  // 送信ボタンの二度押しを防ぐ。
  function setupSubmitOnce() {
    document.addEventListener("submit", function (e) {
      var form = e.target;
      if (form.method && form.method.toLowerCase() !== "post") return;
      var btn = form.querySelector('button[type="submit"]');
      if (!btn) return;
      setTimeout(function () { btn.disabled = true; }, 0);
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    setupReplaceURL();
    startPolling();
    setupIDCheck();
    setupConfirm();
    setupCopy();
    setupTabs();
    setupSubmitOnce();
  });
})();

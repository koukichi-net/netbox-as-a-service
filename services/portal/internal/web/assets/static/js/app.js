// 画面の小さな動き：状態の取り直し、netbox_id の空き確認、削除の確認。
(function () {
  "use strict";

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
      fetch(url, { headers: { Accept: "application/json" }, credentials: "same-origin", cache: "no-store" })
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
        .catch(function () {})
        .then(function () { if (!stopped) setTimeout(tick, 5000); });
    }
    setTimeout(tick, 5000);
  }

  // 申請画面：入力に合わせてホスト名を表示し、規則と空きを確かめる。
  var ID_RE = /^[a-z0-9]+(-[a-z0-9]+)*$/;
  function setupNetboxID() {
    var input = document.getElementById("netbox_id");
    if (!input) return;
    var preview = document.querySelector("[data-preview-id]");
    var check = document.getElementById("netbox_id-check");
    var text = check.querySelector("[data-check-text]");
    var base = input.getAttribute("data-check-url");
    var timer = null;
    var seq = 0;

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
      show("checking");
      var my = ++seq;
      clearTimeout(timer);
      timer = setTimeout(function () {
        fetch(base + encodeURIComponent(v), { headers: { Accept: "application/json" }, credentials: "same-origin" })
          .then(function (r) { return r.ok ? r.json() : Promise.reject(r.status); })
          .then(function (d) {
            if (my !== seq) return;
            show(d.available ? "available" : (d.reason || "error"));
          })
          .catch(function () { if (my === seq) show("error"); });
      }, 300);
    }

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
    startPolling();
    setupNetboxID();
    setupConfirm();
    setupSubmitOnce();
  });
})();

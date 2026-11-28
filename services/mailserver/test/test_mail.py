"""notifier → mailserver → Mailpit と流し、DKIM の署名を print-dns の公開鍵で検証する。

内部網（RELAY_NETWORKS）の中で動かす。/work/dns.zone に print-dns の出力を置いておくこと。
"""
import email
import email.policy
import json
import re
import smtplib
import sys
import time
import urllib.error
import urllib.request

import dkim

NOTIFIER = "http://notifier:8080"
MAILPIT = "http://mailpit:8025"
TOKEN = "integration-token"
READONLY_TOKEN = "integration-readonly"
DOMAIN = "iikanzi.com"
SELECTOR = "naas1"
ENVELOPE_FROM = "bounce@naas.iikanzi.com"
failures = []


def check(cond, msg):
    print(("ok   " if cond else "FAIL ") + msg)
    if not cond:
        failures.append(msg)


def http(method, url, body=None, token=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def mailpit_list():
    _, raw = http("GET", MAILPIT + "/api/v1/messages?limit=200")
    return json.loads(raw)["messages"]


def wait(what, cond, timeout=60):
    end = time.time() + timeout
    while time.time() < end:
        v = cond()
        if v:
            return v
        time.sleep(0.5)
    raise SystemExit(f"FAIL 待ちきれませんでした: {what}")


# ---- print-dns の出力から DKIM の TXT を取り出す ----
zone = open("/work/dns.zone", encoding="utf-8").read()
dkim_txt = None
for line in zone.splitlines():
    if line.startswith(";"):
        continue
    if line.startswith(f"{SELECTOR}._domainkey.{DOMAIN}."):
        dkim_txt = "".join(re.findall(r'"([^"]*)"', line))
check(dkim_txt is not None and dkim_txt.startswith("v=DKIM1; k=rsa; p=MII"), "print-dns が DKIM の TXT を出している")
for name, want in [
    (f"{DOMAIN}.", "v=spf1 ip4:192.0.2.10 -all"),
    ("naas.iikanzi.com.", "v=spf1 ip4:192.0.2.10 -all"),
    (f"_dmarc.{DOMAIN}.", "v=DMARC1; p=quarantine; adkim=s; aspf=r"),
]:
    check(re.search(rf'^{re.escape(name)}\s+\d+\s+IN\s+TXT\s+"{re.escape(want)}"$', zone, re.M) is not None, f"print-dns: {name} TXT {want}")
check(re.search(r"^naas\.iikanzi\.com\.\s+\d+\s+IN\s+MX\s+10 mail\.naas\.iikanzi\.com\.$", zone, re.M) is not None, "print-dns: MX")
check(re.search(r"^mail\.naas\.iikanzi\.com\.\s+\d+\s+IN\s+A\s+192\.0\.2\.10$", zone, re.M) is not None, "print-dns: A")
check("10.2.0.192.in-addr.arpa" in zone, "print-dns: PTR の案内")


def dns_from_print_dns(name, timeout=5):
    n = name.decode() if isinstance(name, bytes) else name
    if n.rstrip(".").lower() == f"{SELECTOR}._domainkey.{DOMAIN}":
        return dkim_txt.encode()
    return None


# ---- 外部網からのテストで受けたものが Mailpit に流れていないこと（バウンスは捨てる） ----
leaked = [m for m in mailpit_list() if any(t["Address"].lower() in ("bounce@naas.iikanzi.com", "victim@example.com") for t in m["To"])]
check(not leaked, f"外部から受けたバウンスや中継の試みは Mailpit に届いていない（{len(leaked)} 通）")

# ---- notifier から全テンプレートを送る ----
http("DELETE", MAILPIT + "/api/v1/messages")
samples = {
    "verify_email": {"name": "山田 太郎", "verify_url": "https://naas.example.com/verify?token=abc"},
    "password_reset": {"name": "山田 太郎", "reset_url": "https://naas.example.com/reset?token=def"},
    "passkey_changed": {"name": "山田 太郎", "action": "added", "passkey_name": "家の iPhone",
                        "account_url": "https://id.example.com/account", "brand_name": "iikanzi ID"},
    "request_received": {"name": "山田 太郎", "netbox_id": "lab-01", "fqdn": "lab-01.naas.example.com"},
    "admin_new_request": {"netbox_id": "lab-01", "requester_email": "taro@example.com", "admin_url": "https://naas.example.com:8443/instances/x"},
    "request_rejected": {"name": "山田 太郎", "netbox_id": "lab-01", "reason": "用途を教えてください。\n再申請をお待ちしています。"},
    "instance_ready": {"name": "山田 太郎", "netbox_id": "lab-01", "url": "https://lab-01.naas.example.com", "admin_username": "admin", "admin_password": "Xy7-pQ2r-Lm9s"},
    "instance_deleted": {"name": "山田 太郎", "netbox_id": "lab-01"},
}
wait("notifier の readyz", lambda: http("GET", NOTIFIER + "/readyz")[0] == 200)
stamp = str(int(time.time()))
for tpl, data in samples.items():
    code, raw = http("POST", NOTIFIER + "/v1/messages", {
        "template": tpl, "to": f"{tpl.replace('_', '-')}@example.com", "data": data, "idempotency_key": f"ms-{stamp}-{tpl}",
    }, TOKEN)
    check(code == 202, f"notifier が {tpl} を受け付ける（{code}）")

n = len(samples)
msgs = wait(f"{n} 通が Mailpit に届く", lambda: (lambda l: l if len(l) >= n else None)(mailpit_list()))
check(len(msgs) == n, f"Mailpit に {n} 通（{len(msgs)}）")

for s in msgs:
    _, detail = http("GET", f"{MAILPIT}/api/v1/message/{s['ID']}")
    detail = json.loads(detail)
    _, raw = http("GET", f"{MAILPIT}/api/v1/message/{s['ID']}/raw")
    to = s["To"][0]["Address"]
    label = to.split("@")[0]

    check(detail["ReturnPath"] == ENVELOPE_FROM, f"{label}: Return-Path（エンベロープ From）が {ENVELOPE_FROM}（{detail['ReturnPath']}）")
    check(detail["From"]["Address"] == "naas-admin@iikanzi.com" and detail["From"]["Name"] == "NetBox as a Service", f"{label}: ヘッダーの From")
    check(any("぀" <= ch <= "ヿ" for ch in detail["Subject"]), f"{label}: 件名が日本語で読める（{detail['Subject']}）")
    if label == "passkey-changed":
        check("iikanzi ID" in detail["Text"] and "iikanzi ID" in detail["HTML"], f"{label}: brand_name が本文と外枠に出る")

    msg = email.message_from_bytes(raw, policy=email.policy.compat32)
    sigs = msg.get_all("DKIM-Signature") or []
    check(len(sigs) == 1, f"{label}: DKIM-Signature が 1 つ（{len(sigs)}）")
    if not sigs:
        continue
    tags = {}
    for part in re.sub(r"\s+", "", sigs[0]).split(";"):
        if "=" in part:
            k, v = part.split("=", 1)
            tags[k] = v
    h = [x.lower() for x in tags.get("h", "").split(":")]
    check(tags.get("d") == DOMAIN, f"{label}: d={tags.get('d')}")
    check(tags.get("s") == SELECTOR, f"{label}: s={tags.get('s')}")
    check(tags.get("a") == "rsa-sha256", f"{label}: a={tags.get('a')}")
    check(tags.get("c") == "relaxed/relaxed", f"{label}: c={tags.get('c')}")
    check("from" in h, f"{label}: h に from を含む")
    check(h.count("from") >= 2, f"{label}: from を重ねて署名（oversign）している（h={tags.get('h')}）")

    ok = dkim.verify(raw, dnsfunc=dns_from_print_dns)
    check(ok, f"{label}: print-dns の公開鍵で DKIM の署名を検証できる")

    # 対照：件名を書き換えたら検証に失敗すること（検証が実際に効いていることの確認）
    tampered = re.sub(rb"(?m)^Subject: ", b"Subject: =?UTF-8?B?5pS56Kmy?= ", raw, count=1)
    check(not dkim.verify(tampered, dnsfunc=dns_from_print_dns), f"{label}: 件名を改ざんすると検証に失敗する")
    # 対照：From を後から足しても（oversign により）検証に失敗すること
    added = b"From: attacker@example.org\r\n" + raw
    check(not dkim.verify(added, dnsfunc=dns_from_print_dns), f"{label}: From を足すと検証に失敗する")

# ---- 許可していないホストの URL は受け付けない。参照用のトークンでは送れない ----
code, raw = http("POST", NOTIFIER + "/v1/messages", {
    "template": "verify_email", "to": "evil@example.com", "data": {"name": "x", "verify_url": "https://evil.example.org/verify"},
    "idempotency_key": f"ms-{stamp}-evil",
}, TOKEN)
check(code == 422 and b"data.verify_url" in raw, f"許可していないホストの URL は 422（{code}）")
code, _ = http("POST", NOTIFIER + "/v1/messages", {
    "template": "instance_deleted", "to": "ro@example.com", "data": samples["instance_deleted"], "idempotency_key": f"ms-{stamp}-ro",
}, READONLY_TOKEN)
check(code == 403, f"参照用のトークンでは送れない（{code}）")
code, _ = http("GET", NOTIFIER + "/v1/messages", token=READONLY_TOKEN)
check(code == 200, f"参照用のトークンで一覧が読める（{code}）")

# ---- 内部網からは任意の宛先へ中継できる（RELAYHOST 経由で Mailpit に届く） ----
with smtplib.SMTP("mailserver", 25, local_hostname="tester.internal", timeout=20) as s:
    s.ehlo()
    s.sendmail(ENVELOPE_FROM, ["someone@example.net"],
               b"From: NetBox as a Service <naas-admin@iikanzi.com>\r\nTo: someone@example.net\r\n"
               b"Subject: relay test\r\nMessage-ID: <relay-test@iikanzi.com>\r\n\r\nhello\r\n")
wait("内部網からの中継が届く", lambda: any(m["To"][0]["Address"] == "someone@example.net" for m in mailpit_list()))
check(True, "内部網からの中継は受け付けて送る")

# ---- エンベロープ From は、送る側が何を指定しても BOUNCE_ADDRESS に書き換わる（ヘッダーの From は変わらない） ----
with smtplib.SMTP("mailserver", 25, local_hostname="tester.internal", timeout=20) as s:
    s.ehlo()
    s.sendmail("other-service@example.org", ["rewrite@example.net"],
               b"From: NetBox as a Service <naas-admin@iikanzi.com>\r\nTo: rewrite@example.net\r\n"
               b"Subject: envelope rewrite test\r\nMessage-ID: <rewrite-test@iikanzi.com>\r\n\r\nhello\r\n")
got = wait("エンベロープ From を書き換えたメールが届く",
           lambda: next((m for m in mailpit_list() if m["To"][0]["Address"] == "rewrite@example.net"), None))
_, detail = http("GET", f"{MAILPIT}/api/v1/message/{got['ID']}")
detail = json.loads(detail)
check(detail["ReturnPath"] == ENVELOPE_FROM,
      f"エンベロープ From（other-service@example.org）が {ENVELOPE_FROM} に書き換わる（{detail['ReturnPath']}）")
check(detail["From"]["Address"] == "naas-admin@iikanzi.com", f"ヘッダーの From は変わらない（{detail['From']['Address']}）")

if failures:
    print(f"\n{len(failures)} 件失敗しました")
    sys.exit(1)
print("\nnotifier → mailserver → Mailpit：すべて合格（DKIM の検証を含む）")

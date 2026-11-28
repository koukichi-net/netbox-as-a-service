"""外部扱いの網（RELAY_NETWORKS の外）から mailserver に接続して、受け付ける宛先を確かめる。

- BOUNCE_ADDRESS 宛ては受け取る（中で捨てられる）
- それ以外（外部ドメイン、MAIL_DOMAIN、BOUNCE_ADDRESS と同じドメインの別の宛先）は拒否する

使い方: relay_denied.py [ホスト名] [--no-bounce]
  --no-bounce は BOUNCE_ADDRESS を設定していない mailserver 向け。バウンスの宛先も拒否されることを確かめる。
"""
import smtplib
import sys

args = [a for a in sys.argv[1:] if not a.startswith("--")]
HOST = args[0] if args else "mailserver"
NO_BOUNCE = "--no-bounce" in sys.argv
BOUNCE = "bounce@naas.iikanzi.com"
failures = []


def check(cond, msg):
    print(("ok   " if cond else "FAIL ") + msg)
    if not cond:
        failures.append(msg)


def rcpt(sender, rcpt_to):
    with smtplib.SMTP(HOST, 25, local_hostname="outside.example.org", timeout=20) as s:
        s.ehlo()
        code, _ = s.mail(sender)
        if code != 250:
            return code, b"MAIL FROM rejected"
        return s.rcpt(rcpt_to)


# 外部ドメイン宛て（オープンリレーになっていないこと）
for sender in ["attacker@example.org", "", "naas-admin@iikanzi.com", BOUNCE]:
    for to in ["victim@example.com", "naas-admin@iikanzi.com", "other@naas.iikanzi.com", "postmaster@naas.iikanzi.com", "x@mail.naas.iikanzi.com"]:
        code, resp = rcpt(sender, to)
        check(code >= 500, f"外部から MAIL FROM:<{sender}> RCPT TO:<{to}> は拒否される → {code} {resp.decode(errors='replace')}")

if NO_BOUNCE:
    # BOUNCE_ADDRESS が未設定なら、外からは何も受け取らない
    for sender in ["", "attacker@example.org"]:
        for to in [BOUNCE, BOUNCE.upper(), "victim@example.com"]:
            code, resp = rcpt(sender, to)
            check(code >= 500, f"BOUNCE_ADDRESS なし：MAIL FROM:<{sender}> RCPT TO:<{to}> は拒否される → {code} {resp.decode(errors='replace')}")
    if failures:
        print(f"\n{len(failures)} 件失敗しました")
        sys.exit(1)
    print("\nBOUNCE_ADDRESS なしの外部網からの検査：すべて合格")
    sys.exit(0)

# BOUNCE_ADDRESS 宛ては受け取る（大文字でも同じ）
bounce = (
    "From: Mail Delivery System <MAILER-DAEMON@mx.example.net>\r\n"
    f"To: {BOUNCE}\r\n"
    "Subject: Undelivered Mail Returned to Sender\r\n"
    "Message-ID: <relay-denied-test-bounce@mx.example.net>\r\n"
    "\r\n"
    "This is a test bounce from the outside network.\r\n"
)
for to in [BOUNCE, BOUNCE.upper()]:
    with smtplib.SMTP(HOST, 25, local_hostname="mx.example.net", timeout=20) as s:
        s.ehlo()
        s.mail("")  # バウンスは空のエンベロープ From で届く
        code, resp = s.rcpt(to)
        check(code == 250, f"外部から RCPT TO:<{to}> は受け付ける → {code} {resp.decode(errors='replace')}")
        if code == 250:
            code, resp = s.data(bounce.encode())
            check(code == 250, f"バウンスの本文を受け付ける → {code}")

# 同じセッションで、受け付ける宛先と拒否される宛先を混ぜても、外部宛ては通らない
with smtplib.SMTP(HOST, 25, local_hostname="mx.example.net", timeout=20) as s:
    s.ehlo()
    s.mail("")
    c1, _ = s.rcpt(BOUNCE)
    c2, _ = s.rcpt("victim@example.com")
    check(c1 == 250 and c2 >= 500, f"混在：bounce={c1}、外部={c2}")
    s.rset()

if failures:
    print(f"\n{len(failures)} 件失敗しました")
    sys.exit(1)
print("\n外部網からの中継の検査：すべて合格")

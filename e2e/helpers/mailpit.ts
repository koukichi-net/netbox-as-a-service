import { expect } from "@playwright/test";
import { MAILPIT_URL } from "./env";

// Mailpit の API で、宛先とテンプレート（notifier が付ける X-NaaS-Template）からメールを探す。
export type Mail = { id: string; subject: string; text: string; to: string[] };

type Summary = { ID: string; Subject: string; To: { Address: string }[] };

async function getJSON<T>(path: string): Promise<T> {
  const r = await fetch(MAILPIT_URL + path);
  if (!r.ok) throw new Error(`mailpit ${path}: ${r.status}`);
  return (await r.json()) as T;
}

async function templateOf(id: string): Promise<string> {
  const h = await getJSON<Record<string, string[]>>(`/api/v1/message/${id}/headers`);
  return (h["X-Naas-Template"] ?? h["X-NaaS-Template"] ?? [""])[0];
}

export async function findMails(to: string, template: string): Promise<Mail[]> {
  const q = encodeURIComponent(`to:"${to}"`);
  const list = await getJSON<{ messages: Summary[] }>(`/api/v1/search?query=${q}&limit=50`);
  const out: Mail[] = [];
  for (const m of list.messages ?? []) {
    if (!m.To.some((a) => a.Address.toLowerCase() === to.toLowerCase())) continue;
    if ((await templateOf(m.ID)) !== template) continue;
    const full = await getJSON<{ Text: string }>(`/api/v1/message/${m.ID}`);
    out.push({ id: m.ID, subject: m.Subject, text: full.Text, to: m.To.map((a) => a.Address) });
  }
  return out;
}

// 条件に合うメールが届くまで待つ（新しいものから順に返る）。
export async function waitForMail(
  to: string,
  template: string,
  opts: { contains?: string; timeout?: number } = {},
): Promise<Mail> {
  let found: Mail | undefined;
  await expect
    .poll(
      async () => {
        const ms = await findMails(to, template);
        found = ms.find((m) => !opts.contains || m.text.includes(opts.contains));
        return Boolean(found);
      },
      { timeout: opts.timeout ?? 30_000, intervals: [500, 1000, 2000], message: `${template} → ${to}` },
    )
    .toBe(true);
  return found!;
}

// 本文から、パスを含む URL を取り出す（例 "/verify?token="）。
export function linkIn(text: string, pathPart: string): string {
  const re = new RegExp(`https?://\\S*${pathPart.replace(/[?]/g, "\\?")}\\S*`);
  const m = text.match(re);
  if (!m) throw new Error(`リンクが見つかりません: ${pathPart}`);
  return m[0];
}

// instance_ready の本文から URL のあとに続く 2 つの値（ユーザー名と初期パスワード）を取り出す。
// 見出しの文言に頼らず、「：」で終わらない行を値とみなす。
export function credentialsIn(text: string, url: string): { username: string; password: string } {
  const lines = text.split(/\r?\n/).map((l) => l.trim()).filter(Boolean);
  const i = lines.findIndex((l) => l.replace(/\/$/, "") === url.replace(/\/$/, ""));
  if (i < 0) throw new Error("URL の行が見つかりません");
  const values = lines.slice(i + 1).filter((l) => !/[：:]$/.test(l));
  if (values.length < 2) throw new Error("ユーザー名と初期パスワードが見つかりません");
  return { username: values[0], password: values[1] };
}

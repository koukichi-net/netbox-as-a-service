import { readFileSync } from "node:fs";
import { join } from "node:path";

// 接続先。既定は開発環境（compose.dev.yaml、プロジェクト naas-dev）。
export const USER_URL = process.env.E2E_USER_URL ?? "http://naas.localhost:8080";
export const ADMIN_URL = process.env.E2E_ADMIN_URL ?? "http://naas.localhost:8081";
// ID 基盤（auth）の公開 URL。登録・ログイン・アカウントの画面はここにある。
export const ID_URL = process.env.E2E_ID_URL ?? "http://id.localhost:8080";
export const MAILPIT_URL = process.env.E2E_MAILPIT_URL ?? "http://localhost:8025";
export const BASE_DOMAIN = process.env.E2E_BASE_DOMAIN ?? "naas.localhost";
export const TENANT_PORT = process.env.E2E_TENANT_PORT ?? "8080";
export const ADMIN_EMAIL = process.env.E2E_ADMIN_EMAIL ?? "admin@naas.localhost";

const repoRoot = join(__dirname, "..", "..");

// 管理者のパスワードは秘密ファイルから読む（値は出力しない）。
export function adminPassword(): string {
  if (process.env.E2E_ADMIN_PASSWORD) return process.env.E2E_ADMIN_PASSWORD;
  return readFileSync(join(repoRoot, "secrets", "dev", "bootstrap_admin_password"), "utf8").trim();
}

export function tenantURL(netboxId: string): string {
  return `http://${netboxId}.${BASE_DOMAIN}:${TENANT_PORT}`;
}

// 乱数つきの名前。netbox_id の規則（小文字英数字とハイフン、30 文字以内）を満たす。
export function rand(n = 6): string {
  return Math.random().toString(36).slice(2, 2 + n).padEnd(n, "0");
}

export function newNetboxId(prefix = "e2e"): string {
  return `${prefix}-${rand(8)}`;
}

export function newEmail(tag: string): string {
  return `e2e-${tag}-${Date.now().toString(36)}${rand(4)}@example.com`;
}

// ---- HaaS（Headscale as a Service。docs/haas-design.md）----
// 利用者ポータルと、テナントの Headscale の公開 URL（開発は http と 8080 番）。
export const HAAS_URL = process.env.E2E_HAAS_URL ?? "http://haas.localhost:8080";
export const HAAS_BASE_DOMAIN = process.env.E2E_HAAS_BASE_DOMAIN ?? "haas.localhost";

export function haasTenantURL(headscaleId: string): string {
  return `http://${headscaleId}.${HAAS_BASE_DOMAIN}:${TENANT_PORT}`;
}

// headscale_id の規則は netbox_id と同じ。
export function newHeadscaleId(prefix = "hs"): string {
  return `${prefix}-${rand(8)}`;
}

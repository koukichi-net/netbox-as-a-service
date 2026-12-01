package web

import "testing"

// 画面のポーリング、ヘルスチェック、静的ファイルには span を作らない（docs/otel-design.md 3.2）。
func TestSkipSpan(t *testing.T) {
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /static/", "/", "GET /instances/status",
		"GET /instances/{id}/status", "GET /haas/instances/{id}/status", "GET /haas/jobs/status"} {
		if !skipSpan(p) {
			t.Errorf("%q に span を作ってしまう", p)
		}
	}
	for _, p := range []string{"GET /instances", "GET /instances/{id}", "POST /instances/{id}/delete",
		"GET /{$}", "GET /api/netbox-ids/{id}"} {
		if skipSpan(p) {
			t.Errorf("%q に span を作らない", p)
		}
	}
}

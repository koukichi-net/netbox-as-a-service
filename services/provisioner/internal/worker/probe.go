package worker

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/stack"
)

// NewHTTPProbe は TRAEFIK_PROBE_URL に Host ヘッダーを付けて /login/ を叩き、200 が返るまで待つ関数を返す。
// mcp が真なら、続けて MCP サーバーの経路（GET /mcp。トークンなしなので MCP サーバーの 401）も待つ。
// https の場合は SNI に FQDN を使い、証明書は検証しない（経路が通ったかを確かめるのが目的のため）。
func NewHTTPProbe(probeURL string) func(ctx context.Context, fqdn string, mcp bool) error {
	return func(ctx context.Context, fqdn string, mcp bool) error {
		if err := probePath(ctx, probeURL, fqdn, "/login/", http.StatusOK); err != nil {
			return err
		}
		if mcp {
			return probePath(ctx, probeURL, fqdn, stack.MCPPath, http.StatusUnauthorized)
		}
		return nil
	}
}

// probePath は path が want を返すまで 2 秒おきに試す。
func probePath(ctx context.Context, probeURL, fqdn, path string, want int) error {
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{ServerName: fqdn, InsecureSkipVerify: true}, //nolint:gosec // 経路の確認だけに使う
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		// リダイレクトは追わない（https への転送などでは経路が通ったことにならない）
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	last := "no response"
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL+path, nil)
		if err != nil {
			return err
		}
		req.Host = fqdn
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode == want {
				return nil
			}
			last = fmt.Sprintf("status %d", resp.StatusCode)
		} else {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s%s did not return %d for Host %s (last: %s)", probeURL, path, want, fqdn, last)
		case <-time.After(2 * time.Second):
		}
	}
}

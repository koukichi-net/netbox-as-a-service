package stack

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"text/template"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

// HeadscaleImage は公式の Headscale（ghcr.io/juanfont/headscale）。タグと multi-arch の digest（index）で固定する
// （linux/amd64 と linux/arm64 がある）。正本は headscale-image.txt の 1 行で、make も同じファイルを読んで先に pull する。
// 上げるときは、Headscale がマイナー版の飛び越しと格下げを拒むことに注意する（docs/haas-design.md 3.4。1.0 では扱わない）
//
//go:embed headscale-image.txt
var headscaleImageFile string

var HeadscaleImage = strings.TrimSpace(headscaleImageFile)

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"q":  yamlQuote,
	"cq": composeQuote,
}).ParseFS(templateFS, "templates/*.tmpl"))

// yamlQuote は値を YAML の二重引用符の文字列にする（JSON の文字列は YAML としても正しい）。
func yamlQuote(v any) (string, error) {
	b, err := json.Marshal(fmt.Sprint(v))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// composeQuote は compose ファイル用。compose は $ を変数展開するので、$$ にして文字どおりに渡す。
func composeQuote(v any) (string, error) {
	return yamlQuote(strings.ReplaceAll(fmt.Sprint(v), "$", "$$"))
}

// Limits はサービス 1 つ分の資源の上限。
type Limits struct {
	Mem            string // mem_limit（上限）
	MemReservation string // mem_reservation（目安。空なら付けない）
	MemSwap        string // memswap_limit（メモリとスワップの合計。空なら付けない）
	CPUs           string
	Pids           int
}

type ComposeData struct {
	Project     string
	HeadscaleID string
	Image       string
	TenantLabel string
	// ConfigHash は config.yaml の sha256。ラベルに入れ、設定が変わったら compose にコンテナを作り直させる
	ConfigHashLabel string
	ConfigHash      string
	EdgeNetwork     string
	EdgeAlias       string
	Subnet          string
	StateVolume     string
	ConfigSubpath   string
	Limits          Limits
	UID             int
	Service         string
	ConfigMountDir  string
	DataDir         string
	SocketDir       string
}

type Params struct {
	HeadscaleID string
	Image       string // イメージ ID（sha256:…）。compose はこれで固定し、取得しない
	ConfigHash  string
	EdgeNetwork string
	Subnet      string
	// StateVolume は STATE_DIR をマウントしている名前付きボリューム。テナントのコンテナは、その中の
	// <headscale_id>/config だけを読み取り専用でマウントする（バインドマウントを使わない）
	StateVolume string
	Limits      Limits
}

var (
	hashRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	imageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:@-]*$`)
	memRe   = regexp.MustCompile(`^[0-9]+[bkmg]?$`)
	cpusRe  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

func NewComposeData(p Params) (*ComposeData, error) {
	if err := ValidateHeadscaleID(p.HeadscaleID); err != nil {
		return nil, err
	}
	if !imageRe.MatchString(p.Image) {
		return nil, fmt.Errorf("invalid image %q", p.Image)
	}
	if !hashRe.MatchString(p.ConfigHash) {
		return nil, fmt.Errorf("invalid config hash %q", p.ConfigHash)
	}
	if !nameRe.MatchString(p.EdgeNetwork) || !nameRe.MatchString(p.StateVolume) {
		return nil, fmt.Errorf("invalid network or volume name")
	}
	if pre, err := netip.ParsePrefix(p.Subnet); err != nil || !pre.Addr().Is4() || pre.Masked() != pre {
		return nil, fmt.Errorf("invalid subnet %q", p.Subnet)
	}
	l := p.Limits
	if !memRe.MatchString(l.Mem) || (l.MemReservation != "" && !memRe.MatchString(l.MemReservation)) ||
		(l.MemSwap != "" && !memRe.MatchString(l.MemSwap)) || !cpusRe.MatchString(l.CPUs) || l.Pids <= 0 {
		return nil, fmt.Errorf("headscale: resource limits are required")
	}
	return &ComposeData{
		Project:         ProjectName(p.HeadscaleID),
		HeadscaleID:     p.HeadscaleID,
		Image:           p.Image,
		TenantLabel:     TenantLabel,
		ConfigHashLabel: ConfigHashLabel,
		ConfigHash:      p.ConfigHash,
		EdgeNetwork:     p.EdgeNetwork,
		EdgeAlias:       EdgeAlias(p.HeadscaleID),
		Subnet:          p.Subnet,
		StateVolume:     p.StateVolume,
		ConfigSubpath:   ConfigSubpath(p.HeadscaleID),
		Limits:          l,
		UID:             HeadscaleUID,
		Service:         HeadscaleService,
		ConfigMountDir:  ConfigMountDir,
		DataDir:         DataDir,
		SocketDir:       SocketDir,
	}, nil
}

func RenderCompose(d *ComposeData) ([]byte, error) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "compose.yaml.tmpl", d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type TraefikData struct {
	Name        string
	Rule        string
	Entrypoint  string
	TLS         bool
	Middlewares []string
	ServerURL   string
}

// TraefikParams はテナントの Traefik の設定を描くための値。
type TraefikParams struct {
	HeadscaleID string
	FQDN        string
	Entrypoint  string
	TLS         bool // ルーターに tls: {} を付けるか（TRAEFIK_TLS）
	// Middlewares はルーターに付けるミドルウェア（既定は deploy/traefik/haas.*.yml の haas-tenant-headers@file）
	Middlewares []string
}

var middlewareRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(@[a-z]+)?$`)

func NewTraefikData(p TraefikParams) (*TraefikData, error) {
	if err := ValidateHeadscaleID(p.HeadscaleID); err != nil {
		return nil, err
	}
	for _, m := range p.Middlewares {
		if !middlewareRe.MatchString(m) {
			return nil, fmt.Errorf("invalid middleware name %q", m)
		}
	}
	return &TraefikData{
		Name: RouterName(p.HeadscaleID),
		// ホスト名全体を Headscale に通す（Tailscale クライアントの /ts2021、/key、OIDC の /oidc/callback、API など。パスで絞らない）
		Rule:        "Host(`" + p.FQDN + "`)",
		Entrypoint:  p.Entrypoint,
		TLS:         p.TLS,
		Middlewares: p.Middlewares,
		ServerURL:   fmt.Sprintf("http://%s:%d", EdgeAlias(p.HeadscaleID), HeadscalePort),
	}, nil
}

func RenderTraefik(d *TraefikData) ([]byte, error) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "traefik.yml.tmpl", d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

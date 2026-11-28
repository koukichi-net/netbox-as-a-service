// Package clients は OIDC クライアントの設定ファイル（OIDC_CLIENTS_FILE）を読む。
package clients

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// DefaultAccessTokenTTL はアクセストークンの既定の有効期間。
	DefaultAccessTokenTTL = 12 * time.Hour
	minAccessTokenTTL     = 5 * time.Minute
	maxAccessTokenTTL     = 24 * time.Hour
	// MinSecretLen は client_secret の最小の長さ。
	MinSecretLen = 32
)

var (
	idRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	groupRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// Client は 1 件のクライアント。
type Client struct {
	ID                     string
	Name                   string
	Secret                 string
	RedirectURIs           []string
	PostLogoutRedirectURIs []string
	RequiredGroup          string
	AccessTokenTTL         time.Duration
}

// RedirectHost は最初の戻り先のホスト名（画面に出す）を返す。
func (c *Client) RedirectHost() string {
	if len(c.RedirectURIs) == 0 {
		return ""
	}
	u, err := url.Parse(c.RedirectURIs[0])
	if err != nil {
		return ""
	}
	return u.Host
}

// Registry は ID からクライアントを引く。
type Registry struct {
	byID map[string]*Client
	list []*Client
}

// Get は ID でクライアントを返す。
func (r *Registry) Get(id string) (*Client, bool) {
	c, ok := r.byID[id]
	return c, ok
}

// All は登録順のクライアントを返す。
func (r *Registry) All() []*Client { return r.list }

// Origins は戻り先（redirect_uris と post_logout_redirect_uris）のオリジンを重複なく返す。CSP の form-action に使う。
func (r *Registry) Origins() []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range r.list {
		for _, raw := range append(append([]string{}, c.RedirectURIs...), c.PostLogoutRedirectURIs...) {
			if o := Origin(raw); o != "" && !seen[o] {
				seen[o] = true
				out = append(out, o)
			}
		}
	}
	sort.Strings(out)
	return out
}

// IsPostLogoutURI は、いずれかのクライアントに登録されたログアウト後の戻り先かを返す。
func (r *Registry) IsPostLogoutURI(u string) bool {
	for _, c := range r.list {
		for _, p := range c.PostLogoutRedirectURIs {
			if p == u {
				return true
			}
		}
	}
	return false
}

// Origin は URL の scheme://host[:port] を返す。解釈できなければ空文字。
func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

type fileFormat struct {
	Clients []struct {
		ID                     string   `yaml:"id"`
		Name                   string   `yaml:"name"`
		SecretFile             string   `yaml:"secret_file"`
		RedirectURIs           []string `yaml:"redirect_uris"`
		PostLogoutRedirectURIs []string `yaml:"post_logout_redirect_uris"`
		RequiredGroup          string   `yaml:"required_group"`
		AccessTokenTTL         string   `yaml:"access_token_ttl"`
	} `yaml:"clients"`
}

// Load はファイルを読む。secret_file の相対パスは設定ファイルの場所から解決する。
func Load(path string) (*Registry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("OIDC_CLIENTS_FILE を読めません: %w", err)
	}
	return Parse(b, filepath.Dir(path), os.ReadFile)
}

// isLocalHost は開発用に http を許すホストかを返す。
func isLocalHost(host string) bool {
	h := strings.ToLower(host)
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func checkURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("%q は絶対 URL にしてください", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%q に # は使えません", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLocalHost(u.Hostname()) {
			return fmt.Errorf("%q: http は localhost の開発用にだけ使えます", raw)
		}
	default:
		return fmt.Errorf("%q は http(s) にしてください", raw)
	}
	return nil
}

// Parse は設定の中身を検査して Registry を作る。
func Parse(b []byte, baseDir string, readFile func(string) ([]byte, error)) (*Registry, error) {
	var f fileFormat
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("OIDC_CLIENTS_FILE を解釈できません: %w", err)
	}
	r := &Registry{byID: map[string]*Client{}}
	var errs []error
	for i, fc := range f.Clients {
		where := fmt.Sprintf("clients[%d]", i)
		if fc.ID != "" {
			where += "（" + fc.ID + "）"
		}
		bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(where+": "+format, a...)) }
		c := &Client{
			ID:                     fc.ID,
			Name:                   strings.TrimSpace(fc.Name),
			RedirectURIs:           fc.RedirectURIs,
			PostLogoutRedirectURIs: fc.PostLogoutRedirectURIs,
			RequiredGroup:          fc.RequiredGroup,
			AccessTokenTTL:         DefaultAccessTokenTTL,
		}
		if !idRe.MatchString(c.ID) {
			bad("id は小文字の英数字と . _ - にしてください")
		} else if _, dup := r.byID[c.ID]; dup {
			bad("id が重複しています")
		}
		if c.Name == "" {
			bad("name を指定してください")
		}
		if fc.SecretFile == "" {
			bad("secret_file を指定してください")
		} else {
			p := fc.SecretFile
			if !filepath.IsAbs(p) {
				p = filepath.Join(baseDir, p)
			}
			sb, err := readFile(p)
			if err != nil {
				bad("secret_file を読めません: %v", err)
			} else {
				c.Secret = strings.TrimRight(string(sb), "\r\n")
				if len(c.Secret) < MinSecretLen {
					bad("client_secret は %d 文字以上にしてください", MinSecretLen)
				}
			}
		}
		if len(c.RedirectURIs) == 0 {
			bad("redirect_uris を 1 つ以上指定してください")
		}
		for _, u := range append(append([]string{}, c.RedirectURIs...), c.PostLogoutRedirectURIs...) {
			if err := checkURI(u); err != nil {
				bad("%v", err)
			}
		}
		if c.RequiredGroup != "" && !groupRe.MatchString(c.RequiredGroup) {
			bad("required_group のグループ名が正しくありません")
		}
		if fc.AccessTokenTTL != "" {
			d, err := time.ParseDuration(fc.AccessTokenTTL)
			if err != nil || d < minAccessTokenTTL || d > maxAccessTokenTTL {
				bad("access_token_ttl は 5m から 24h の間で指定してください（例 8h）")
			} else {
				c.AccessTokenTTL = d
			}
		}
		if c.ID != "" {
			if _, dup := r.byID[c.ID]; !dup {
				r.byID[c.ID] = c
				r.list = append(r.list, c)
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if len(r.list) == 0 {
		return nil, errors.New("OIDC_CLIENTS_FILE にクライアントが 1 件もありません")
	}
	return r, nil
}

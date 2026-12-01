// Package headscale は Headscale 0.29 の REST API（grpc-gateway。/api/v1）を呼ぶクライアント。
// 項目名は camelCase、uint64 の ID は文字列の数値、時刻は RFC 3339（ナノ秒まで）か null で来る。
// エラーは {"code":<gRPC のコード>,"message":"...","details":[]} で、利用者の誤りでも 500（code 2）が多い。
package headscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/telemetry"
)

// gRPC の状態コード（grpc-gateway が本文の code に入れる）
const (
	CodeUnknown         = 2
	CodeInvalidArgument = 3
	CodeNotFound        = 5
	CodeUnauthenticated = 16
)

// MaxResponse は Headscale の応答として読む大きさの上限。JSON を読むとこの何倍もの領域を使うので、
// コンテナのメモリの上限（128m）に収まるよう小さく取る。超えたら ErrTooLarge。
const MaxResponse = 4 << 20

// maxErrorBody は 2xx 以外の応答（gRPC の状態）として読む大きさの上限。
const maxErrorBody = 64 << 10

// Target は呼び先のテナントの Headscale（根の URL と運営用の API キー）。
type Target struct {
	BaseURL *url.URL
	APIKey  string
}

// Error は Headscale が 2xx 以外を返したこと。
type Error struct {
	HTTPStatus int
	// RPC は本文が gRPC の状態（code と message）として読めたか。読めたときだけ Code と Message が入る
	RPC     bool
	Code    int
	Message string
}

func (e *Error) Error() string {
	if e.RPC {
		return fmt.Sprintf("headscale: %d (code %d)", e.HTTPStatus, e.Code)
	}
	return fmt.Sprintf("headscale: %d", e.HTTPStatus)
}

// ErrUnavailable は Headscale に届かない、時間内に応答がない、応答を読めないこと。
var ErrUnavailable = errors.New("Headscale に届きません")

// ErrTooLarge は Headscale の応答が MaxResponse を超えたこと（ErrUnavailable の一種）。
var ErrTooLarge = fmt.Errorf("%w: Headscale の応答が大きすぎます", ErrUnavailable)

type Client struct {
	http *http.Client
}

// New は、環境変数のプロキシを使わず、リダイレクトをたどらない、時間の上限付きのクライアントを作る。
func New(timeout time.Duration) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 4
	tr.IdleConnTimeout = 30 * time.Second
	return &Client{http: &http.Client{
		Timeout: timeout,
		// テナントのコンテナ（Headscale）には traceparent を送らない（client の span は作る）
		Transport: telemetry.Transport("headscale", tr, telemetry.WithoutPropagation()),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// do は /api/v1/<segs...> を呼ぶ。segs はそれぞれパスの 1 区切りとしてエスケープする（/ や .. は区切りにならない）。
func (c *Client) do(ctx context.Context, t Target, method string, segs []string, q url.Values, in, out any) (err error) {
	// 呼び出し 1 回（本文の組み立て、HTTP の往復、応答の読み取りと解釈）を span にする。HTTP の往復は
	// その子の client span（Transport）になる。応答の本文はヘッダーのあとに読むので、往復の span には入らない
	ctx, span := telemetry.StartSpan(ctx, "headscale.api",
		attribute.String("http.request.method", method), attribute.String("headscale.resource", resourceOf(segs)))
	// 中継の結果を数える（docs/otel-design.md 3.3）
	defer func() {
		countRelay(ctx, method, err)
		endRelaySpan(span, err)
	}()
	if t.BaseURL == nil {
		return fmt.Errorf("%w: 宛先がありません", ErrUnavailable)
	}
	esc := make([]string, len(segs))
	for i, s := range segs {
		if s == "" || s == "." || s == ".." {
			return fmt.Errorf("パスの区切りが不正です: %q", s)
		}
		esc[i] = url.PathEscape(s)
	}
	u := *t.BaseURL
	u.RawPath = strings.TrimRight(t.BaseURL.EscapedPath(), "/") + "/api/v1/" + strings.Join(esc, "/")
	p, err := url.PathUnescape(u.RawPath)
	if err != nil {
		return err
	}
	u.Path = p
	u.RawQuery = q.Encode()
	u.Fragment = ""

	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+t.APIKey)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // URL は呼び出し元が知っているので繰り返さない
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		he := &Error{HTTPStatus: resp.StatusCode}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		var st struct {
			Code    *int    `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(b, &st) == nil && st.Code != nil && st.Message != nil {
			he.RPC, he.Code, he.Message = true, *st.Code, *st.Message
		}
		return he
	}
	if resp.ContentLength > MaxResponse {
		return ErrTooLarge
	}
	if out == nil {
		// 接続を使い回せるよう、少しだけ読み捨てる
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return nil
	}
	// 本文を丸ごと読まずに、上限付きで読みながら解釈する
	cr := &capReader{r: resp.Body, left: MaxResponse}
	if err := json.NewDecoder(cr).Decode(out); err != nil {
		if cr.exceeded {
			return ErrTooLarge
		}
		return fmt.Errorf("%w: 応答を解釈できません: %v", ErrUnavailable, err)
	}
	return nil
}

// errCapExceeded は capReader が上限を超えたときに返すエラー。
var errCapExceeded = errors.New("上限を超えました")

// capReader は left バイトを超えて読もうとしたら errCapExceeded を返す。
type capReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.exceeded {
		return 0, errCapExceeded
	}
	// 上限を 1 バイトでも超えたら分かるよう、残り + 1 バイトまで読む
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		c.exceeded = true
		return 0, errCapExceeded
	}
	return n, err
}

// ---- 型（Headscale の JSON の形） ----

type User struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	CreatedAt     *time.Time `json:"createdAt"`
	DisplayName   string     `json:"displayName"`
	Email         string     `json:"email"`
	ProviderID    string     `json:"providerId"`
	Provider      string     `json:"provider"`
	ProfilePicURL string     `json:"profilePicUrl"`
}

type Node struct {
	ID              string      `json:"id"`
	MachineKey      string      `json:"machineKey"`
	NodeKey         string      `json:"nodeKey"`
	IPAddresses     []string    `json:"ipAddresses"`
	Name            string      `json:"name"`
	User            *User       `json:"user"`
	LastSeen        *time.Time  `json:"lastSeen"`
	Expiry          *time.Time  `json:"expiry"`
	PreAuthKey      *PreAuthKey `json:"preAuthKey"`
	CreatedAt       *time.Time  `json:"createdAt"`
	RegisterMethod  string      `json:"registerMethod"`
	GivenName       string      `json:"givenName"`
	Online          bool        `json:"online"`
	ApprovedRoutes  []string    `json:"approvedRoutes"`
	AvailableRoutes []string    `json:"availableRoutes"`
	SubnetRoutes    []string    `json:"subnetRoutes"`
	Tags            []string    `json:"tags"`
}

type PreAuthKey struct {
	User       *User      `json:"user"`
	ID         string     `json:"id"`
	Key        string     `json:"key"`
	Reusable   bool       `json:"reusable"`
	Ephemeral  bool       `json:"ephemeral"`
	Used       bool       `json:"used"`
	Expiration *time.Time `json:"expiration"`
	CreatedAt  *time.Time `json:"createdAt"`
	ACLTags    []string   `json:"aclTags"`
}

type APIKey struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	Expiration *time.Time `json:"expiration"`
	CreatedAt  *time.Time `json:"createdAt"`
	LastSeen   *time.Time `json:"lastSeen"`
}

type Policy struct {
	Policy    string     `json:"policy"`
	UpdatedAt *time.Time `json:"updatedAt"`
}

func id(n uint64) string { return strconv.FormatUint(n, 10) }

// ---- ユーザー ----

func (c *Client) ListUsers(ctx context.Context, t Target) ([]User, error) {
	var r struct {
		Users []User `json:"users"`
	}
	err := c.do(ctx, t, http.MethodGet, []string{"user"}, nil, nil, &r)
	return r.Users, err
}

// GetUser は ID でユーザーを探す。見つからなければ nil を返す。
func (c *Client) GetUser(ctx context.Context, t Target, uid uint64) (*User, error) {
	var r struct {
		Users []User `json:"users"`
	}
	if err := c.do(ctx, t, http.MethodGet, []string{"user"}, url.Values{"id": {id(uid)}}, nil, &r); err != nil {
		return nil, err
	}
	for i := range r.Users {
		if r.Users[i].ID == id(uid) {
			return &r.Users[i], nil
		}
	}
	return nil, nil
}

func (c *Client) CreateUser(ctx context.Context, t Target, name, displayName, email string) (*User, error) {
	var r struct {
		User *User `json:"user"`
	}
	in := map[string]string{"name": name, "displayName": displayName, "email": email}
	if err := c.do(ctx, t, http.MethodPost, []string{"user"}, nil, in, &r); err != nil {
		return nil, err
	}
	return r.User, nil
}

func (c *Client) RenameUser(ctx context.Context, t Target, uid uint64, newName string) (*User, error) {
	var r struct {
		User *User `json:"user"`
	}
	if err := c.do(ctx, t, http.MethodPost, []string{"user", id(uid), "rename", newName}, nil, nil, &r); err != nil {
		return nil, err
	}
	return r.User, nil
}

func (c *Client) DeleteUser(ctx context.Context, t Target, uid uint64) error {
	return c.do(ctx, t, http.MethodDelete, []string{"user", id(uid)}, nil, nil, nil)
}

// ---- 端末 ----

func (c *Client) ListNodes(ctx context.Context, t Target) ([]Node, error) {
	var r struct {
		Nodes []Node `json:"nodes"`
	}
	err := c.do(ctx, t, http.MethodGet, []string{"node"}, nil, nil, &r)
	return r.Nodes, err
}

type nodeResp struct {
	Node *Node `json:"node"`
}

func (c *Client) nodeOp(ctx context.Context, t Target, method string, segs []string, q url.Values, in any) (*Node, error) {
	var r nodeResp
	if err := c.do(ctx, t, method, segs, q, in, &r); err != nil {
		return nil, err
	}
	if r.Node == nil {
		return nil, fmt.Errorf("%w: 応答に node がありません", ErrUnavailable)
	}
	return r.Node, nil
}

func (c *Client) GetNode(ctx context.Context, t Target, nid uint64) (*Node, error) {
	return c.nodeOp(ctx, t, http.MethodGet, []string{"node", id(nid)}, nil, nil)
}

func (c *Client) RenameNode(ctx context.Context, t Target, nid uint64, newName string) (*Node, error) {
	return c.nodeOp(ctx, t, http.MethodPost, []string{"node", id(nid), "rename", newName}, nil, nil)
}

func (c *Client) SetTags(ctx context.Context, t Target, nid uint64, tags []string) (*Node, error) {
	return c.nodeOp(ctx, t, http.MethodPost, []string{"node", id(nid), "tags"}, nil, map[string][]string{"tags": tags})
}

func (c *Client) SetApprovedRoutes(ctx context.Context, t Target, nid uint64, routes []string) (*Node, error) {
	return c.nodeOp(ctx, t, http.MethodPost, []string{"node", id(nid), "approve_routes"}, nil, map[string][]string{"routes": routes})
}

// ExpireNode は端末の鍵を今すぐ失効させる。
func (c *Client) ExpireNode(ctx context.Context, t Target, nid uint64) (*Node, error) {
	return c.nodeOp(ctx, t, http.MethodPost, []string{"node", id(nid), "expire"}, nil, nil)
}

func (c *Client) DeleteNode(ctx context.Context, t Target, nid uint64) error {
	return c.do(ctx, t, http.MethodDelete, []string{"node", id(nid)}, nil, nil, nil)
}

// AuthRegister は、クライアントに表示された登録の ID（hskey-authreq-…）をユーザー名で承認する。
// Headscale はユーザーを ID ではなく名前で受け取る。
func (c *Client) AuthRegister(ctx context.Context, t Target, userName, authID string) (*Node, error) {
	return c.nodeOp(ctx, t, http.MethodPost, []string{"auth", "register"}, nil, map[string]string{"user": userName, "authId": authID})
}

// ---- 事前認証キー ----

func (c *Client) ListPreAuthKeys(ctx context.Context, t Target) ([]PreAuthKey, error) {
	var r struct {
		PreAuthKeys []PreAuthKey `json:"preAuthKeys"`
	}
	err := c.do(ctx, t, http.MethodGet, []string{"preauthkey"}, nil, nil, &r)
	return r.PreAuthKeys, err
}

type CreatePreAuthKeyInput struct {
	UserID     uint64 // 0 なら持ち主なし（タグだけのキー）
	Reusable   bool
	Ephemeral  bool
	Expiration time.Time
	Tags       []string
}

func (c *Client) CreatePreAuthKey(ctx context.Context, t Target, in CreatePreAuthKeyInput) (*PreAuthKey, error) {
	body := map[string]any{
		"reusable":   in.Reusable,
		"ephemeral":  in.Ephemeral,
		"expiration": in.Expiration.UTC().Format(time.RFC3339Nano),
		"aclTags":    nonNil(in.Tags),
	}
	if in.UserID != 0 {
		body["user"] = id(in.UserID)
	}
	var r struct {
		PreAuthKey *PreAuthKey `json:"preAuthKey"`
	}
	if err := c.do(ctx, t, http.MethodPost, []string{"preauthkey"}, nil, body, &r); err != nil {
		return nil, err
	}
	if r.PreAuthKey == nil {
		return nil, fmt.Errorf("%w: 応答に preAuthKey がありません", ErrUnavailable)
	}
	return r.PreAuthKey, nil
}

func (c *Client) ExpirePreAuthKey(ctx context.Context, t Target, kid uint64) error {
	return c.do(ctx, t, http.MethodPost, []string{"preauthkey", "expire"}, nil, map[string]string{"id": id(kid)}, nil)
}

func (c *Client) DeletePreAuthKey(ctx context.Context, t Target, kid uint64) error {
	return c.do(ctx, t, http.MethodDelete, []string{"preauthkey"}, url.Values{"id": {id(kid)}}, nil, nil)
}

// ---- API キー ----

func (c *Client) ListAPIKeys(ctx context.Context, t Target) ([]APIKey, error) {
	var r struct {
		APIKeys []APIKey `json:"apiKeys"`
	}
	err := c.do(ctx, t, http.MethodGet, []string{"apikey"}, nil, nil, &r)
	return r.APIKeys, err
}

// CreateAPIKey は API キーを作り、本体を返す（本体は Headscale もこの 1 回しか返さない）。
func (c *Client) CreateAPIKey(ctx context.Context, t Target, expiration time.Time) (string, error) {
	var r struct {
		APIKey string `json:"apiKey"`
	}
	in := map[string]string{"expiration": expiration.UTC().Format(time.RFC3339Nano)}
	if err := c.do(ctx, t, http.MethodPost, []string{"apikey"}, nil, in, &r); err != nil {
		return "", err
	}
	if r.APIKey == "" {
		return "", fmt.Errorf("%w: 応答に apiKey がありません", ErrUnavailable)
	}
	return r.APIKey, nil
}

func (c *Client) ExpireAPIKey(ctx context.Context, t Target, prefix string) error {
	return c.do(ctx, t, http.MethodPost, []string{"apikey", "expire"}, nil, map[string]string{"prefix": prefix}, nil)
}

func (c *Client) DeleteAPIKey(ctx context.Context, t Target, prefix string) error {
	return c.do(ctx, t, http.MethodDelete, []string{"apikey", prefix}, nil, nil, nil)
}

// ---- ポリシー ----

func (c *Client) GetPolicy(ctx context.Context, t Target) (*Policy, error) {
	var r Policy
	if err := c.do(ctx, t, http.MethodGet, []string{"policy"}, nil, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *Client) SetPolicy(ctx context.Context, t Target, policy string) (*Policy, error) {
	var r Policy
	if err := c.do(ctx, t, http.MethodPut, []string{"policy"}, nil, map[string]string{"policy": policy}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// CheckPolicy は、今のユーザーと端末に対してポリシーを確かめる（保存しない）。
func (c *Client) CheckPolicy(ctx context.Context, t Target, policy string) error {
	return c.do(ctx, t, http.MethodPost, []string{"policy", "check"}, nil, map[string]string{"policy": policy}, nil)
}

// IsPolicyNotFound は、ポリシーがまだ一度も保存されていないときの GET /policy のエラーか。
// Headscale 0.29 は code 2（HTTP 500）で "acl policy not found" を返す。
func IsPolicyNotFound(err error) bool {
	var he *Error
	return errors.As(err, &he) && he.RPC && strings.Contains(he.Message, "acl policy not found")
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---- API キーの接頭辞 ----

func isPrefixChars(s string) bool {
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// ValidAPIKeyPrefix は、接頭辞の形（0.29 の 12 文字か古い 7 文字の base64url）か。
func ValidAPIKeyPrefix(s string) bool {
	return (len(s) == 12 || len(s) == 7) && isPrefixChars(s)
}

// APIKeyPrefix は API キーの本体から接頭辞を取り出す。
// 0.29 の形は hskey-api-<12 文字>-<秘密>（接頭辞にも - が入りうるので長さで切る）、古い形は <7 文字>.<秘密>。分からなければ空。
func APIKeyPrefix(key string) string {
	if rest, ok := strings.CutPrefix(key, "hskey-api-"); ok {
		if len(rest) > 13 && rest[12] == '-' && ValidAPIKeyPrefix(rest[:12]) {
			return rest[:12]
		}
		return ""
	}
	if p, _, ok := strings.Cut(key, "."); ok && len(p) == 7 && isPrefixChars(p) {
		return p
	}
	return ""
}

// NormalizeAPIKeyPrefix は、一覧に出る伏せた形（hskey-api-<12 文字>-*** や <7 文字>***）か、
// 接頭辞そのものから接頭辞を取り出す。分からなければ空。
func NormalizeAPIKeyPrefix(s string) string {
	if rest, ok := strings.CutPrefix(s, "hskey-api-"); ok {
		if len(rest) >= 12 && ValidAPIKeyPrefix(rest[:12]) && (len(rest) == 12 || rest[12] == '-') {
			return rest[:12]
		}
		return ""
	}
	s = strings.TrimSuffix(s, "***")
	if ValidAPIKeyPrefix(s) {
		return s
	}
	return ""
}

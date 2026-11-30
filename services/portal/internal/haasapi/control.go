package haasapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// Control は haas-control のクライアント（haas-design.md 5.2）。経路はすべて /v1/instances/{id}/hs の下。
// トークンは haas-tenant 用とは別の値（haas-user-portal は CONTROL_API_TOKEN、admin-portal は HAAS_CONTROL_API_TOKEN）。
// すべての要求に actor_id と actor_role を付ける（GET と DELETE は問い合わせの文字列、ほかは JSON の本文）。
//
// 設計書に無い細部は次のように決めた（裏側と食い違ったら、ここだけを直す）：
//   - 一覧は {"items":[…]}、1 件は {"user":…}、{"node":…}、{"pre_auth_key":…}、{"api_key":…}、ポリシーは {"policy":"…","updated_at":…,"stored":…}
//   - 名前の変更の本文は {"new_name":"…"}、タグは {"tags":[…]}、経路は {"routes":[…]}（[] で承認をすべて外す）
//   - ID は文字列の数値（数で返ってきても受け取る）
//   - 作成は 201、削除と事前認証キー・API キーの失効は 204（本文なし）、端末の失効と登録は 200 {node}、確認は 200 {"valid":true}
type Control struct{ c *api.Client }

func NewControl(base, token string, hc *http.Client) *Control {
	return &Control{api.NewClient(base, token, hc)}
}

// Ping は /healthz を確かめる（/readyz 用）。
func (c *Control) Ping(ctx context.Context) error { return c.c.Ping(ctx) }

// Actor は操作者（user-portal は自分の sub と user、admin-portal は管理者の sub と admin）。
type Actor struct {
	ID   string
	Role string
}

// エラーのコード（haas-design.md 5.2）。
const (
	CodeNotRunning          = "not_running"          // インスタンスが running でない（409）
	CodeUpstreamUnavailable = "upstream_unavailable" // Headscale に届かない（502）
	CodeUpstreamRejected    = "upstream_rejected"    // Headscale が断った（文を添えて返す）
	CodeTenantUnavailable   = "tenant_unavailable"   // haas-control が haas-tenant に届かない（502）
	CodeTooManyRequests     = "too_many_requests"    // 回数の上限
	// CodeOperatorKeyRejected は、運営用の API キーを Headscale が受け付けない（502）。
	// haas-tenant の Reconfigure で Headscale を作り直すと直る。
	CodeOperatorKeyRejected = "operator_key_rejected"
)

// ID は Headscale の ID（haas-control は文字列で返す約束だが、数で返ってきても受け取る）。
type ID string

func (i *ID) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*i = ""
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*i = ID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*i = ID(n.String())
	return nil
}

func (i ID) String() string { return string(i) }

// User は Headscale のユーザー。
type User struct {
	ID          ID        `json:"id"`
	Name        string    `json:"name"`
	DisplayName string    `json:"display_name"`
	Email       string    `json:"email"`
	CreatedAt   time.Time `json:"created_at"`
}

// UserRef は端末やキーの持ち主のユーザー。
type UserRef struct {
	ID   ID     `json:"id"`
	Name string `json:"name"`
}

// Node は端末。Name は MagicDNS の名前、Hostname は端末が名乗ったホスト名。User はタグ付きの端末では nil。
// 時刻の null と、Headscale の「無し」を表す 0001-01-01 は、どちらも期限なし・見えていないとして扱う（Valid で確かめる）。
type Node struct {
	ID              ID         `json:"id"`
	Name            string     `json:"name"`
	Hostname        string     `json:"hostname"`
	User            *UserRef   `json:"user"`
	IPAddresses     []string   `json:"ip_addresses"`
	Online          bool       `json:"online"`
	LastSeen        *time.Time `json:"last_seen"`
	Expiry          *time.Time `json:"expiry"`
	Expired         bool       `json:"expired"`
	CreatedAt       time.Time  `json:"created_at"`
	RegisterMethod  string     `json:"register_method"` // auth_key / cli / oidc / unspecified
	Tags            []string   `json:"tags"`
	ApprovedRoutes  []string   `json:"approved_routes"`
	AvailableRoutes []string   `json:"available_routes"`
	SubnetRoutes    []string   `json:"subnet_routes"`
}

// UserID は持ち主のユーザーの ID（タグ付きで持ち主がいなければ空）。
func (n Node) UserID() ID {
	if n.User == nil {
		return ""
	}
	return n.User.ID
}

// PreAuthKey は事前認証キー。Key（キーの本体）は作成の応答にだけ入る。一覧は伏せた形の KeyPrefix だけ。
type PreAuthKey struct {
	ID         ID         `json:"id"`
	Key        string     `json:"key"`
	KeyPrefix  string     `json:"key_prefix"`
	User       *UserRef   `json:"user"`
	Reusable   bool       `json:"reusable"`
	Ephemeral  bool       `json:"ephemeral"`
	Used       bool       `json:"used"`
	Expiration *time.Time `json:"expiration"`
	Expired    bool       `json:"expired"`
	CreatedAt  time.Time  `json:"created_at"`
	Tags       []string   `json:"tags"`
}

// APIKey は利用者が自分で使う API キー。Key（キーの本体）は作成の応答にだけ入る。運営用のキーは一覧に出ない。
// 経路の {prefix} には Prefix を使い、画面には DisplayPrefix（無ければ Prefix）を出す。
type APIKey struct {
	ID            ID         `json:"id"`
	Prefix        string     `json:"prefix"`
	DisplayPrefix string     `json:"display_prefix"`
	Key           string     `json:"key"`
	Expiration    *time.Time `json:"expiration"`
	Expired       bool       `json:"expired"`
	CreatedAt     time.Time  `json:"created_at"`
	LastSeen      *time.Time `json:"last_seen"`
}

// Policy は ACL（HuJSON のテキスト）。Stored が false なら、まだ保存していない（全許可の状態）。
type Policy struct {
	Policy    string     `json:"policy"`
	UpdatedAt *time.Time `json:"updated_at"`
	Stored    bool       `json:"stored"`
}

// Valid は時刻が意味のある値か（null と 0001-01-01 は false）。
func Valid(t *time.Time) bool { return t != nil && t.Year() > 1 }

func (c *Control) path(id, rest string) string {
	return "/v1/instances/" + url.PathEscape(id) + "/hs" + rest
}

// get は GET を送る（actor は問い合わせの文字列）。
func (c *Control) get(ctx context.Context, id, rest string, a Actor, out any) error {
	return c.c.Do(ctx, http.MethodGet, c.path(id, rest)+api.Query("actor_id", a.ID, "actor_role", a.Role), nil, out)
}

// send は POST と PUT を送る（actor は本文）。
func (c *Control) send(ctx context.Context, method, id, rest string, a Actor, body map[string]any, out any) error {
	if body == nil {
		body = map[string]any{}
	}
	body["actor_id"], body["actor_role"] = a.ID, a.Role
	return c.c.Do(ctx, method, c.path(id, rest), body, out)
}

func (c *Control) del(ctx context.Context, id, rest string, a Actor) error {
	return c.c.Do(ctx, http.MethodDelete, c.path(id, rest)+api.Query("actor_id", a.ID, "actor_role", a.Role), nil, nil)
}

func seg(s string) string { return "/" + url.PathEscape(s) }

// --- ユーザー ---

func (c *Control) Users(ctx context.Context, id string, a Actor) ([]User, error) {
	var out struct {
		Items []User `json:"items"`
	}
	if err := c.get(ctx, id, "/users", a, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// NewUser は POST /users の本文（{name, display_name?, email?}）。
type NewUser struct {
	Name        string
	DisplayName string
	Email       string
}

func (c *Control) CreateUser(ctx context.Context, id string, a Actor, in NewUser) (*User, error) {
	body := map[string]any{"name": in.Name}
	if in.DisplayName != "" {
		body["display_name"] = in.DisplayName
	}
	if in.Email != "" {
		body["email"] = in.Email
	}
	var out struct {
		User User `json:"user"`
	}
	if err := c.send(ctx, http.MethodPost, id, "/users", a, body, &out); err != nil {
		return nil, err
	}
	return &out.User, nil
}

func (c *Control) RenameUser(ctx context.Context, id string, a Actor, uid, newName string) error {
	return c.send(ctx, http.MethodPost, id, "/users"+seg(uid)+"/rename", a, map[string]any{"new_name": newName}, nil)
}

func (c *Control) DeleteUser(ctx context.Context, id string, a Actor, uid string) error {
	return c.del(ctx, id, "/users"+seg(uid), a)
}

// --- 端末 ---

func (c *Control) Nodes(ctx context.Context, id string, a Actor) ([]Node, error) {
	var out struct {
		Items []Node `json:"items"`
	}
	if err := c.get(ctx, id, "/nodes", a, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

func (c *Control) Node(ctx context.Context, id string, a Actor, nid string) (*Node, error) {
	var out struct {
		Node Node `json:"node"`
	}
	if err := c.get(ctx, id, "/nodes"+seg(nid), a, &out); err != nil {
		return nil, err
	}
	return &out.Node, nil
}

func (c *Control) RenameNode(ctx context.Context, id string, a Actor, nid, newName string) error {
	return c.send(ctx, http.MethodPost, id, "/nodes"+seg(nid)+"/rename", a, map[string]any{"new_name": newName}, nil)
}

func (c *Control) SetNodeTags(ctx context.Context, id string, a Actor, nid string, tags []string) error {
	if tags == nil {
		tags = []string{}
	}
	return c.send(ctx, http.MethodPost, id, "/nodes"+seg(nid)+"/tags", a, map[string]any{"tags": tags}, nil)
}

// SetNodeRoutes は承認する経路の一覧を送る（一覧に無い経路は承認を外す）。
func (c *Control) SetNodeRoutes(ctx context.Context, id string, a Actor, nid string, routes []string) error {
	if routes == nil {
		routes = []string{}
	}
	return c.send(ctx, http.MethodPost, id, "/nodes"+seg(nid)+"/routes", a, map[string]any{"routes": routes}, nil)
}

func (c *Control) ExpireNode(ctx context.Context, id string, a Actor, nid string) error {
	return c.send(ctx, http.MethodPost, id, "/nodes"+seg(nid)+"/expire", a, nil, nil)
}

func (c *Control) DeleteNode(ctx context.Context, id string, a Actor, nid string) error {
	return c.del(ctx, id, "/nodes"+seg(nid), a)
}

// RegisterNode はクライアントに表示された登録の ID を承認する（POST /nodes/register {user_id, auth_id}）。
func (c *Control) RegisterNode(ctx context.Context, id string, a Actor, userID, authID string) (*Node, error) {
	var out struct {
		Node Node `json:"node"`
	}
	if err := c.send(ctx, http.MethodPost, id, "/nodes/register", a, map[string]any{"user_id": userID, "auth_id": authID}, &out); err != nil {
		return nil, err
	}
	return &out.Node, nil
}

// --- 事前認証キー ---

func (c *Control) PreAuthKeys(ctx context.Context, id string, a Actor) ([]PreAuthKey, error) {
	var out struct {
		Items []PreAuthKey `json:"items"`
	}
	if err := c.get(ctx, id, "/preauthkeys", a, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// NewPreAuthKey は POST /preauthkeys の本文（{user_id?, reusable, ephemeral, expiration, tags[]}）。
type NewPreAuthKey struct {
	UserID     string
	Reusable   bool
	Ephemeral  bool
	Expiration time.Time
	Tags       []string
}

// CreatePreAuthKey はキーを作る。応答の Key は一度だけ画面に出し、どこにも残さない。
func (c *Control) CreatePreAuthKey(ctx context.Context, id string, a Actor, in NewPreAuthKey) (*PreAuthKey, error) {
	tags := in.Tags
	if tags == nil {
		tags = []string{}
	}
	body := map[string]any{"reusable": in.Reusable, "ephemeral": in.Ephemeral,
		"expiration": in.Expiration.UTC().Format(time.RFC3339), "tags": tags}
	if in.UserID != "" {
		body["user_id"] = in.UserID
	}
	var out struct {
		Key PreAuthKey `json:"pre_auth_key"`
	}
	if err := c.send(ctx, http.MethodPost, id, "/preauthkeys", a, body, &out); err != nil {
		return nil, err
	}
	return &out.Key, nil
}

func (c *Control) ExpirePreAuthKey(ctx context.Context, id string, a Actor, kid string) error {
	return c.send(ctx, http.MethodPost, id, "/preauthkeys"+seg(kid)+"/expire", a, nil, nil)
}

func (c *Control) DeletePreAuthKey(ctx context.Context, id string, a Actor, kid string) error {
	return c.del(ctx, id, "/preauthkeys"+seg(kid), a)
}

// --- API キー ---

func (c *Control) APIKeys(ctx context.Context, id string, a Actor) ([]APIKey, error) {
	var out struct {
		Items []APIKey `json:"items"`
	}
	if err := c.get(ctx, id, "/apikeys", a, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// CreateAPIKey は API キーを作る（{expiration}）。応答の Key は一度だけ画面に出し、どこにも残さない。
func (c *Control) CreateAPIKey(ctx context.Context, id string, a Actor, expiration time.Time) (*APIKey, error) {
	var out struct {
		Key APIKey `json:"api_key"`
	}
	if err := c.send(ctx, http.MethodPost, id, "/apikeys", a, map[string]any{"expiration": expiration.UTC().Format(time.RFC3339)}, &out); err != nil {
		return nil, err
	}
	return &out.Key, nil
}

func (c *Control) ExpireAPIKey(ctx context.Context, id string, a Actor, prefix string) error {
	return c.send(ctx, http.MethodPost, id, "/apikeys"+seg(prefix)+"/expire", a, nil, nil)
}

func (c *Control) DeleteAPIKey(ctx context.Context, id string, a Actor, prefix string) error {
	return c.del(ctx, id, "/apikeys"+seg(prefix), a)
}

// --- ACL ---

func (c *Control) Policy(ctx context.Context, id string, a Actor) (*Policy, error) {
	var out Policy
	if err := c.get(ctx, id, "/policy", a, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PutPolicy はポリシーを保存する（haas-control が先に check を通す。空は断る）。
func (c *Control) PutPolicy(ctx context.Context, id string, a Actor, policy string) error {
	return c.send(ctx, http.MethodPut, id, "/policy", a, map[string]any{"policy": policy}, nil)
}

// CheckPolicy はポリシーを保存せずに確かめる。誤りがあれば upstream_rejected（文に Headscale の指摘）か validation_failed。
func (c *Control) CheckPolicy(ctx context.Context, id string, a Actor, policy string) error {
	return c.send(ctx, http.MethodPost, id, "/policy/check", a, map[string]any{"policy": policy}, nil)
}

// MaxPolicyBytes はポリシーの大きさの上限（haas-design.md 5.2）。
const MaxPolicyBytes = 512 << 10

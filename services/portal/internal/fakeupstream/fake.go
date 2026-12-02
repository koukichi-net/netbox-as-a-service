// Package fakeupstream は auth（OIDC と管理 API）、tenant、notifier の偽物。
// テストと開発用のモック（devmock）で使う。契約は docs/design.md に合わせ、
// 設計書に書いていない細部（null の項目、履歴の種類、検査の順番など）は実物の実装に合わせる。
//
// 呼び出し元ごとのトークン（design.md 13 章）を区別する。どのトークンで何を呼んだかは CallLog で確かめられる。
package fakeupstream

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/netboxid"
)

// 呼び出し元の種類（Calls に残す）。
const (
	CallerTenantUser  = "tenant-user"  // user-portal → tenant
	CallerTenantAdmin = "tenant-admin" // admin-portal → tenant
	CallerAuthAdmin   = "auth-admin"   // admin-portal → auth の管理 API
	CallerNotifier    = "notifier"     // admin-portal → notifier（読み取りだけ）
	CallerOIDC        = "oidc"         // OIDC のエンドポイント
)

// Tokens は呼び出し元ごとのトークン。
type Tokens struct {
	TenantUser  string
	TenantAdmin string
	AuthAdmin   string
	Notifier    string
}

type User struct {
	ID            string    `json:"id"`
	Email         string    `json:"email"`
	DisplayName   string    `json:"display_name"`
	Groups        []string  `json:"groups"`
	EmailVerified bool      `json:"email_verified"`
	Disabled      bool      `json:"disabled"`
	PasskeyCount  int       `json:"passkey_count"`
	CreatedAt     time.Time `json:"created_at"`
}

func (u *User) inGroup(g string) bool { return slices.Contains(u.Groups, g) }

type Instance struct {
	ID            string     `json:"id"`
	NetboxID      string     `json:"netbox_id"`
	FQDN          string     `json:"fqdn"`
	URL           string     `json:"url"`
	OwnerID       string     `json:"owner_id"`
	OwnerEmail    string     `json:"owner_email"`
	OwnerName     string     `json:"owner_name"`
	Status        string     `json:"status"`
	Plugins       []string   `json:"plugins"`
	Note          string     `json:"note"`
	RejectReason  string     `json:"reject_reason"`
	NetboxVersion string     `json:"netbox_version"`
	NetboxImage   string     `json:"netbox_image"`
	LastError     string     `json:"last_error"`
	QueuePosition int        `json:"queue_position"` // 0 は null として返す
	ExpiresAt     *time.Time `json:"expires_at"`
	ApprovedBy    string     `json:"approved_by"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	DeletedAt     *time.Time `json:"deleted_at"`
	// FailedJobType は最後に失敗したジョブの種類（provision / reconfigure / destroy）。tenant は failed のときだけ返す。
	FailedJobType string `json:"failed_job_type"`
	// DeleteReason は削除の理由（user / admin / expired / withdrawn）。空は null。
	DeleteReason string `json:"delete_reason"`
	// LastRollbackAt はプラグインの変更を巻き戻した時刻。
	LastRollbackAt *time.Time `json:"last_rollback_at"`
	// MCPEnabled は NetBox MCP サーバーを動かすか（mcp_url は MarshalJSON が URL から作る）。
	MCPEnabled bool `json:"mcp_enabled"`
	// advanceAt を過ぎたら次の状態へ進める（開発用のモックで動きを見るため）。
	advanceAt time.Time
	// job は updating のときに動いているジョブの種類（reconfigure か restart。空は reconfigure）、
	// jobID はそのジョブ（JobBook。再起動のときだけ足す）。lastRestart は最後に restart のジョブを積んだ時刻
	// （管理者の再起動とやり直しを含む。利用者の再起動の間隔の確かめに使う。tenant と同じ）。
	// どれも tenant の応答には出さない。
	job         string
	jobID       string
	lastRestart time.Time
}

// nullIfEmpty は空文字を null にする（tenant は値の無い項目を null で返す）。
func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ExtendWindow は期限のどれだけ前から利用者が延長できるか。
var ExtendWindow = 10 * 24 * time.Hour

// TTL は構築から自動で削除するまでの期間、ExtendBy は 1 回の延長で延びる期間。
var (
	TTL      = 60 * 24 * time.Hour
	ExtendBy = 30 * 24 * time.Hour
	// RestartCooldown は、利用者が続けて再起動できるまでの間隔（管理者には効かない）。
	RestartCooldown = 300 * time.Second
)

// extendableFrom は延長できるようになる時刻（期限が無ければ nil）。
func (in Instance) extendableFrom() *time.Time {
	if in.ExpiresAt == nil {
		return nil
	}
	t := in.ExpiresAt.Add(-ExtendWindow)
	return &t
}

// extendable は所有者がいま延長できるか（tenant と同じく、状態は running・updating・failed）。
func (in Instance) extendable(now time.Time) bool {
	from := in.extendableFrom()
	switch in.Status {
	case "running", "updating", "failed":
		return from != nil && !now.Before(*from)
	}
	return false
}

func days(d time.Duration) int { return int(d / (24 * time.Hour)) }

// mcpURL は tenant と同じく、MCP サーバーが有効なときだけ URL + /mcp を返す。
func (in Instance) mcpURL() *string {
	if !in.MCPEnabled {
		return nil
	}
	return nullIfEmpty(in.URL + "/mcp")
}

func (in Instance) MarshalJSON() ([]byte, error) {
	type plain Instance
	var qp *int
	if in.QueuePosition > 0 {
		qp = &in.QueuePosition
	}
	var failedJob *string
	if in.Status == "failed" {
		failedJob = nullIfEmpty(in.FailedJobType)
	}
	return json.Marshal(struct {
		plain
		RejectReason     *string    `json:"reject_reason"`
		NetboxVersion    *string    `json:"netbox_version"`
		NetboxImage      *string    `json:"netbox_image"`
		LastError        *string    `json:"last_error"`
		ApprovedBy       *string    `json:"approved_by"`
		QueuePosition    *int       `json:"queue_position"`
		FailedJobType    *string    `json:"failed_job_type"`
		DeleteReason     *string    `json:"delete_reason"`
		Extendable       bool       `json:"extendable"`
		ExtendableFrom   *time.Time `json:"extendable_from"`
		TTLDays          int        `json:"ttl_days"`
		ExtendDays       int        `json:"extend_days"`
		ExtendWindowDays int        `json:"extend_window_days"`
		MCPURL           *string    `json:"mcp_url"`
		ActiveJobType    string     `json:"active_job_type,omitempty"`
	}{plain(in), nullIfEmpty(in.RejectReason), nullIfEmpty(in.NetboxVersion), nullIfEmpty(in.NetboxImage),
		nullIfEmpty(in.LastError), nullIfEmpty(in.ApprovedBy), qp, failedJob, nullIfEmpty(in.DeleteReason),
		in.extendable(time.Now()), in.extendableFrom(), days(TTL), days(ExtendBy), days(ExtendWindow), in.mcpURL(),
		activeJobType(in.Status, in.job)})
}

// activeJobType は終わっていないジョブの種類（tenant の active_job_type）。処理中でなければ空で、項目を省く。
// updating は job（再起動なら restart）、空なら reconfigure。
func activeJobType(status, job string) string {
	switch status {
	case "approved", "provisioning":
		return "provision"
	case "updating":
		if job != "" {
			return job
		}
		return "reconfigure"
	case "deleting":
		return "destroy"
	}
	return ""
}

type Event struct {
	ID         string         `json:"id"`
	InstanceID string         `json:"instance_id"`
	ActorID    string         `json:"actor_id"`
	ActorRole  string         `json:"actor_role"`
	Type       string         `json:"type"`
	Detail     map[string]any `json:"detail"`
	CreatedAt  time.Time      `json:"created_at"`
}

func (e Event) MarshalJSON() ([]byte, error) {
	type plain Event
	d := e.Detail
	if d == nil {
		d = map[string]any{}
	}
	return json.Marshal(struct {
		plain
		ActorID *string        `json:"actor_id"`
		Detail  map[string]any `json:"detail"`
	}{plain(e), nullIfEmpty(e.ActorID), d})
}

type Plugin struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Summary  string `json:"summary"`
	Homepage string `json:"homepage"`
	Version  string `json:"version"`
}

type Message struct {
	ID             string     `json:"id"`
	IdempotencyKey string     `json:"idempotency_key"`
	Template       string     `json:"template"`
	To             string     `json:"to"`
	Subject        string     `json:"subject"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastError      string     `json:"last_error"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
	CreatedAt      time.Time  `json:"created_at"`
	SentAt         *time.Time `json:"sent_at"`
}

func (m Message) MarshalJSON() ([]byte, error) {
	type plain Message
	return json.Marshal(struct {
		plain
		LastError *string `json:"last_error"`
	}{plain(m), nullIfEmpty(m.LastError)})
}

// FakeError は FailNext で返すエラー。
type FakeError struct {
	Status int
	Code   string
	Fields map[string]string // 項目ごとのエラー（validation_failed のとき）
	// Skip は、エラーを返す前にそのまま通す回数（HaaS の FailNext だけが見る。2 回目の呼び出しを失敗させる試験用）。
	Skip int
}

// Call は受けた要求の記録。
type Call struct {
	Caller string
	Method string
	Path   string
	Query  string
	Body   map[string]any
}

func (c Call) String() string { return c.Caller + " " + c.Method + " " + c.Path }

// Fake は auth / tenant / notifier を 1 つの http.Handler で真似る。
type Fake struct {
	mu         sync.Mutex
	Tokens     Tokens
	BaseDomain string
	Scheme     string
	Quota      int           // 0 なら上限なし
	MaxTotal   int           // 全体の上限（0 なら無制限）
	Advance    time.Duration // 0 なら状態を自動で進めない
	Users      map[string]*User
	Instances  map[string]*Instance
	Events     map[string][]Event
	Plugins    []Plugin
	Messages   []Message
	// Jobs は構築ジョブとそのログ（jobs.go）。
	Jobs JobBook
	// AuthLastAdminGuard が真なら、auth の管理 API が最後の有効な管理者を守る（409 last_admin）。
	AuthLastAdminGuard bool
	// FailNext は「メソッド パターン」（例 "PUT /v1/users/:id/groups"）に一度だけ返すエラー（テスト用）。
	FailNext map[string]FakeError
	// Calls は受けた要求の記録（テストで確かめる）。
	Calls []Call
	seq   int

	oidc oidcState
}

// New は偽物を作る。issuer は OIDC の issuer（公開 URL）。空なら OIDC のエンドポイントは使えない。
func New(tokens Tokens, baseDomain, issuer string) *Fake {
	f := &Fake{
		Tokens: tokens, BaseDomain: baseDomain, Scheme: "https",
		Users: map[string]*User{}, Instances: map[string]*Instance{}, Events: map[string][]Event{}, Jobs: JobBook{},
		AuthLastAdminGuard: true, FailNext: map[string]FakeError{},
	}
	f.initOIDC(issuer)
	return f
}

func (f *Fake) nextID(prefix string) string {
	f.seq++
	return fmt.Sprintf("01J%s%020d", strings.ToUpper(prefix), f.seq)
}

// AddUser は利用者を足す。
func (f *Fake) AddUser(u User) *User {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u.ID == "" {
		u.ID = f.nextID("U")
	}
	if u.Groups == nil {
		u.Groups = []string{}
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	f.Users[u.ID] = &u
	return &u
}

// User は利用者の写しを返す。
func (f *Fake) User(id string) User {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.Users[id]
}

// UpdateUser は利用者を書き換える（テストで無効化やグループを変えるのに使う）。
func (f *Fake) UpdateUser(id string, fn func(*User)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.Users[id])
	if f.Users[id].Disabled {
		f.revokeLocked(id)
	}
}

// AddInstance はインスタンスを足す。
func (f *Fake) AddInstance(in Instance) *Instance {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.ID == "" {
		in.ID = f.nextID("I")
	}
	f.fill(&in)
	if in.CreatedAt.IsZero() {
		in.CreatedAt = time.Now().UTC()
	}
	if in.UpdatedAt.IsZero() {
		in.UpdatedAt = in.CreatedAt
	}
	if in.Plugins == nil {
		in.Plugins = []string{}
	}
	if u, ok := f.Users[in.OwnerID]; ok {
		in.OwnerEmail, in.OwnerName = u.Email, u.DisplayName
	}
	f.Instances[in.ID] = &in
	return &in
}

func (f *Fake) fill(in *Instance) {
	in.FQDN = in.NetboxID + "." + f.BaseDomain
	in.URL = f.Scheme + "://" + in.FQDN
}

func (f *Fake) AddEvent(e Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e.ID == "" {
		e.ID = f.nextID("E")
	}
	f.Events[e.InstanceID] = append(f.Events[e.InstanceID], e)
}

func (f *Fake) Instance(id string) Instance {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.Instances[id]
}

// CallLog は「呼び出し元 メソッド パス」の一覧を返す。
func (f *Fake) CallLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.Calls))
	for _, c := range f.Calls {
		out = append(out, c.String())
	}
	return out
}

// CallsTo は記録のうち、パスが prefix で始まるものを返す。
func (f *Fake) CallsTo(prefix string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.Calls {
		if strings.HasPrefix(c.Path, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// --- HTTP ---

// 各トークンで通る経路（tenant の user-portal 用は、design.md 5 章「呼び出し元とトークン」）。
var tenantUserRoutes = map[string]bool{
	"GET /v1/plugins": true, "GET /v1/netbox-ids/:id/availability": true, "POST /v1/instances": true,
	"GET /v1/instances": true, "GET /v1/instances/:id": true, "PUT /v1/instances/:id/plugins": true,
	"DELETE /v1/instances/:id": true, "POST /v1/instances/:id/extend": true, "POST /v1/instances/:id/restart": true,
}

func (f *Fake) caller(r *http.Request) string {
	h := r.Header.Get("Authorization")
	for _, c := range []struct{ tok, name string }{
		{f.Tokens.TenantUser, CallerTenantUser}, {f.Tokens.TenantAdmin, CallerTenantAdmin},
		{f.Tokens.AuthAdmin, CallerAuthAdmin}, {f.Tokens.Notifier, CallerNotifier},
	} {
		if c.tok != "" && h == "Bearer "+c.tok {
			return c.name
		}
	}
	return ""
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz":
		w.WriteHeader(200)
		return
	case strings.HasPrefix(r.URL.Path, "/_fake/") && r.Method == http.MethodPost:
		f.control(w, r)
		return
	case f.isOIDC(r.URL.Path):
		f.serveOIDC(w, r)
		return
	}
	caller := f.caller(r)
	if caller == "" {
		writeErr(w, 401, "unauthorized", "認証が必要です", nil)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var in map[string]any
	if r.Body != nil && (r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH" || r.Method == "DELETE") {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	f.Calls = append(f.Calls, Call{Caller: caller, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: in})
	f.tick()
	str := func(k string) string { s, _ := in[k].(string); return s }
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	route := r.Method + " /" + strings.Join(pattern(parts), "/")

	// どのサービスの経路か
	service := "tenant"
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/users"):
		service = "auth"
	case strings.HasPrefix(r.URL.Path, "/v1/messages"):
		service = "notifier"
	}
	allowed := false
	switch service {
	case "auth":
		allowed = caller == CallerAuthAdmin
	case "notifier":
		allowed = caller == CallerNotifier && r.Method == http.MethodGet
	case "tenant":
		allowed = caller == CallerTenantAdmin || (caller == CallerTenantUser && tenantUserRoutes[route])
	}
	if !allowed {
		if caller == CallerAuthAdmin || caller == CallerNotifier || caller == CallerTenantUser || caller == CallerTenantAdmin {
			if (service == "tenant") != (caller == CallerTenantUser || caller == CallerTenantAdmin) {
				// 別のサービスのトークン
				writeErr(w, 401, "unauthorized", "認証が必要です", nil)
				return
			}
		}
		writeErr(w, 403, "forbidden", "このトークンではこの操作はできません", nil)
		return
	}
	if e, ok := f.FailNext[route]; ok {
		delete(f.FailNext, route)
		writeErr(w, e.Status, e.Code, "テスト用のエラー", e.Fields)
		return
	}
	// user-portal のトークンでは actor_role=admin を名乗れない。
	if caller == CallerTenantUser {
		role := str("actor_role")
		if role == "" {
			role = r.URL.Query().Get("actor_role")
		}
		if role == "admin" {
			writeErr(w, 403, "forbidden", "このトークンでは actor_role は user だけを受け付けます", nil)
			return
		}
	}

	switch route {
	// auth の管理 API
	case "GET /v1/users":
		f.listUsers(w, r)
	case "GET /v1/users/:id":
		if u, ok := f.Users[parts[2]]; ok {
			writeJSON(w, 200, map[string]any{"user": u})
			return
		}
		writeErr(w, 404, "not_found", "ユーザーが見つかりません", nil)
	case "PATCH /v1/users/:id":
		f.patchUser(w, parts[2], in)
	case "PUT /v1/users/:id/groups":
		f.putGroups(w, parts[2], in)

	// tenant
	case "GET /v1/plugins":
		writeJSON(w, 200, map[string]any{"items": f.Plugins})
	case "GET /v1/netbox-ids/:id/availability":
		writeJSON(w, 200, f.availability(parts[2]))
	case "POST /v1/instances":
		f.createInstance(w, in)
	case "GET /v1/instances":
		if caller == CallerTenantUser && r.URL.Query().Get("owner_id") == "" {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"owner_id": "必須です"})
			return
		}
		f.listInstances(w, r)
	case "GET /v1/instances/:id":
		if it, ok := f.Instances[parts[2]]; ok {
			writeJSON(w, 200, map[string]any{"instance": it})
			return
		}
		writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
	case "GET /v1/instances/:id/events":
		if _, ok := f.Instances[parts[2]]; !ok {
			writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
			return
		}
		ev := f.Events[parts[2]]
		if ev == nil {
			ev = []Event{}
		}
		writeJSON(w, 200, map[string]any{"items": ev})
	case "POST /v1/instances/:id/approve", "POST /v1/instances/:id/reject", "POST /v1/instances/:id/retry",
		"PUT /v1/instances/:id/plugins", "DELETE /v1/instances/:id", "POST /v1/instances/:id/extend", "POST /v1/instances/:id/restart":
		if in == nil {
			in = map[string]any{}
		}
		for _, k := range []string{"actor_id", "actor_role"} {
			if str(k) == "" && r.URL.Query().Get(k) != "" {
				in[k] = r.URL.Query().Get(k)
			}
		}
		f.transition(w, parts, r.Method, in)
	case "GET /v1/stats":
		f.stats(w)
	case "GET /v1/jobs/:id/logs":
		f.Jobs.grow(time.Now())
		f.Jobs.serveLogs(w, r, parts[2])
	case "GET /v1/instances/:id/jobs":
		if _, ok := f.Instances[parts[2]]; !ok {
			writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
			return
		}
		f.Jobs.grow(time.Now())
		f.Jobs.serveInstanceJobs(w, r, parts[2])

	// notifier
	case "GET /v1/messages":
		f.listMessages(w, r)
	default:
		writeErr(w, 404, "not_found", "no route "+route, nil)
	}
}

// control は開発用の操作（撮影で特定の画面を作るため。devmock でだけ使う）。
//
//	POST /_fake/max_total?n=3            全体の上限を変える
//	POST /_fake/reset                    見本のデータに戻す
//	POST /_fake/client_group?id=…&group= クライアントに必要なグループを変える
//	POST /_fake/revoke?sub=…              利用者のアクセストークンを失効させる（auth でのログアウトに当たる）
//	POST /_fake/add_redirect?id=…&uri=…   クライアントの戻り先を足す（同じクライアントを別のポートでも動かす）
//	POST /_fake/restarted?id=…            いま再起動したことにする（続けて再起動しようとした画面を撮る）
func (f *Fake) control(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch r.URL.Path {
	case "/_fake/max_total":
		n, _ := strconv.Atoi(q.Get("n"))
		f.Mu(func() { f.MaxTotal = n })
	case "/_fake/reset":
		f.Mu(func() {
			f.Users, f.Instances, f.Events, f.Jobs = map[string]*User{}, map[string]*Instance{}, map[string][]Event{}, JobBook{}
			f.Plugins, f.Messages = nil, nil
		})
		f.Seed()
	case "/_fake/revoke":
		f.RevokeTokens(q.Get("sub"))
	case "/_fake/restarted":
		f.MarkRestarted(q.Get("id"), time.Now())
	case "/_fake/add_redirect":
		// 同じクライアントを別のポートでも動かすとき（撮影で、HaaS を有効にした管理者ポータルを足す）
		f.Mu(func() {
			if c, ok := f.oidc.clients[q.Get("id")]; ok {
				u := strings.TrimSuffix(q.Get("uri"), "/auth/callback")
				c.RedirectURIs = append(c.RedirectURIs, u+"/auth/callback")
				c.PostLogoutURIs = append(c.PostLogoutURIs, u+"/login")
			}
		})
	case "/_fake/client_group":
		f.Mu(func() {
			if c, ok := f.oidc.clients[q.Get("id")]; ok {
				c.RequiredGroup = q.Get("group")
			}
		})
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(204)
}

// pattern は ID の部分を :id に置き換える。
func pattern(parts []string) []string {
	out := slices.Clone(parts)
	if len(out) >= 3 {
		switch out[1] {
		case "users", "instances", "netbox-ids", "jobs":
			out[2] = ":id"
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string, fields map[string]string) {
	e := map[string]any{"code": code, "message": msg}
	if fields != nil {
		e["fields"] = fields
	}
	writeJSON(w, status, map[string]any{"error": e})
}

func paging(r *http.Request) (int, int) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if page < 1 {
		page = 1
	}
	if per < 1 || per > 200 {
		per = 50
	}
	return page, per
}

func slice[T any](xs []T, page, per int) []T {
	start := (page - 1) * per
	if start >= len(xs) {
		return []T{}
	}
	end := min(start+per, len(xs))
	return xs[start:end]
}

func randToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- auth の管理 API ---

const adminGroup = "naas-admin"

func (f *Fake) listUsers(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(r.URL.Query().Get("q"))
	group := r.URL.Query().Get("group")
	var out []*User
	for _, u := range f.Users {
		if group != "" && !u.inGroup(group) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(u.Email+" "+u.DisplayName), q) {
			continue
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	page, per := paging(r)
	writeJSON(w, 200, map[string]any{"items": slice(out, page, per), "total": len(out), "page": page, "per_page": per})
}

// enabledAdmins は有効な管理者（メール確認済みで無効化されていない人）の数（auth と同じ数え方）。
func (f *Fake) enabledAdmins() int {
	n := 0
	for _, u := range f.Users {
		if u.inGroup(adminGroup) && !u.Disabled && u.EmailVerified {
			n++
		}
	}
	return n
}

func (f *Fake) patchUser(w http.ResponseWriter, id string, in map[string]any) {
	u, ok := f.Users[id]
	if !ok {
		writeErr(w, 404, "not_found", "ユーザーが見つかりません", nil)
		return
	}
	d, ok := in["disabled"].(bool)
	if !ok {
		writeErr(w, 422, "validation_failed", "入力内容に誤りがあります", map[string]string{"disabled": "disabled（true か false）を指定してください"})
		return
	}
	if d && f.AuthLastAdminGuard && u.inGroup(adminGroup) && !u.Disabled && f.enabledAdmins() <= 1 {
		writeErr(w, 409, "last_admin", "最後の管理者は無効にできません", nil)
		return
	}
	u.Disabled = d
	if d {
		f.revokeLocked(u.ID)
	}
	writeJSON(w, 200, map[string]any{"user": u})
}

func (f *Fake) putGroups(w http.ResponseWriter, id string, in map[string]any) {
	u, ok := f.Users[id]
	if !ok {
		writeErr(w, 404, "not_found", "ユーザーが見つかりません", nil)
		return
	}
	raw, ok := in["groups"].([]any)
	if !ok {
		writeErr(w, 422, "validation_failed", "入力内容に誤りがあります", map[string]string{"groups": "groups（グループ名の配列）を指定してください"})
		return
	}
	groups := []string{}
	for _, g := range raw {
		s, _ := g.(string)
		if !slices.Contains(groups, s) {
			groups = append(groups, s)
		}
	}
	sort.Strings(groups)
	if f.AuthLastAdminGuard && u.inGroup(adminGroup) && !slices.Contains(groups, adminGroup) && !u.Disabled && f.enabledAdmins() <= 1 {
		writeErr(w, 409, "last_admin", "最後の管理者はグループから外せません", nil)
		return
	}
	u.Groups = groups
	writeJSON(w, 200, map[string]any{"user": u})
}

// --- tenant ---

var allStatuses = []string{"pending", "approved", "provisioning", "running", "updating", "failed", "rejected", "deleting", "deleted"}

func (f *Fake) availability(id string) map[string]any {
	id = netboxid.Normalize(id)
	if r := netboxid.Check(id); r != "" {
		return map[string]any{"available": false, "reason": r}
	}
	for _, it := range f.Instances {
		if it.NetboxID == id && it.Status != "deleted" {
			return map[string]any{"available": false, "reason": "taken"}
		}
	}
	return map[string]any{"available": true, "reason": nil}
}

func (f *Fake) createInstance(w http.ResponseWriter, in map[string]any) {
	str := func(k string) string { s, _ := in[k].(string); return s }
	id := strings.ToLower(strings.TrimSpace(str("netbox_id")))
	fields := map[string]string{}
	if r, _ := f.availability(id)["reason"].(string); r == "invalid_format" || r == "reserved" {
		fields["netbox_id"] = map[string]string{"invalid_format": "小文字の英数字とハイフンで 3〜30 文字にしてください（先頭と末尾は英数字、ハイフンの連続は不可）", "reserved": "この名前は予約されているため使えません"}[r]
	}
	plugins := []string{}
	var unknown []string
	if ps, ok := in["plugins"].([]any); ok {
		for _, p := range ps {
			s, _ := p.(string)
			if !slices.ContainsFunc(f.Plugins, func(x Plugin) bool { return x.Key == s }) {
				unknown = append(unknown, s)
				continue
			}
			if !slices.Contains(plugins, s) {
				plugins = append(plugins, s)
			}
		}
	}
	if len(unknown) > 0 {
		fields["plugins"] = "一覧にないプラグインです: " + strings.Join(unknown, ", ")
	}
	for _, k := range []string{"owner_id", "owner_email", "owner_name"} {
		if strings.TrimSpace(str(k)) == "" {
			fields[k] = "必須です"
		}
	}
	if len(fields) > 0 {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	if f.Quota > 0 {
		n := 0
		for _, it := range f.Instances {
			if it.OwnerID == str("owner_id") && it.Status != "deleted" && it.Status != "rejected" {
				n++
			}
		}
		if n >= f.Quota {
			writeErr(w, 409, "quota_exceeded", "持てるインスタンスの上限に達しています", nil)
			return
		}
	}
	if f.availability(id)["reason"] == "taken" {
		writeErr(w, 409, "netbox_id_taken", "この netbox_id はすでに使われています", map[string]string{"netbox_id": "すでに使われています"})
		return
	}
	now := time.Now().UTC()
	// tenant と同じく、mcp_enabled を省いたら有効
	mcp := true
	if v, ok := in["mcp_enabled"].(bool); ok {
		mcp = v
	}
	it := &Instance{
		ID: f.nextID("I"), NetboxID: id, OwnerID: str("owner_id"), OwnerEmail: str("owner_email"), OwnerName: str("owner_name"),
		Status: "pending", Plugins: plugins, Note: str("note"), CreatedAt: now, UpdatedAt: now, MCPEnabled: mcp,
	}
	f.fill(it)
	f.Instances[it.ID] = it
	f.Events[it.ID] = append(f.Events[it.ID], Event{ID: f.nextID("E"), InstanceID: it.ID, ActorID: it.OwnerID, ActorRole: "user", Type: "requested",
		Detail: map[string]any{"netbox_id": id, "plugins": plugins, "mcp_enabled": mcp, "note": it.Note}, CreatedAt: now})
	writeJSON(w, 201, map[string]any{"instance": it})
}

func (f *Fake) listInstances(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	owner, q := qs.Get("owner_id"), strings.ToLower(qs.Get("q"))
	// status はカンマ区切りで複数指定できる
	var statuses []string
	if sv := qs.Get("status"); sv != "" {
		for _, st := range strings.Split(sv, ",") {
			st = strings.TrimSpace(st)
			if !slices.Contains(allStatuses, st) {
				writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"status": "不明な状態です: " + st})
				return
			}
			statuses = append(statuses, st)
		}
	}
	var out []*Instance
	for _, it := range f.Instances {
		if owner != "" && it.OwnerID != owner {
			continue
		}
		if len(statuses) > 0 && !slices.Contains(statuses, it.Status) {
			continue
		}
		if len(statuses) == 0 && it.Status == "deleted" {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(it.NetboxID+" "+it.OwnerEmail+" "+it.OwnerName), q) {
			continue
		}
		out = append(out, it)
	}
	switch qs.Get("sort") {
	case "", "created_at_desc":
		sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	case "created_at_asc":
		sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	default:
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"sort": "created_at_desc か created_at_asc を指定してください"})
		return
	}
	page, per := paging(r)
	writeJSON(w, 200, map[string]any{"items": slice(out, page, per), "total": len(out), "page": page, "per_page": per})
}

// capacityUsed は全体の上限に数える件数（design.md 5 章）。
func (f *Fake) capacityUsed() int {
	n := 0
	for _, it := range f.Instances {
		switch it.Status {
		case "approved", "provisioning", "running", "updating", "failed", "deleting":
			n++
		}
	}
	return n
}

func isBusy(s string) bool {
	return s == "approved" || s == "provisioning" || s == "updating" || s == "deleting"
}

func (f *Fake) stats(w http.ResponseWriter) {
	by := map[string]int{}
	for _, st := range allStatuses {
		by[st] = 0
	}
	waiting, running := 0, 0
	for _, it := range f.Instances {
		by[it.Status]++
		if isBusy(it.Status) {
			if it.QueuePosition > 0 {
				waiting++
			} else {
				running++
			}
		}
	}
	writeJSON(w, 200, map[string]any{
		"by_status": by,
		"capacity":  map[string]int{"max": f.MaxTotal, "used": f.capacityUsed()},
		"queue":     map[string]int{"waiting": waiting, "running": running},
	})
}

// enqueue は処理を順番待ちの最後に入れる（自分の前の件数を位置にする。0 ならすぐ始まる）。
func (f *Fake) enqueue(it *Instance) {
	n := 0
	for _, o := range f.Instances {
		if o.ID != it.ID && isBusy(o.Status) {
			n++
		}
	}
	it.QueuePosition = n
}

// dequeue は処理が 1 つ終わったので、順番待ちを 1 つずつ進める。
func (f *Fake) dequeue() {
	for _, o := range f.Instances {
		if o.QueuePosition > 0 {
			o.QueuePosition--
		}
	}
}

func (f *Fake) transition(w http.ResponseWriter, parts []string, method string, in map[string]any) {
	it, ok := f.Instances[parts[2]]
	if !ok {
		writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
		return
	}
	str := func(k string) string { s, _ := in[k].(string); return s }
	if str("actor_id") == "" {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"actor_id": "必須です"})
		return
	}
	action := "delete"
	if len(parts) > 3 {
		action = parts[3]
	}
	role := str("actor_role")
	switch action {
	case "approve", "reject", "retry":
		if role == "" {
			role = "admin"
		}
		if role != "admin" {
			writeErr(w, 403, "forbidden", "この操作は管理者だけが行えます", nil)
			return
		}
	default:
		if role != "user" && role != "admin" {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"actor_role": "user か admin を指定してください"})
			return
		}
		if role == "user" && str("actor_id") != it.OwnerID {
			// 再起動は、他人のものを見つからないものと同じ 404 にする（tenant の restart と同じ）
			if action == "restart" {
				writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
				return
			}
			writeErr(w, 403, "forbidden", "自分のインスタンスだけを操作できます", nil)
			return
		}
	}
	now := time.Now().UTC()
	from := it.Status
	bad := func() {
		writeErr(w, 409, "invalid_state", "状態 "+it.Status+" ではこの操作を行えません", nil)
	}
	evType := ""
	detail := map[string]any{}
	switch action {
	case "approve":
		if it.Status != "pending" {
			bad()
			return
		}
		if f.MaxTotal > 0 && f.capacityUsed() >= f.MaxTotal {
			writeErr(w, 409, "capacity_exceeded", "サービス全体のインスタンス数が上限に達しています", nil)
			return
		}
		it.Status, it.ApprovedBy, evType = "approved", str("actor_id"), "approved"
		f.enqueue(it)
	case "reject":
		if it.Status != "pending" {
			bad()
			return
		}
		reason := strings.TrimSpace(str("reason"))
		it.Status, it.RejectReason, evType = "rejected", reason, "rejected"
		detail["reason"] = reason
	case "retry":
		if it.Status != "failed" || it.FailedJobType == "" {
			bad()
			return
		}
		// 戻り先は失敗したジョブの種類で決まる（design.md 5 章）。
		next := map[string]string{"provision": "provisioning", "reconfigure": "updating", "restart": "updating", "destroy": "deleting"}[it.FailedJobType]
		detail["failed_job_type"] = it.FailedJobType
		it.job = ""
		if it.FailedJobType == "restart" {
			it.job, it.lastRestart = "restart", now
		}
		it.Status, it.LastError, it.FailedJobType, evType = next, "", "", "retried"
		f.enqueue(it)
	case "plugins":
		// tenant と同じく、plugins を省けばプラグインは今のまま、mcp_enabled を省けば MCP サーバーは今のまま
		raw, hasPlugins := in["plugins"].([]any)
		_, hasMCP := in["mcp_enabled"].(bool)
		if !hasPlugins && !hasMCP {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"plugins": "plugins か mcp_enabled のどちらかが必要です"})
			return
		}
		if it.Status != "running" {
			bad()
			return
		}
		ps := slices.Clone(it.Plugins)
		if hasPlugins {
			ps = []string{}
			for _, p := range raw {
				s, _ := p.(string)
				ps = append(ps, s)
			}
		}
		detail["old"], detail["new"] = it.Plugins, ps
		// mcp_enabled を省いたら今のまま（tenant と同じ）
		detail["old_mcp_enabled"] = it.MCPEnabled
		if v, ok := in["mcp_enabled"].(bool); ok {
			it.MCPEnabled = v
		}
		detail["new_mcp_enabled"] = it.MCPEnabled
		it.Plugins, it.Status, evType = ps, "updating", "plugins_changed"
		it.LastRollbackAt, it.job = nil, ""
		f.enqueue(it)
	case "restart":
		// tenant と同じ順に確かめる：持ち主（上で 404）→ 稼働中か（409）→ 利用者だけ前の再起動からの間隔（429）
		if it.Status != "running" {
			bad()
			return
		}
		if role == "user" && !it.lastRestart.IsZero() && now.Sub(it.lastRestart) < RestartCooldown {
			writeRestartCooldown(w, RestartCooldown-now.Sub(it.lastRestart))
			return
		}
		it.lastRestart = now
		it.Status, it.job, evType = "updating", "restart", "restart_requested"
		f.enqueue(it)
		it.jobID = f.Jobs.add(Job{ID: f.nextID("JOB"), InstanceID: it.ID, Type: "restart", Status: "queued", CreatedAt: now}, now).ID
	case "extend":
		if it.Status == "deleting" || it.Status == "deleted" || it.ExpiresAt == nil {
			bad()
			return
		}
		if role == "user" && !it.extendable(now) {
			writeErr(w, 409, "extend_not_available", "まだ延長できません", nil)
			return
		}
		t := it.ExpiresAt.Add(ExtendBy)
		detail["old_expires_at"], detail["new_expires_at"] = it.ExpiresAt.Format(time.RFC3339), t.Format(time.RFC3339)
		it.ExpiresAt, evType = &t, "extended"
	case "delete":
		switch it.Status {
		case "pending", "rejected":
			it.Status, evType, it.DeleteReason = "deleted", "deleted", "withdrawn"
			it.DeletedAt = &now
		case "running", "failed":
			it.Status, evType, it.DeleteReason = "deleting", "delete_requested", role
			it.FailedJobType = ""
			f.enqueue(it)
		default:
			bad()
			return
		}
	}
	detail["from"], detail["to"] = from, it.Status
	it.UpdatedAt = now
	if f.Advance > 0 {
		it.advanceAt = now.Add(f.Advance)
	}
	f.Events[it.ID] = append(f.Events[it.ID], Event{ID: f.nextID("E"), InstanceID: it.ID, ActorID: str("actor_id"), ActorRole: role, Type: evType, Detail: detail, CreatedAt: now})
	writeJSON(w, 200, map[string]any{"instance": it})
}

// tick は Advance が設定されていれば、時間のたった処理中のものを次の状態へ進める。
// 順番待ちのものは、前の処理が終わるまで進めない。
// 履歴は tenant と同じく job_started / job_succeeded（detail.job_type 付き）で残す。
func (f *Fake) tick() {
	if f.Advance <= 0 {
		return
	}
	now := time.Now()
	ids := make([]string, 0, len(f.Instances))
	for id := range f.Instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		it := f.Instances[id]
		if it.advanceAt.IsZero() || now.Before(it.advanceAt) || it.QueuePosition > 0 {
			continue
		}
		var next, ev, jobType string
		switch it.Status {
		case "approved":
			next, ev, jobType = "provisioning", "job_started", "provision"
		case "provisioning":
			next, ev, jobType = "running", "job_succeeded", "provision"
		case "updating":
			next, ev, jobType = "running", "job_succeeded", "reconfigure"
			if it.job == "restart" {
				jobType = "restart"
				f.Jobs.finishRestart(it.jobID, restartScript(now, "naas-t-"+it.NetboxID, []string{"postgres", "redis", "netbox", "netbox-worker"},
					"netbox", "WSGI app 0 (mountpoint='') ready in 3 seconds on interpreter 0x7f2c"), now)
				it.job, it.jobID = "", ""
			}
		case "deleting":
			next, ev, jobType = "deleted", "job_succeeded", "destroy"
		default:
			it.advanceAt = time.Time{}
			continue
		}
		detail := map[string]any{"job_type": jobType, "attempts": 1, "from": it.Status, "to": next}
		it.Status, it.UpdatedAt = next, now.UTC()
		if next == "running" {
			it.NetboxVersion, it.NetboxImage, it.LastError = "4.3.2", "naas-netbox:4.3.2-0123456789ab", ""
			if it.ExpiresAt == nil {
				t := now.UTC().Add(TTL)
				it.ExpiresAt = &t
			}
			detail["netbox_version"] = it.NetboxVersion
		}
		f.Events[it.ID] = append(f.Events[it.ID], Event{ID: f.nextID("E"), InstanceID: it.ID, ActorRole: "system", Type: ev, Detail: detail, CreatedAt: now.UTC()})
		if next == "deleted" {
			t := now.UTC()
			it.DeletedAt = &t
			f.Events[it.ID] = append(f.Events[it.ID], Event{ID: f.nextID("E"), InstanceID: it.ID, ActorRole: "system", Type: "deleted", CreatedAt: now.UTC()})
		}
		it.advanceAt = now.Add(f.Advance)
		if next == "running" || next == "deleted" {
			it.advanceAt = time.Time{}
			f.dequeue()
		}
	}
}

// writeRestartCooldown は 429 restart_cooldown（tenant と同じく、待つ秒数を本文と Retry-After の両方に入れる）。
func writeRestartCooldown(w http.ResponseWriter, wait time.Duration) {
	sec := int((wait + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(sec))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
		"code": "restart_cooldown", "message": "前の再起動から時間がたっていません", "retry_after_seconds": sec,
	}})
}

// MarkRestarted は、利用者が at に再起動したことにする（撮影と試験で、間隔をあけずに再起動した画面を作る）。
func (f *Fake) MarkRestarted(id string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if it, ok := f.Instances[id]; ok {
		it.lastRestart = at
	}
}

// --- notifier ---

func (f *Fake) listMessages(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	var out []Message
	for _, m := range f.Messages {
		if status == "" || m.Status == status {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	page, per := paging(r)
	writeJSON(w, 200, map[string]any{"items": slice(out, page, per), "total": len(out), "page": page, "per_page": per})
}

// Mu は偽物の状態を、ロックを取ったまま読み書きする（テスト用）。
func (f *Fake) Mu(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

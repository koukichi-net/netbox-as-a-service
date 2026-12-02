package fakeupstream

// HaaS の偽物：haas-tenant（docs/haas-design.md 5.1）と haas-control（5.2）を 1 つの http.Handler で真似る。
// 2 つの経路はぶつからない（haas-control は /v1/instances/{id}/hs の下）ので、試験と devmock では同じ URL を
// haas-tenant と haas-control の両方に使う。設計書に無い細部は internal/haasapi の説明に合わせる。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasid"
)

// 呼び出し元の種類（HaaS.Calls に残す）。
const (
	CallerHaaSUser     = "haas-user"          // haas-user-portal → haas-tenant
	CallerHaaSAdmin    = "haas-admin"         // admin-portal → haas-tenant
	CallerControlUser  = "haas-control-user"  // haas-user-portal → haas-control
	CallerControlAdmin = "haas-control-admin" // admin-portal → haas-control
)

// HaaSTokens は HaaS の呼び出し元ごとのトークン。haas-tenant 用と haas-control 用は別の値。
type HaaSTokens struct {
	User         string // haas-user-portal → haas-tenant
	Admin        string // admin-portal → haas-tenant
	ControlUser  string // haas-user-portal → haas-control
	ControlAdmin string // admin-portal → haas-control
}

// HInstance は haas-tenant の instance。
type HInstance struct {
	ID               string     `json:"id"`
	HeadscaleID      string     `json:"headscale_id"`
	FQDN             string     `json:"fqdn"`
	URL              string     `json:"url"`
	OwnerID          string     `json:"owner_id"`
	OwnerEmail       string     `json:"owner_email"`
	OwnerName        string     `json:"owner_name"`
	Status           string     `json:"status"`
	Note             string     `json:"note"`
	RejectReason     string     `json:"reject_reason"`
	HeadscaleVersion string     `json:"headscale_version"`
	HeadscaleImage   string     `json:"headscale_image"`
	LastError        string     `json:"last_error"`
	QueuePosition    int        `json:"queue_position"`
	ExpiresAt        *time.Time `json:"expires_at"`
	ApprovedBy       string     `json:"approved_by"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	DeletedAt        *time.Time `json:"deleted_at"`
	FailedJobType    string     `json:"failed_job_type"`
	DeleteReason     string     `json:"delete_reason"`
	LastRollbackAt   *time.Time `json:"last_rollback_at"`
	// Settings は settings（クライアントシークレットは ClientSecret に分けて持つ）。
	Settings     map[string]any `json:"-"`
	ClientSecret string         `json:"-"`
	advanceAt    time.Time
	// job、jobID、lastRestart は Instance と同じ（再起動のジョブと、利用者の再起動の間隔。応答には出さない）。
	job         string
	jobID       string
	lastRestart time.Time
}

func (in HInstance) extendableFrom() *time.Time {
	if in.ExpiresAt == nil {
		return nil
	}
	t := in.ExpiresAt.Add(-ExtendWindow)
	return &t
}

func (in HInstance) extendable(now time.Time) bool {
	from := in.extendableFrom()
	switch in.Status {
	case "running", "updating", "failed":
		return from != nil && !now.Before(*from)
	}
	return false
}

func (in HInstance) MarshalJSON() ([]byte, error) {
	type plain HInstance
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
		HeadscaleVersion *string    `json:"headscale_version"`
		HeadscaleImage   *string    `json:"headscale_image"`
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
		ActiveJobType    string     `json:"active_job_type,omitempty"`
	}{plain(in), nullIfEmpty(in.RejectReason), nullIfEmpty(in.HeadscaleVersion), nullIfEmpty(in.HeadscaleImage),
		nullIfEmpty(in.LastError), nullIfEmpty(in.ApprovedBy), qp, failedJob, nullIfEmpty(in.DeleteReason),
		in.extendable(time.Now()), in.extendableFrom(), days(TTL), days(ExtendBy), days(ExtendWindow), activeJobType(in.Status, in.job)})
}

// HaaS は haas-tenant と haas-control の偽物。
type HaaS struct {
	mu         sync.Mutex
	Tokens     HaaSTokens
	BaseDomain string
	Scheme     string
	Quota      int           // 0 なら上限なし
	MaxTotal   int           // 0 なら無制限
	Advance    time.Duration // 0 なら状態を自動で進めない
	Instances  map[string]*HInstance
	Events     map[string][]Event
	// HS はインスタンスごとの Headscale の中身（ユーザー、端末、キー、ポリシー）。
	HS map[string]*Headscale
	// Unreachable にあるインスタンスは、haas-control が Headscale に届かない（502 upstream_unavailable）。
	Unreachable map[string]bool
	// OperatorKeyRejected にあるインスタンスは、運営用の API キーが無効になっている（502 operator_key_rejected）。
	// 作り直し（POST .../reconfigure）で直る。
	OperatorKeyRejected map[string]bool
	// RateWindow は、設定の変更と作り直しを続けて受け付けない時間（haas-tenant と同じ 30 秒。0 なら制限しない）。
	RateWindow time.Duration
	lastChange map[string]time.Time
	// FailNext は「メソッド パターン」（例 "POST /v1/instances/:id/hs/users"）に一度だけ返すエラー（テスト用）。
	FailNext map[string]FakeError
	// Delay は「メソッド パターン」ごとの応答の遅れ（テスト用。遅れているあいだは鍵を持たない。呼び出し元が切れば待つのをやめる）。
	Delay map[string]time.Duration
	// Jobs は構築ジョブとそのログ（jobs.go）。
	Jobs  JobBook
	Calls []Call
	seq   int
}

// NewHaaS は HaaS の偽物を作る。
func NewHaaS(tokens HaaSTokens, baseDomain string) *HaaS {
	return &HaaS{
		Tokens: tokens, BaseDomain: baseDomain, Scheme: "https",
		Instances: map[string]*HInstance{}, Events: map[string][]Event{}, HS: map[string]*Headscale{},
		Unreachable: map[string]bool{}, FailNext: map[string]FakeError{}, OperatorKeyRejected: map[string]bool{},
		RateWindow: 30 * time.Second, lastChange: map[string]time.Time{}, Jobs: JobBook{},
	}
}

// rateLimited は、前の設定の変更・作り直しの受け付けから RateWindow がたっていなければ 429 を返す。
func (h *HaaS) rateLimited(w http.ResponseWriter, id string) bool {
	if h.RateWindow > 0 && time.Since(h.lastChange[id]) < h.RateWindow {
		// Retry-After は RateWindow の秒数（既定は 30。切り上げ）
		w.Header().Set("Retry-After", strconv.Itoa(int((h.RateWindow+time.Second-1)/time.Second)))
		writeErr(w, 429, "too_many_requests", "少し待ってから、もう一度お試しください", nil)
		return true
	}
	return false
}

func (h *HaaS) nextID(prefix string) string {
	h.seq++
	return fmt.Sprintf("01JH%s%019d", strings.ToUpper(prefix), h.seq)
}

func (h *HaaS) fill(in *HInstance) {
	in.FQDN = in.HeadscaleID + "." + h.BaseDomain
	in.URL = h.Scheme + "://" + in.FQDN
}

// AddInstance はインスタンスを足す（Settings が無ければ既定値）。
func (h *HaaS) AddInstance(in HInstance) *HInstance {
	h.mu.Lock()
	defer h.mu.Unlock()
	if in.ID == "" {
		in.ID = h.nextID("I")
	}
	h.fill(&in)
	if in.CreatedAt.IsZero() {
		in.CreatedAt = time.Now().UTC()
	}
	if in.UpdatedAt.IsZero() {
		in.UpdatedAt = in.CreatedAt
	}
	if in.Settings == nil {
		in.Settings = defaultHSettings(in.HeadscaleID)
	}
	h.Instances[in.ID] = &in
	if _, ok := h.HS[in.ID]; !ok {
		h.HS[in.ID] = newHeadscale()
	}
	return &in
}

func (h *HaaS) AddEvent(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.ID == "" {
		e.ID = h.nextID("E")
	}
	h.Events[e.InstanceID] = append(h.Events[e.InstanceID], e)
}

// Instance はインスタンスの写しを返す。
func (h *HaaS) Instance(id string) HInstance {
	h.mu.Lock()
	defer h.mu.Unlock()
	return *h.Instances[id]
}

// Headscale はインスタンスの Headscale の中身を、ロックを取ったまま fn に渡す（テスト用）。
func (h *HaaS) Headscale(id string, fn func(*Headscale)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(h.HS[id])
}

// Mu は偽物の状態を、ロックを取ったまま読み書きする（テスト用）。
func (h *HaaS) Mu(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn()
}

// CallLog は「呼び出し元 メソッド パス」の一覧を返す。
func (h *HaaS) CallLog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.Calls))
	for _, c := range h.Calls {
		out = append(out, c.String())
	}
	return out
}

// CallsTo は記録のうち、パスに sub を含むものを返す。
func (h *HaaS) CallsTo(sub string) []Call {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Call
	for _, c := range h.Calls {
		if strings.Contains(c.Path, sub) {
			out = append(out, c)
		}
	}
	return out
}

func (h *HaaS) caller(r *http.Request) string {
	a := r.Header.Get("Authorization")
	for _, c := range []struct{ tok, name string }{
		{h.Tokens.User, CallerHaaSUser}, {h.Tokens.Admin, CallerHaaSAdmin},
		{h.Tokens.ControlUser, CallerControlUser}, {h.Tokens.ControlAdmin, CallerControlAdmin},
	} {
		if c.tok != "" && a == "Bearer "+c.tok {
			return c.name
		}
	}
	return ""
}

// haasUserRoutes は haas_user_portal_api_token で通る haas-tenant の経路（haas-control の経路は別に扱う）。
var haasUserRoutes = map[string]bool{
	"GET /v1/headscale-ids/:id/availability": true, "POST /v1/instances": true, "GET /v1/instances": true,
	"GET /v1/instances/:id": true, "DELETE /v1/instances/:id": true, "POST /v1/instances/:id/extend": true,
	"GET /v1/instances/:id/settings": true, "PUT /v1/instances/:id/settings": true, "POST /v1/settings/import": true,
	"GET /v1/instances/:id/config": true, "POST /v1/instances/:id/reconfigure": true, "POST /v1/instances/:id/restart": true,
}

// hpattern は ID の部分を :id などに置き換える。
func hpattern(parts []string) []string {
	out := slices.Clone(parts)
	if len(out) >= 3 && (out[1] == "instances" || out[1] == "headscale-ids" || out[1] == "jobs") {
		out[2] = ":id"
	}
	// /v1/instances/:id/hs/<種類>/<ID>/…
	if len(out) >= 6 && out[3] == "hs" && out[5] != "register" && out[4] != "policy" {
		out[5] = ":" + strings.TrimSuffix(out[4], "s")
	}
	return out
}

func (h *HaaS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(200)
		return
	}
	caller := h.caller(r)
	if caller == "" {
		writeErr(w, 401, "unauthorized", "認証が必要です", nil)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	route := r.Method + " /" + strings.Join(hpattern(parts), "/")
	h.mu.Lock()
	delay := h.Delay[route]
	h.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var in map[string]any
	if r.Method == "POST" || r.Method == "PUT" || r.Method == "DELETE" {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&in)
	}
	if in == nil {
		in = map[string]any{}
	}
	h.Calls = append(h.Calls, Call{Caller: caller, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: in})
	h.tick()
	if e, ok := h.FailNext[route]; ok {
		if e.Skip > 0 {
			e.Skip--
			h.FailNext[route] = e
		} else {
			delete(h.FailNext, route)
			writeErr(w, e.Status, e.Code, "テスト用のエラー", e.Fields)
			return
		}
	}
	isControl := caller == CallerControlUser || caller == CallerControlAdmin
	if len(parts) >= 4 && parts[0] == "v1" && parts[1] == "instances" && parts[3] == "hs" {
		if !isControl {
			writeErr(w, 401, "unauthorized", "haas-control のトークンではありません", nil)
			return
		}
		h.control(w, r, caller, parts, route, in)
		return
	}
	if isControl {
		writeErr(w, 401, "unauthorized", "haas-tenant のトークンではありません", nil)
		return
	}
	if caller == CallerHaaSUser && !haasUserRoutes[route] {
		writeErr(w, 403, "forbidden", "このトークンではこの操作はできません", nil)
		return
	}
	str := func(k string) string { s, _ := in[k].(string); return s }
	if caller == CallerHaaSUser {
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
	case "GET /v1/headscale-ids/:id/availability":
		writeJSON(w, 200, h.availability(parts[2]))
	case "POST /v1/instances":
		h.create(w, in)
	case "GET /v1/instances":
		if caller == CallerHaaSUser && r.URL.Query().Get("owner_id") == "" {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"owner_id": "必須です"})
			return
		}
		h.list(w, r)
	case "GET /v1/instances/:id":
		if it, ok := h.Instances[parts[2]]; ok {
			writeJSON(w, 200, map[string]any{"instance": it})
			return
		}
		writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
	case "GET /v1/instances/:id/events":
		if _, ok := h.Instances[parts[2]]; !ok {
			writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
			return
		}
		ev := h.Events[parts[2]]
		if ev == nil {
			ev = []Event{}
		}
		writeJSON(w, 200, map[string]any{"items": ev})
	case "GET /v1/instances/:id/settings":
		it, ok := h.Instances[parts[2]]
		if !ok {
			writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
			return
		}
		if !h.ownerOK(w, r, caller, it) {
			return
		}
		writeJSON(w, 200, map[string]any{"settings": it.publicSettings()})
	case "PUT /v1/instances/:id/settings":
		h.putSettings(w, parts[2], in)
	case "POST /v1/instances/:id/reconfigure":
		h.reconfigure(w, parts[2], in)
	case "POST /v1/settings/import":
		h.importConfig(w, str("config_yaml"), str("headscale_id"))
	case "GET /v1/instances/:id/config":
		it, ok := h.Instances[parts[2]]
		if !ok {
			writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
			return
		}
		if !h.ownerOK(w, r, caller, it) {
			return
		}
		w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+it.HeadscaleID+`-config.yaml"`)
		_, _ = w.Write([]byte(h.exportConfig(it)))
	case "POST /v1/instances/:id/approve", "POST /v1/instances/:id/reject", "POST /v1/instances/:id/retry",
		"DELETE /v1/instances/:id", "POST /v1/instances/:id/extend", "POST /v1/instances/:id/restart":
		for _, k := range []string{"actor_id", "actor_role"} {
			if str(k) == "" && r.URL.Query().Get(k) != "" {
				in[k] = r.URL.Query().Get(k)
			}
		}
		h.transition(w, parts, in)
	case "GET /v1/stats":
		h.stats(w)
	case "GET /v1/jobs/:id/logs":
		h.Jobs.grow(time.Now())
		h.Jobs.serveLogs(w, r, parts[2])
	case "GET /v1/instances/:id/jobs":
		if _, ok := h.Instances[parts[2]]; !ok {
			writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
			return
		}
		h.Jobs.grow(time.Now())
		h.Jobs.serveInstanceJobs(w, r, parts[2])
	default:
		writeErr(w, 404, "not_found", "no route "+route, nil)
	}
}

// ownerOK は持ち主を確かめる。admin-portal 以外のトークンでは ?actor_id=<本人>&actor_role=user が必須（haas-tenant と同じ）。
func (h *HaaS) ownerOK(w http.ResponseWriter, r *http.Request, caller string, it *HInstance) bool {
	q := r.URL.Query()
	if caller != CallerHaaSAdmin && (q.Get("actor_id") == "" || q.Get("actor_role") != "user") {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"actor_id": "actor_id と actor_role=user が必要です"})
		return false
	}
	if q.Get("actor_role") == "user" && q.Get("actor_id") != it.OwnerID {
		writeErr(w, 403, "forbidden", "自分のインスタンスだけを操作できます", nil)
		return false
	}
	return true
}

func (h *HaaS) availability(id string) map[string]any {
	id = haasid.Normalize(id)
	if r := haasid.Check(id); r != "" {
		return map[string]any{"available": false, "reason": r}
	}
	for _, it := range h.Instances {
		if it.HeadscaleID == id && it.Status != "deleted" {
			return map[string]any{"available": false, "reason": "taken"}
		}
	}
	return map[string]any{"available": true, "reason": nil}
}

func (h *HaaS) create(w http.ResponseWriter, in map[string]any) {
	str := func(k string) string { s, _ := in[k].(string); return s }
	id := haasid.Normalize(str("headscale_id"))
	fields := map[string]string{}
	if r, _ := h.availability(id)["reason"].(string); r == "invalid_format" || r == "reserved" {
		fields["headscale_id"] = map[string]string{"invalid_format": "小文字の英数字とハイフンで 3〜30 文字にしてください（先頭と末尾は英数字、ハイフンの連続は不可）", "reserved": "この名前は予約されているため使えません"}[r]
	}
	for _, k := range []string{"owner_id", "owner_email", "owner_name"} {
		if strings.TrimSpace(str(k)) == "" {
			fields[k] = "必須です"
		}
	}
	settings := defaultHSettings(id)
	secret := ""
	if s, ok := in["settings"].(map[string]any); ok {
		merged, sec, ferr := mergeSettings(settings, s, h.BaseDomain, id)
		for k, v := range prefixed(ferr) {
			fields[k] = v
		}
		settings, secret = merged, sec
		if oidcSecretMissing(settings, secret) {
			fields["settings.oidc.client_secret"] = "OIDC を有効にするには、クライアントシークレットが必要です"
		}
	}
	if len(fields) > 0 {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	if h.Quota > 0 {
		n := 0
		for _, it := range h.Instances {
			if it.OwnerID == str("owner_id") && it.Status != "deleted" && it.Status != "rejected" {
				n++
			}
		}
		if n >= h.Quota {
			writeErr(w, 409, "quota_exceeded", "持てるインスタンスの上限に達しています", nil)
			return
		}
	}
	if h.availability(id)["reason"] == "taken" {
		writeErr(w, 409, "headscale_id_taken", "この headscale_id はすでに使われています", map[string]string{"headscale_id": "すでに使われています"})
		return
	}
	now := time.Now().UTC()
	it := &HInstance{ID: h.nextID("I"), HeadscaleID: id, OwnerID: str("owner_id"), OwnerEmail: str("owner_email"), OwnerName: str("owner_name"),
		Status: "pending", Note: str("note"), CreatedAt: now, UpdatedAt: now, Settings: settings, ClientSecret: secret}
	h.fill(it)
	h.Instances[it.ID] = it
	h.HS[it.ID] = newHeadscale()
	h.Events[it.ID] = append(h.Events[it.ID], Event{ID: h.nextID("E"), InstanceID: it.ID, ActorID: it.OwnerID, ActorRole: "user", Type: "requested",
		Detail: map[string]any{"headscale_id": id, "note": it.Note}, CreatedAt: now})
	writeJSON(w, 201, map[string]any{"instance": it})
}

func (h *HaaS) list(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	owner, q := qs.Get("owner_id"), strings.ToLower(qs.Get("q"))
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
	var out []*HInstance
	for _, it := range h.Instances {
		if owner != "" && it.OwnerID != owner {
			continue
		}
		if len(statuses) > 0 && !slices.Contains(statuses, it.Status) {
			continue
		}
		if len(statuses) == 0 && it.Status == "deleted" {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(it.HeadscaleID+" "+it.OwnerEmail+" "+it.OwnerName), q) {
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

func (h *HaaS) capacityUsed() int {
	n := 0
	for _, it := range h.Instances {
		switch it.Status {
		case "approved", "provisioning", "running", "updating", "failed", "deleting":
			n++
		}
	}
	return n
}

func (h *HaaS) stats(w http.ResponseWriter) {
	by := map[string]int{}
	for _, st := range allStatuses {
		by[st] = 0
	}
	waiting, running := 0, 0
	for _, it := range h.Instances {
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
		"capacity":  map[string]int{"max": h.MaxTotal, "used": h.capacityUsed()},
		"queue":     map[string]int{"waiting": waiting, "running": running},
	})
}

func (h *HaaS) enqueue(it *HInstance) {
	n := 0
	for _, o := range h.Instances {
		if o.ID != it.ID && isBusy(o.Status) {
			n++
		}
	}
	it.QueuePosition = n
}

func (h *HaaS) dequeue() {
	for _, o := range h.Instances {
		if o.QueuePosition > 0 {
			o.QueuePosition--
		}
	}
}

func (h *HaaS) transition(w http.ResponseWriter, parts []string, in map[string]any) {
	it, ok := h.Instances[parts[2]]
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
			// 再起動は、他人のものを見つからないものと同じ 404 にする（haas-tenant の restart と同じ）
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
		if h.MaxTotal > 0 && h.capacityUsed() >= h.MaxTotal {
			writeErr(w, 409, "capacity_exceeded", "サービス全体のインスタンス数が上限に達しています", nil)
			return
		}
		it.Status, it.ApprovedBy, evType = "approved", str("actor_id"), "approved"
		h.enqueue(it)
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
		next := map[string]string{"provision": "provisioning", "reconfigure": "updating", "restart": "updating", "destroy": "deleting"}[it.FailedJobType]
		detail["failed_job_type"] = it.FailedJobType
		it.job = ""
		if it.FailedJobType == "restart" {
			it.job, it.lastRestart = "restart", now
		}
		it.Status, it.LastError, it.FailedJobType, evType = next, "", "", "retried"
		h.enqueue(it)
	case "restart":
		// haas-tenant と同じ順に確かめる：持ち主（上で 404）→ 稼働中か（409）→ 利用者だけ前の再起動からの間隔（429）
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
		h.enqueue(it)
		it.jobID = h.Jobs.add(Job{ID: h.nextID("JOB"), InstanceID: it.ID, Type: "restart", Status: "queued", CreatedAt: now}, now).ID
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
		detail["from"], detail["to"] = it.ExpiresAt.Format(time.RFC3339), t.Format(time.RFC3339)
		it.ExpiresAt, evType = &t, "extended"
	case "delete":
		switch it.Status {
		case "pending", "rejected":
			it.Status, evType, it.DeleteReason = "deleted", "deleted", "withdrawn"
			it.DeletedAt = &now
		case "running", "failed":
			it.Status, evType, it.DeleteReason = "deleting", "delete_requested", role
			it.FailedJobType = ""
			h.enqueue(it)
		default:
			bad()
			return
		}
	}
	if action != "extend" {
		detail["from"], detail["to"] = from, it.Status
	}
	it.UpdatedAt = now
	if h.Advance > 0 {
		it.advanceAt = now.Add(h.Advance)
	}
	h.Events[it.ID] = append(h.Events[it.ID], Event{ID: h.nextID("E"), InstanceID: it.ID, ActorID: str("actor_id"), ActorRole: role, Type: evType, Detail: detail, CreatedAt: now})
	writeJSON(w, 200, map[string]any{"instance": it})
}

// tick は Advance が設定されていれば、時間のたった処理中のものを次の状態へ進める。
func (h *HaaS) tick() {
	if h.Advance <= 0 {
		return
	}
	now := time.Now()
	ids := make([]string, 0, len(h.Instances))
	for id := range h.Instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		it := h.Instances[id]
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
				h.Jobs.finishRestart(it.jobID, restartScript(now, "haas-t-"+it.HeadscaleID, []string{"headscale"},
					"headscale", now.UTC().Format(time.RFC3339)+" INF listening and serving HTTP on: 0.0.0.0:8080"), now)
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
			it.HeadscaleVersion, it.HeadscaleImage, it.LastError = HeadscaleVersion, HeadscaleImage, ""
			if it.ExpiresAt == nil {
				t := now.UTC().Add(TTL)
				it.ExpiresAt = &t
			}
		}
		h.Events[it.ID] = append(h.Events[it.ID], Event{ID: h.nextID("E"), InstanceID: it.ID, ActorRole: "system", Type: ev, Detail: detail, CreatedAt: now.UTC()})
		if next == "deleted" {
			t := now.UTC()
			it.DeletedAt = &t
		}
		it.advanceAt = now.Add(h.Advance)
		if next == "running" || next == "deleted" {
			it.advanceAt = time.Time{}
			h.dequeue()
		}
	}
}

// MarkRestarted は、at に再起動したことにする（撮影と試験で、間隔をあけずに再起動した画面を作る）。
func (h *HaaS) MarkRestarted(id string, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if it, ok := h.Instances[id]; ok {
		it.lastRestart = at
	}
}

// 見本の Headscale の版とイメージ。
const (
	HeadscaleVersion = "0.29.8"
	HeadscaleImage   = "ghcr.io/juanfont/headscale:0.29.8@sha256:3f1c0d5b9a7e2c4d6f8a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e"
)

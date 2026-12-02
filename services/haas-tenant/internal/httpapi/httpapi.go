// Package httpapi は haas-tenant サービスの HTTP API（net/http のパターンルーティング。haas-design.md 5.1）。
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/service"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/telemetry"
)

// perm は呼び出し元（トークン）に与える権限。design.md 5 章の「呼び出し元とトークン」に、haas-control を足したもの。
type perm uint8

const (
	permJobs    perm = 1 << iota // haas-provisioner：/v1/jobs/*
	permUser                     // haas-user-portal：利用者向けの経路
	permAdmin                    // admin-portal：jobs と control 以外のすべて
	permControl                  // haas-control：GET /v1/instances/{id}/control だけ
)

// Tokens は受け付けるトークン。空のものは使わない。同じ値が複数にあれば、そのトークンには両方の権限が付く。
type Tokens struct {
	Provisioner string
	UserPortal  string
	AdminPortal string
	Control     string
}

type API struct {
	svc    *service.Service
	tokens []tokenPerm
	log    *slog.Logger
}

type tokenPerm struct {
	want []byte
	perm perm
}

type ctxKey struct{}

func New(svc *service.Service, tokens Tokens, log *slog.Logger) http.Handler {
	a := &API{svc: svc, log: log}
	for _, t := range []struct {
		v string
		p perm
	}{{tokens.Provisioner, permJobs}, {tokens.UserPortal, permUser}, {tokens.AdminPortal, permAdmin}, {tokens.Control, permControl}} {
		if t.v != "" {
			a.tokens = append(a.tokens, tokenPerm{want: []byte("Bearer " + t.v), perm: t.p})
		}
	}
	const (
		jobs    = permJobs
		user    = permUser | permAdmin
		admin   = permAdmin
		control = permControl
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.HandleFunc("GET /readyz", a.readyz)

	mux.HandleFunc("GET /v1/headscale-ids/{headscale_id}/availability", a.auth(user, a.availability))
	mux.HandleFunc("POST /v1/instances", a.auth(user, a.createInstance))
	mux.HandleFunc("GET /v1/instances", a.auth(user, a.listInstances))
	mux.HandleFunc("GET /v1/instances/{id}", a.auth(user, a.getInstance))
	mux.HandleFunc("GET /v1/instances/{id}/events", a.auth(admin, a.listEvents))
	mux.HandleFunc("GET /v1/instances/{id}/jobs", a.auth(admin, a.listJobs))
	mux.HandleFunc("POST /v1/instances/{id}/approve", a.auth(admin, a.approve))
	mux.HandleFunc("POST /v1/instances/{id}/reject", a.auth(admin, a.reject))
	mux.HandleFunc("POST /v1/instances/{id}/retry", a.auth(admin, a.retry))
	mux.HandleFunc("GET /v1/instances/{id}/settings", a.auth(user, a.getSettings))
	mux.HandleFunc("PUT /v1/instances/{id}/settings", a.auth(user, a.setSettings))
	mux.HandleFunc("POST /v1/settings/import", a.auth(user, a.importSettings))
	mux.HandleFunc("GET /v1/instances/{id}/config", a.auth(user, a.exportConfig))
	mux.HandleFunc("POST /v1/instances/{id}/reconfigure", a.auth(user, a.repair))
	mux.HandleFunc("POST /v1/instances/{id}/restart", a.auth(user, a.restart))
	mux.HandleFunc("GET /v1/instances/{id}/control", a.auth(control, a.control))
	mux.HandleFunc("POST /v1/instances/{id}/extend", a.auth(user, a.extend))
	mux.HandleFunc("DELETE /v1/instances/{id}", a.auth(user, a.deleteInstance))
	mux.HandleFunc("GET /v1/stats", a.auth(admin, a.stats))
	mux.HandleFunc("POST /v1/jobs/claim", a.auth(jobs, a.claim))
	mux.HandleFunc("POST /v1/jobs/{id}/heartbeat", a.auth(jobs, a.heartbeat))
	mux.HandleFunc("POST /v1/jobs/{id}/complete", a.auth(jobs, a.complete))
	mux.HandleFunc("POST /v1/jobs/{id}/fail", a.auth(jobs, a.fail))
	mux.HandleFunc("POST /v1/jobs/{id}/release", a.auth(jobs, a.release))
	mux.HandleFunc("POST /v1/jobs/{id}/logs", a.auth(jobs, a.appendLogs))
	// ジョブのログを読むのは admin-portal だけ（/v1/jobs/* のうち、これだけは haas-provisioner に通さない）
	mux.HandleFunc("GET /v1/jobs/{id}/logs", a.auth(admin, a.jobLogs))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "パスが見つかりません", nil)
	})
	// span を作らない要求：ヘルスチェック、provisioner が数秒おきに呼ぶ claim、heartbeat、ログの送信、どの経路にも合わない要求
	return telemetry.HTTPHandler(mux, a.logRequests(mux), telemetry.SkipPatterns(
		"GET /healthz", "GET /readyz", "POST /v1/jobs/claim", "POST /v1/jobs/{id}/heartbeat", "POST /v1/jobs/{id}/logs", "/"))
}

// ---- 共通 ----

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// statusClientClosed は、呼び出し元が要求を取り消したときにアクセスログに残す状態コード（nginx の 499 にならう）。
const statusClientClosed = 499

func (a *API) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			return
		}
		status := rec.status
		if errors.Is(r.Context().Err(), context.Canceled) {
			status = statusClientClosed
		}
		// ジョブの claim は 3 秒おき、ログの送信は 2 秒おきに来るので、取れなかった claim と受け付けたログは debug にする
		level := slog.LevelInfo
		if status == http.StatusNoContent && (r.URL.Path == "/v1/jobs/claim" || isLogPost(r)) {
			level = slog.LevelDebug
		}
		a.log.Log(context.WithoutCancel(r.Context()), level, "request", "method", r.Method, "path", r.URL.Path, "status", status,
			"duration_ms", time.Since(start).Milliseconds())
	})
}

// callerPerm は Authorization ヘッダーに合うトークンの権限を合わせたもの（どれにも合わなければ 0）。
// どのトークンとも定数時間で比べる（途中で抜けない）。
func (a *API) callerPerm(r *http.Request) perm {
	got := []byte(r.Header.Get("Authorization"))
	var p perm
	for _, t := range a.tokens {
		if subtle.ConstantTimeCompare(got, t.want) == 1 {
			p |= t.perm
		}
	}
	return p
}

func (a *API) auth(allowed perm, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := a.callerPerm(r)
		if p == 0 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "認証が必要です", nil)
			return
		}
		if p&allowed == 0 {
			writeError(w, http.StatusForbidden, "forbidden", "このトークンではこの操作はできません", nil)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
	}
}

// isAdminCaller は admin-portal のトークン（の権限を含むもの）で呼ばれたかどうか。
func isAdminCaller(r *http.Request) bool {
	p, _ := r.Context().Value(ctxKey{}).(perm)
	return p&permAdmin != 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type errorBody struct {
	Error struct {
		Code    string            `json:"code"`
		Message string            `json:"message"`
		Fields  map[string]string `json:"fields,omitempty"`
		// RetryAfterSeconds は 429 のとき、次に受け付けるまでの秒数（Retry-After と同じ値）
		RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, msg string, fields map[string]string) {
	writeErrorBody(w, status, code, msg, fields, 0)
}

func writeErrorBody(w http.ResponseWriter, status int, code, msg string, fields map[string]string, retryAfter int) {
	var b errorBody
	b.Error.Code = code
	b.Error.Message = msg
	b.Error.Fields = fields
	b.Error.RetryAfterSeconds = retryAfter
	writeJSON(w, status, b)
}

// respondError は service のエラーをその状態コードで返し、それ以外は 500 にしてログに残す。
// 呼び出し元が取り消した要求には何も書かない（アクセスログには 499 で残る）。
func (a *API) respondError(w http.ResponseWriter, r *http.Request, err error) {
	var se *service.Error
	if errors.As(err, &se) {
		if se.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(se.RetryAfter))
		}
		writeErrorBody(w, se.Status, se.Code, se.Message, se.Fields, se.RetryAfter)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	a.log.ErrorContext(r.Context(), "内部エラー", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal_error", "内部エラーが発生しました", nil)
}

// decode は JSON の本文を読む。本文が空なら v はそのまま（DELETE で本文を付けない呼び出しのため）。
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeMax(w, r, v, 1<<20)
}

// decodeMax は decode と同じだが、本文の大きさの上限を limit バイトにする。
func decodeMax(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "本文が大きすぎます", nil)
		return false
	case err != nil:
		writeError(w, http.StatusBadRequest, "invalid_body", "本文を読めません", nil)
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return true
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "JSON を解釈できません: "+err.Error(), nil)
		return false
	}
	return true
}

// ---- ハンドラー ----

func (a *API) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.svc.Ping(ctx); err != nil {
		// エラー文（接続先など）は返さず、ログにだけ残す
		a.log.Warn("readyz: DB に接続できません", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) availability(w http.ResponseWriter, r *http.Request) {
	ok, reason, err := a.svc.Availability(r.Context(), r.PathValue("headscale_id"))
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	var rs *string
	if reason != "" {
		rs = &reason
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": ok, "reason": rs})
}

func (a *API) createInstance(w http.ResponseWriter, r *http.Request) {
	var in service.CreateInput
	if !decode(w, r, &in) {
		return
	}
	inst, err := a.svc.CreateInstance(r.Context(), in)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"instance": inst})
}

func intParam(r *http.Request, name string, def, min, max int, fields map[string]string) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		fields[name] = strconv.Itoa(min) + "〜" + strconv.Itoa(max) + " の整数にしてください"
		return def
	}
	return n
}

func (a *API) listInstances(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fields := map[string]string{}
	f := service.ListFilter{
		OwnerID: q.Get("owner_id"),
		Q:       q.Get("q"),
		Sort:    q.Get("sort"),
		Page:    intParam(r, "page", 1, 1, 1_000_000, fields),
		PerPage: intParam(r, "per_page", 50, 1, 200, fields),
	}
	// status はカンマ区切りで複数指定できる
	if sv := q.Get("status"); sv != "" {
		for _, p := range strings.Split(sv, ",") {
			st := state.Status(strings.TrimSpace(p))
			if !state.Valid(st) {
				fields["status"] = "不明な状態です: " + string(st)
				break
			}
			f.Statuses = append(f.Statuses, st)
		}
	}
	switch f.Sort {
	case "":
		f.Sort = service.SortCreatedDesc
	case service.SortCreatedDesc, service.SortCreatedAsc:
	default:
		fields["sort"] = service.SortCreatedDesc + " か " + service.SortCreatedAsc + " を指定してください"
	}
	// user-portal のトークンでは、利用者自身の一覧しか取らせない
	if !isAdminCaller(r) && strings.TrimSpace(f.OwnerID) == "" {
		fields["owner_id"] = "必須です"
	}
	if len(fields) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	items, total, err := a.svc.ListInstances(r.Context(), f)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": f.Page, "per_page": f.PerPage})
}

func (a *API) getInstance(w http.ResponseWriter, r *http.Request) {
	inst, err := a.svc.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instance": inst})
}

func (a *API) listEvents(w http.ResponseWriter, r *http.Request) {
	fields := map[string]string{}
	limit := intParam(r, "limit", service.DefaultEventsLimit, 1, service.MaxEventsLimit, fields)
	if len(fields) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	items, err := a.svc.ListEvents(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type actorBody struct {
	ActorID   string `json:"actor_id"`
	ActorRole string `json:"actor_role"`
	Reason    string `json:"reason"`
	// PUT settings の settings（省いた項目は既定値。oidc.client_secret は書き込み専用）
	Settings json.RawMessage `json:"settings"`
}

func (b actorBody) actor() service.Actor { return service.Actor{ID: b.ActorID, Role: b.ActorRole} }

func (a *API) instanceOp(op func(r *http.Request, id string, b actorBody) (*service.Instance, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var b actorBody
		if !decode(w, r, &b) {
			return
		}
		// DELETE は本文を付けない実装もあるので、クエリ文字列でも受け付ける
		if b.ActorID == "" {
			b.ActorID = r.URL.Query().Get("actor_id")
		}
		if b.ActorRole == "" {
			b.ActorRole = r.URL.Query().Get("actor_role")
		}
		// user-portal のトークンでは、利用者としてしか操作させない
		if !isAdminCaller(r) && b.ActorRole == service.RoleAdmin {
			writeError(w, http.StatusForbidden, "forbidden", "このトークンでは actor_role は user だけを受け付けます", nil)
			return
		}
		inst, err := op(r, r.PathValue("id"), b)
		if err != nil {
			a.respondError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"instance": inst})
	}
}

func (a *API) approve(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		return a.svc.Approve(r.Context(), id, b.actor())
	})(w, r)
}

func (a *API) reject(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		return a.svc.Reject(r.Context(), id, b.actor(), b.Reason)
	})(w, r)
}

func (a *API) retry(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		return a.svc.Retry(r.Context(), id, b.actor())
	})(w, r)
}

// queryActor はクエリ文字列の actor_id と actor_role（GET で使う）。
func queryActor(r *http.Request) service.Actor {
	q := r.URL.Query()
	return service.Actor{ID: q.Get("actor_id"), Role: q.Get("actor_role")}
}

// readerActor は読み出し（settings、config）の操作者。admin-portal 以外のトークンでは actor_id と actor_role=user を
// 必須にし（無ければ 422、admin を名乗れば 403）、所有者本人かは service が確かめる。DB を見る前に断れるものはここで断る。
func readerActor(w http.ResponseWriter, r *http.Request) (service.Actor, bool) {
	act := queryActor(r)
	if isAdminCaller(r) {
		return act, true
	}
	switch {
	case act.Role == service.RoleAdmin:
		writeError(w, http.StatusForbidden, "forbidden", "このトークンでは actor_role は user だけを受け付けます", nil)
		return act, false
	case strings.TrimSpace(act.ID) == "":
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", map[string]string{"actor_id": "必須です"})
		return act, false
	case act.Role != service.RoleUser:
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", map[string]string{"actor_role": "user を指定してください"})
		return act, false
	}
	return act, true
}

func (a *API) getSettings(w http.ResponseWriter, r *http.Request) {
	act, ok := readerActor(w, r)
	if !ok {
		return
	}
	st, err := a.svc.GetSettings(r.Context(), r.PathValue("id"), act, !isAdminCaller(r))
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": st})
}

// setSettings は PUT /v1/instances/{id}/settings。応答は {instance, settings}。
func (a *API) setSettings(w http.ResponseWriter, r *http.Request) {
	var b actorBody
	if !decode(w, r, &b) {
		return
	}
	if !isAdminCaller(r) && b.ActorRole == service.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "このトークンでは actor_role は user だけを受け付けます", nil)
		return
	}
	inst, err := a.svc.SetSettings(r.Context(), r.PathValue("id"), b.actor(), b.Settings)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instance": inst, "settings": inst.SettingsView()})
}

type importBody struct {
	ConfigYAML string `json:"config_yaml"`
	// HeadscaleID は省略可。あれば base_domain の既定値と、Headscale の URL との比較に使う
	HeadscaleID string `json:"headscale_id"`
}

// importSettings は POST /v1/settings/import。下書きの {settings, ignored} を返し、保存はしない。
func (a *API) importSettings(w http.ResponseWriter, r *http.Request) {
	var b importBody
	if !decode(w, r, &b) {
		return
	}
	res, err := a.svc.ImportSettings(r.Context(), b.ConfigYAML, b.HeadscaleID)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// exportConfig は GET /v1/instances/{id}/config。Headscale の config.yaml（text/yaml）を返す。
func (a *API) exportConfig(w http.ResponseWriter, r *http.Request) {
	act, ok := readerActor(w, r)
	if !ok {
		return
	}
	b, hsID, err := a.svc.ExportConfig(r.Context(), r.PathValue("id"), act, !isAdminCaller(r))
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+hsID+`-config.yaml"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// control は GET /v1/instances/{id}/control（haas-control だけ）。actor_id と actor_role はクエリ文字列で受ける。
// 応答に運営用の API キーが入るので、キャッシュさせない。
func (a *API) control(w http.ResponseWriter, r *http.Request) {
	info, err := a.svc.Control(r.Context(), r.PathValue("id"), queryActor(r))
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, info)
}

// repair は POST /v1/instances/{id}/reconfigure。settings を変えずに reconfigure を積む（運営用の API キーの修復など）。
func (a *API) repair(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		return a.svc.Repair(r.Context(), id, b.actor())
	})(w, r)
}

// restart は POST /v1/instances/{id}/restart。settings を変えずに restart のジョブを積む（running のときだけ）。
// actor_role は必須（reconfigure と同じ）。所有者でない利用者には、存在しない場合と同じ 404 を返す（service が確かめる）。
func (a *API) restart(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		return a.svc.Restart(r.Context(), id, b.actor())
	})(w, r)
}

// extend の役割：admin-portal のトークンでは省略時に admin、user-portal のトークンでは user だけ（instanceOp が admin を断る）。
func (a *API) extend(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		act := b.actor()
		if act.Role == "" {
			if isAdminCaller(r) {
				act.Role = service.RoleAdmin
			} else {
				return nil, &service.Error{Status: http.StatusForbidden, Code: "forbidden", Message: "このトークンでは actor_role に user を指定してください"}
			}
		}
		return a.svc.Extend(r.Context(), id, act)
	})(w, r)
}

func (a *API) deleteInstance(w http.ResponseWriter, r *http.Request) {
	a.instanceOp(func(r *http.Request, id string, b actorBody) (*service.Instance, error) {
		return a.svc.Delete(r.Context(), id, b.actor())
	})(w, r)
}

func (a *API) stats(w http.ResponseWriter, r *http.Request) {
	st, err := a.svc.Stats(r.Context())
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

type jobBody struct {
	WorkerID   string                 `json:"worker_id"`
	LeaseID    string                 `json:"lease_id"`
	Error      string                 `json:"error"`
	Retryable  bool                   `json:"retryable"`
	RolledBack bool                   `json:"rolled_back"`
	Result     service.CompleteResult `json:"result"`
}

func (b jobBody) report() service.JobReport {
	return service.JobReport{WorkerID: b.WorkerID, LeaseID: b.LeaseID}
}

func (a *API) claim(w http.ResponseWriter, r *http.Request) {
	var b jobBody
	if !decode(w, r, &b) {
		return
	}
	job, err := a.svc.ClaimJob(r.Context(), b.WorkerID)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	if job == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

// jobOp は claim 以外のジョブの報告。成功は 204。
func (a *API) jobOp(op func(r *http.Request, id string, b jobBody) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var b jobBody
		if !decode(w, r, &b) {
			return
		}
		if err := op(r, r.PathValue("id"), b); err != nil {
			a.respondError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *API) heartbeat(w http.ResponseWriter, r *http.Request) {
	a.jobOp(func(r *http.Request, id string, b jobBody) error {
		return a.svc.Heartbeat(r.Context(), id, b.report())
	})(w, r)
}

func (a *API) complete(w http.ResponseWriter, r *http.Request) {
	a.jobOp(func(r *http.Request, id string, b jobBody) error {
		return a.svc.CompleteJob(r.Context(), id, b.report(), b.Result)
	})(w, r)
}

func (a *API) fail(w http.ResponseWriter, r *http.Request) {
	a.jobOp(func(r *http.Request, id string, b jobBody) error {
		return a.svc.FailJob(r.Context(), id, b.report(), service.FailInput{Error: b.Error, Retryable: b.Retryable, RolledBack: b.RolledBack})
	})(w, r)
}

func (a *API) release(w http.ResponseWriter, r *http.Request) {
	a.jobOp(func(r *http.Request, id string, b jobBody) error {
		return a.svc.ReleaseJob(r.Context(), id, b.report())
	})(w, r)
}

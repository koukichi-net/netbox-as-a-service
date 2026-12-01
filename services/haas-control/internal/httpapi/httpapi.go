// Package httpapi は haas-control の HTTP API（net/http のパターンルーティング）。
// ポータルから来た操作を、haas-tenant で権限を確かめてから、テナントの Headscale の REST API に中継する（haas-design.md 5.2）。
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/ratelimit"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/tenant"
)

// 本文の大きさの上限。ポリシーは JSON の文字列に入れるとエスケープで膨らむので、本文は中身の上限より大きく取る
const (
	maxBody       = 64 << 10
	maxPolicyBody = 4 << 20
	// MaxPolicyBytes はポリシー（HuJSON）の大きさの上限（haas-design.md 5.2）
	MaxPolicyBytes = 512 << 10
)

// 操作者の役割
const (
	RoleUser  = "user"
	RoleAdmin = "admin"
)

// perm は呼び出し元（トークン）に与える権限。
type perm uint8

const (
	permUser  perm = 1 << iota // haas-user-portal：actor_role は user だけ
	permAdmin                  // admin-portal：actor_role は user と admin
)

// Tokens は受け付けるトークン。空のものは使わない。
// ポータルが haas-tenant に使うトークンとは別の値（ポータル → haas-control 専用）にする。
type Tokens struct {
	UserPortal  string
	AdminPortal string
}

// Authorizer は haas-tenant への権限の確認（*tenant.Client）。
type Authorizer interface {
	Control(ctx context.Context, instanceID string, a tenant.Actor) (*tenant.Control, error)
	Forget(instanceID string)
	Ping(ctx context.Context) error
}

type API struct {
	tokens    []tokenPerm
	authz     Authorizer
	hs        *headscale.Client
	limiter   *ratelimit.Limiter
	gate      *gate
	queueWait time.Duration
	log       *slog.Logger
	now       func() time.Time

	// rejected は、運営用のキーが断られたインスタンス（OperatorKeyRetryInterval のあいだ覚える）
	rmu      sync.Mutex
	rejected map[string]rejection
}

// Options は API の動きを変える値。ゼロ値なら既定値を使う。
type Options struct {
	// Limiter は操作者ごとの回数の上限（nil なら上限なし）
	Limiter *ratelimit.Limiter
	// MaxConcurrent と MaxConcurrentPerInstance は、Headscale を同時に呼ぶ数の上限（全体とインスタンスごと。既定 16 と 4）
	MaxConcurrent            int
	MaxConcurrentPerInstance int
	// QueueWait は、同時に呼ぶ数の枠が空くのを待つ時間（既定 15 秒）。超えたら 429 too_many_requests
	QueueWait time.Duration
	// Now は時計（nil なら time.Now）
	Now func() time.Time
}

type tokenPerm struct {
	want []byte
	perm perm
}

// New は API の http.Handler を作る。
func New(authz Authorizer, hs *headscale.Client, tokens Tokens, log *slog.Logger, opts Options) http.Handler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 16
	}
	if opts.MaxConcurrentPerInstance <= 0 {
		opts.MaxConcurrentPerInstance = 4
	}
	if opts.QueueWait <= 0 {
		opts.QueueWait = 15 * time.Second
	}
	a := &API{
		authz: authz, hs: hs, limiter: opts.Limiter, log: log, now: opts.Now,
		gate: newGate(opts.MaxConcurrent, opts.MaxConcurrentPerInstance), queueWait: opts.QueueWait,
		rejected: map[string]rejection{},
	}
	for _, t := range []struct {
		v string
		p perm
	}{{tokens.UserPortal, permUser}, {tokens.AdminPortal, permAdmin}} {
		if t.v != "" {
			a.tokens = append(a.tokens, tokenPerm{want: []byte("Bearer " + t.v), perm: t.p})
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.HandleFunc("GET /readyz", a.readyz)

	const p = "/v1/instances/{id}/hs"
	routes := []struct {
		pattern string
		limit   int64
		h       func(*call)
	}{
		{"GET " + p + "/users", maxBody, a.listUsers},
		{"POST " + p + "/users", maxBody, a.createUser},
		{"POST " + p + "/users/{uid}/rename", maxBody, a.renameUser},
		{"DELETE " + p + "/users/{uid}", maxBody, a.deleteUser},

		{"GET " + p + "/nodes", maxBody, a.listNodes},
		{"POST " + p + "/nodes/register", maxBody, a.registerNode},
		{"GET " + p + "/nodes/{nid}", maxBody, a.getNode},
		{"POST " + p + "/nodes/{nid}/rename", maxBody, a.renameNode},
		{"POST " + p + "/nodes/{nid}/tags", maxBody, a.setNodeTags},
		{"POST " + p + "/nodes/{nid}/routes", maxBody, a.setNodeRoutes},
		{"POST " + p + "/nodes/{nid}/expire", maxBody, a.expireNode},
		{"DELETE " + p + "/nodes/{nid}", maxBody, a.deleteNode},

		{"GET " + p + "/preauthkeys", maxBody, a.listPreAuthKeys},
		{"POST " + p + "/preauthkeys", maxBody, a.createPreAuthKey},
		{"POST " + p + "/preauthkeys/{kid}/expire", maxBody, a.expirePreAuthKey},
		{"DELETE " + p + "/preauthkeys/{kid}", maxBody, a.deletePreAuthKey},

		{"GET " + p + "/apikeys", maxBody, a.listAPIKeys},
		{"POST " + p + "/apikeys", maxBody, a.createAPIKey},
		{"POST " + p + "/apikeys/{prefix}/expire", maxBody, a.expireAPIKey},
		{"DELETE " + p + "/apikeys/{prefix}", maxBody, a.deleteAPIKey},

		{"GET " + p + "/policy", maxBody, a.getPolicy},
		{"PUT " + p + "/policy", maxPolicyBody, a.putPolicy},
		{"POST " + p + "/policy/check", maxPolicyBody, a.checkPolicy},
	}
	for _, rt := range routes {
		mux.HandleFunc(rt.pattern, a.op(rt.limit, rt.h))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "パスが見つかりません", nil)
	})
	// span を作らない要求：ヘルスチェック、どの経路にも合わない要求
	return telemetry.HTTPHandler(mux, a.logRequests(rejectUncleanPaths(mux)), telemetry.SkipPatterns("GET /healthz", "GET /readyz", "/"))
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

// logInfo はアクセスログに足す項目（ハンドラーが埋める）。
type logInfo struct {
	actorID, actorRole string
}

type logKey struct{}

// logRequests はアクセスログを残す。問い合わせ、本文、Authorization は残さない（キーの本体やポリシーを含みうるため）。
func (a *API) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		li := &logInfo{}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), logKey{}, li)))
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			return
		}
		status := rec.status
		if errors.Is(r.Context().Err(), context.Canceled) {
			status = statusClientClosed
		}
		attrs := []any{"method", r.Method, "path", r.URL.EscapedPath(), "status", status, "duration_ms", time.Since(start).Milliseconds()}
		if li.actorID != "" {
			attrs = append(attrs, "actor_id", li.actorID, "actor_role", li.actorRole)
		}
		a.log.Log(context.WithoutCancel(r.Context()), slog.LevelInfo, "request", attrs...)
	})
}

// rejectUncleanPaths は、. や .. の区切り、空の区切りを含むパスを 404 にする
// （ServeMux はこれらを整えた先へ 301 で案内するが、整えた先に通さない）。
func rejectUncleanPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, p := range []string{r.URL.Path, r.URL.EscapedPath()} {
			if strings.Contains(p, "//") || strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..") ||
				strings.Contains(p, "/./") || strings.Contains(p, "/../") {
				writeError(w, http.StatusNotFound, "not_found", "パスが見つかりません", nil)
				return
			}
		}
		next.ServeHTTP(w, r)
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type errorBody struct {
	Error struct {
		Code    string            `json:"code"`
		Message string            `json:"message"`
		Fields  map[string]string `json:"fields,omitempty"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, msg string, fields map[string]string) {
	var b errorBody
	b.Error.Code = code
	b.Error.Message = msg
	b.Error.Fields = fields
	writeJSON(w, status, b)
}

// call は 1 つの要求の処理に要るもの。
type call struct {
	a      *API
	w      http.ResponseWriter
	r      *http.Request
	body   []byte
	actor  tenant.Actor
	inst   string
	ctl    *tenant.Control
	target headscale.Target
}

// op は Headscale を操作する経路の共通の処理：トークン、インスタンスの ID、本文、操作者、回数の上限。
// 権限の確認（haas-tenant）は、ハンドラーが入力を確かめたあとに call.authorize で行う。
func (a *API) op(limit int64, h func(*call)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := a.callerPerm(r)
		if p == 0 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "認証が必要です", nil)
			return
		}
		inst := r.PathValue("id")
		if !validInstanceID(inst) {
			writeError(w, http.StatusNotFound, "not_found", "パスが見つかりません", nil)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "本文が大きすぎます", nil)
			return
		case err != nil:
			writeError(w, http.StatusBadRequest, "invalid_body", "本文を読めません", nil)
			return
		}
		c := &call{a: a, w: w, r: r, body: body, inst: inst}

		// 操作者は JSON の本文から読み、なければ問い合わせから読む（GET と DELETE は問い合わせ）
		var ab struct {
			ActorID   string `json:"actor_id"`
			ActorRole string `json:"actor_role"`
		}
		if !c.decode(&ab) {
			return
		}
		if ab.ActorID == "" {
			ab.ActorID = r.URL.Query().Get("actor_id")
		}
		if ab.ActorRole == "" {
			ab.ActorRole = r.URL.Query().Get("actor_role")
		}
		fields := map[string]string{}
		switch {
		case strings.TrimSpace(ab.ActorID) == "":
			fields["actor_id"] = "必須です"
		case utf8.RuneCountInString(ab.ActorID) > 64 || hasControl(ab.ActorID):
			fields["actor_id"] = "64 文字までで、制御文字を含めないでください"
		}
		if ab.ActorRole != RoleUser && ab.ActorRole != RoleAdmin {
			fields["actor_role"] = "user か admin を指定してください"
		}
		if len(fields) > 0 {
			c.invalid(fields)
			return
		}
		// haas-user-portal のトークンでは、利用者としてしか操作させない
		if p&permAdmin == 0 && ab.ActorRole == RoleAdmin {
			writeError(w, http.StatusForbidden, "forbidden", "このトークンでは actor_role は user だけを受け付けます", nil)
			return
		}
		c.actor = tenant.Actor{ID: ab.ActorID, Role: ab.ActorRole}
		if li, ok := r.Context().Value(logKey{}).(*logInfo); ok {
			li.actorID, li.actorRole = c.actor.ID, c.actor.Role
		}
		if ok, wait := a.limiter.Allow(c.actor.Role + ":" + c.actor.ID); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
			writeError(w, http.StatusTooManyRequests, "too_many_requests", "要求が多すぎます。しばらく待ってからやり直してください", nil)
			return
		}
		h(c)
	}
}

func (c *call) ctx() context.Context { return c.r.Context() }

// decode は JSON の本文を v に読む。本文が空なら v はそのまま。
func (c *call) decode(v any) bool {
	if len(strings.TrimSpace(string(c.body))) == 0 {
		return true
	}
	if err := json.Unmarshal(c.body, v); err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid_json", "JSON を解釈できません: "+jsonErrorText(err), nil)
		return false
	}
	return true
}

// jsonErrorText は JSON のエラーを、入力の値を含めない短い文にする。
func jsonErrorText(err error) string {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return te.Field + " の型が違います"
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return "構文の誤り（" + strconv.FormatInt(se.Offset, 10) + " バイト目）"
	}
	return "形が違います"
}

func (c *call) json(status int, v any) { writeJSON(c.w, status, v) }

func (c *call) noContent() { c.w.WriteHeader(http.StatusNoContent) }

func (c *call) invalid(fields map[string]string) {
	writeError(c.w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
}

func (c *call) notFound(msg string) {
	writeError(c.w, http.StatusNotFound, "not_found", msg, nil)
}

func (c *call) internal(msg string, args ...any) {
	c.a.log.ErrorContext(c.r.Context(), msg, append([]any{"method", c.r.Method, "path", c.r.URL.EscapedPath(), "instance", c.inst}, args...)...)
	writeError(c.w, http.StatusInternalServerError, "internal_error", "内部エラーが発生しました", nil)
}

// pathID はパスの数値の ID（Headscale の uint64）を読む。形が違えば 404 を返して false。
func (c *call) pathID(name string) (uint64, bool) {
	n, ok := parseID(c.r.PathValue(name))
	if !ok {
		c.notFound("パスが見つかりません")
	}
	return n, ok
}

// authorize は haas-tenant で操作者の権限とインスタンスの状態を確かめ、Headscale の呼び先を得る。
// 失敗したら応答を書いて false を返す。
func (c *call) authorize() bool {
	ctl, err := c.a.authz.Control(c.ctx(), c.inst, c.actor)
	if err != nil {
		c.tenantError(err)
		return false
	}
	if ctl.Status != tenant.StatusRunning {
		writeError(c.w, http.StatusConflict, "not_running", "インスタンスが稼働中ではありません（状態: "+ctl.Status+"）", nil)
		return false
	}
	// 運営用のキーが断られたばかりなら、同じキーで Headscale を呼び直さない
	if c.a.operatorKeyRejected(c.inst, ctl.APIKey) {
		c.a.authz.Forget(c.inst)
		writeOperatorKeyRejected(c.w)
		return false
	}
	c.setControl(ctl)
	return true
}

func (c *call) setControl(ctl *tenant.Control) {
	c.ctl = ctl
	c.target = headscale.Target{BaseURL: ctl.BaseURL, APIKey: ctl.APIKey}
}

// tenantError は haas-tenant の /control のエラーを応答にする。
func (c *call) tenantError(err error) {
	var te *tenant.Error
	switch {
	case errors.Is(err, context.Canceled):
	case errors.As(err, &te):
		switch te.Status {
		case http.StatusForbidden:
			writeError(c.w, http.StatusForbidden, "forbidden", "このインスタンスを操作する権限がありません", nil)
		case http.StatusNotFound:
			c.notFound("インスタンスが見つかりません")
		case http.StatusConflict:
			// haas-tenant の 409 は not_running（running と updating 以外）か api_key_unavailable（運営用のキーがまだ無い）。
			// どちらも「今は Headscale を操作できない」なので not_running にそろえ、文は haas-tenant のものを使う
			msg := "インスタンスが稼働中ではありません"
			if te.Message != "" {
				msg = te.Message
			}
			writeError(c.w, http.StatusConflict, "not_running", msg, nil)
		case http.StatusUnprocessableEntity:
			fields := te.Fields
			if len(fields) == 0 {
				fields = nil
			}
			writeError(c.w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		default:
			// 401 など。haas-control の設定（CONTROL_API_TOKEN）の誤り
			c.internal("haas-tenant が権限の確認を断りました", "status", te.Status, "code", te.Code)
		}
	default:
		c.a.log.WarnContext(c.r.Context(), "haas-tenant に届きません", "instance", c.inst, "err", err)
		writeError(c.w, http.StatusBadGateway, "tenant_unavailable", "権限を確かめられません。しばらく待ってからやり直してください", nil)
	}
}

func writeOperatorKeyRejected(w http.ResponseWriter) {
	writeError(w, http.StatusBadGateway, "operator_key_rejected",
		"運営用のキーが無効になっています。「接続を直す」で作り直してください", nil)
}

// maxUpstreamMessage は Headscale のエラー文を添えるときの長さの上限。
const maxUpstreamMessage = 500

// upstreamError は Headscale を呼んだときのエラーを応答にする。
func (c *call) upstreamError(err error) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, errResponded):
		return
	case errors.Is(err, errOperatorKeyRejected):
		writeOperatorKeyRejected(c.w)
		return
	case errors.Is(err, errBusy):
		c.a.log.WarnContext(c.r.Context(), "Headscale を同時に呼ぶ数の枠が空きません", "instance", c.inst)
		c.w.Header().Set("Retry-After", "1")
		writeError(c.w, http.StatusTooManyRequests, "too_many_requests", "Headscale への要求が混み合っています。しばらく待ってからやり直してください", nil)
		return
	case errors.Is(err, headscale.ErrTooLarge):
		c.a.log.WarnContext(c.r.Context(), "Headscale の応答が大きすぎます", "instance", c.inst, "max_bytes", headscale.MaxResponse)
		writeError(c.w, http.StatusBadGateway, "upstream_unavailable", "Headscale の応答が大きすぎるため表示できません", nil)
		return
	}
	var he *headscale.Error
	if errors.As(err, &he) {
		switch {
		case isUnauthorized(err):
			// ふつうは upstream が受け取り直してから errOperatorKeyRejected にする。ここに来るのは念のため
			c.a.markOperatorKeyRejected(c.inst, c.target.APIKey)
			writeOperatorKeyRejected(c.w)
		case !he.RPC || he.Code == 4 || he.Code == 14:
			// gRPC の状態でない応答（途中の中継の 502 など）、DeadlineExceeded、Unavailable
			c.a.log.WarnContext(c.r.Context(), "Headscale が応答できません", "instance", c.inst, "status", he.HTTPStatus, "code", he.Code)
			writeError(c.w, http.StatusBadGateway, "upstream_unavailable", "Headscale に届きません。しばらく待ってからやり直してください", nil)
		case he.Code == headscale.CodeNotFound || he.HTTPStatus == http.StatusNotFound || isNotFoundMessage(he.Message):
			c.notFound("Headscale に見つかりません: " + truncate(he.Message, maxUpstreamMessage))
		default:
			// Headscale は利用者の誤りでも 500（code 2）を返すので、gRPC の状態として返ったものは断られたものとして扱う
			c.a.log.Info("Headscale が要求を断りました", "instance", c.inst, "status", he.HTTPStatus, "code", he.Code)
			writeError(c.w, http.StatusUnprocessableEntity, "upstream_rejected", "Headscale が要求を断りました: "+truncate(he.Message, maxUpstreamMessage), nil)
		}
		return
	}
	if errors.Is(err, headscale.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		c.a.log.WarnContext(c.r.Context(), "Headscale に届きません", "instance", c.inst, "err", err)
		writeError(c.w, http.StatusBadGateway, "upstream_unavailable", "Headscale に届きません。しばらく待ってからやり直してください", nil)
		return
	}
	c.internal("Headscale の呼び出しに失敗しました", "err", err)
}

// isNotFoundMessage は、Headscale が code 2 で返す「見つからない」の文か。
func isNotFoundMessage(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "not found") || strings.Contains(m, "no longer exists")
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// ---- 稼働の確認 ----

func (a *API) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.authz.Ping(ctx); err != nil {
		// エラー文（接続先など）は返さず、ログにだけ残す
		a.log.Warn("readyz: haas-tenant に届きません", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

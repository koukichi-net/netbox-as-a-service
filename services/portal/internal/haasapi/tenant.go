// Package haasapi は HaaS の内部 API（haas-tenant と haas-control）を呼ぶクライアント。
// 契約は docs/haas-design.md の 5 章に従う。設計書に書いていない細部（応答の包み方や項目名）は、このパッケージの中だけで
// 決めている（裏側の実装と食い違ったら、ここを直せば画面は変えずに済む）。決めたことは各関数の説明に書いた。
//
// 認証、エラーの形、一覧の形、ID、操作者（actor_id と actor_role）の渡し方は NaaS の tenant と同じ。
package haasapi

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// Instance は haas-tenant の instance（haas-design.md 5.1 の項目）。
// 状態、有効期限、順番待ちなど NaaS と同じ項目は api.Instance で受け、画面の共有の部品（状態の表示、有効期限、段階）に
// そのまま渡せるようにする。NetBox だけの項目（netbox_id、plugins、mcp_enabled など）は空のまま。
type Instance struct {
	api.Instance
	HeadscaleID      string `json:"headscale_id"`
	HeadscaleVersion string `json:"headscale_version"`
	HeadscaleImage   string `json:"headscale_image"`
}

// Commons は、共有の部品（状態、有効期限、段階、状態の取り直し）に渡す NaaS と同じ形の値を返す。
func Commons(items []Instance) []api.Instance {
	out := make([]api.Instance, 0, len(items))
	for _, it := range items {
		out = append(out, it.Instance)
	}
	return out
}

// Tenant は haas-tenant のクライアント。user-portal は haas_user_portal_api_token、admin-portal は haas_admin_portal_api_token を使う
// （haas-control には、これとは別のトークンを使う）。
type Tenant struct{ c *api.Client }

func NewTenant(base, token string, hc *http.Client) *Tenant {
	return &Tenant{api.NewClient(base, token, hc)}
}

// Ping は /healthz を確かめる（/readyz 用）。
func (t *Tenant) Ping(ctx context.Context) error { return t.c.Ping(ctx) }

func instPath(id string) string { return "/v1/instances/" + url.PathEscape(id) }

type instanceEnvelope struct {
	Instance Instance `json:"instance"`
}

// Availability は headscale_id の空き（GET /v1/headscale-ids/{id}/availability。応答の形は NaaS と同じ）。
func (t *Tenant) Availability(ctx context.Context, headscaleID string) (*api.Availability, error) {
	var out api.Availability
	if err := t.c.Do(ctx, http.MethodGet, "/v1/headscale-ids/"+url.PathEscape(headscaleID)+"/availability", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateInput は POST /v1/instances の本文。Settings は設定ファイルを取り込んだときだけ送る（省くと既定値）。
type CreateInput struct {
	HeadscaleID string `json:"headscale_id"`
	OwnerID     string `json:"owner_id"`
	OwnerEmail  string `json:"owner_email"`
	OwnerName   string `json:"owner_name"`
	Note        string `json:"note"`
	Settings    Doc    `json:"settings,omitempty"`
}

func (t *Tenant) CreateInstance(ctx context.Context, in CreateInput) (*Instance, error) {
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodPost, "/v1/instances", in, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// ListInstances は一覧（絞り込みとページ送りは NaaS と同じ。user-portal のトークンでは owner_id が必須）。
func (t *Tenant) ListInstances(ctx context.Context, q api.InstanceQuery) (*api.List[Instance], error) {
	var out api.List[Instance]
	path := "/v1/instances" + api.Query("owner_id", q.OwnerID, "status", q.Status, "q", q.Q, "sort", q.Sort,
		"page", itoa(q.Page), "per_page", itoa(q.PerPage))
	if err := t.c.Do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (t *Tenant) GetInstance(ctx context.Context, id string) (*Instance, error) {
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodGet, instPath(id), nil, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

func (t *Tenant) Events(ctx context.Context, id string) ([]api.Event, error) {
	var out struct {
		Items []api.Event `json:"items"`
	}
	if err := t.c.Do(ctx, http.MethodGet, instPath(id)+"/events", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// Approve・Reject・Retry は管理者の操作なので、actor_role は必ず admin にする。

func (t *Tenant) Approve(ctx context.Context, id, actorID string) error {
	return t.c.Do(ctx, http.MethodPost, instPath(id)+"/approve", map[string]string{"actor_id": actorID, "actor_role": api.RoleAdmin}, nil)
}

func (t *Tenant) Reject(ctx context.Context, id, actorID, reason string) error {
	return t.c.Do(ctx, http.MethodPost, instPath(id)+"/reject",
		map[string]string{"actor_id": actorID, "actor_role": api.RoleAdmin, "reason": reason}, nil)
}

func (t *Tenant) Retry(ctx context.Context, id, actorID string) error {
	return t.c.Do(ctx, http.MethodPost, instPath(id)+"/retry", map[string]string{"actor_id": actorID, "actor_role": api.RoleAdmin}, nil)
}

func (t *Tenant) DeleteInstance(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodDelete, instPath(id), map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// Extend は有効期限を延ばす（利用者は期限の近いときだけ。それ以外は 409 extend_not_available）。
func (t *Tenant) Extend(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodPost, instPath(id)+"/extend", map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

func (t *Tenant) Stats(ctx context.Context) (*api.Stats, error) {
	var out api.Stats
	if err := t.c.Do(ctx, http.MethodGet, "/v1/stats", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Settings は GET /v1/instances/{id}/settings（応答は {settings}。クライアントシークレットは client_secret_set だけ）。
// actorID と actorRole を付けると、haas-tenant が持ち主かどうかも確かめる（user-portal は必ず付ける）。
func (t *Tenant) Settings(ctx context.Context, id, actorID, actorRole string) (Doc, error) {
	var out struct {
		Settings Doc `json:"settings"`
	}
	if err := t.c.Do(ctx, http.MethodGet, instPath(id)+"/settings"+api.Query("actor_id", actorID, "actor_role", actorRole), nil, &out); err != nil {
		return nil, err
	}
	if out.Settings == nil {
		out.Settings = Doc{}
	}
	return out.Settings, nil
}

// PutSettings は PUT /v1/instances/{id}/settings（{actor_id, actor_role, settings}）。検査して保存し、reconfigure を積む。
// settings は全体の置き換え（省いた項目は既定値に戻る）なので、読んだ settings に変えた節を重ねて全体を送る（Doc.With）。
// oidc.client_secret は省くと今の値が残る。読み出し専用の client_secret_set は送らない。
// 応答は {instance, settings}。中身が今と同じなら haas-tenant はジョブを積まず、instance は running のまま返る（Changed で見分ける）。
// 検査の誤りは 422 validation_failed で、fields のキーは settings.<パス>（例 settings.dns.extra_records[3].value）。
// 前の設定の変更・作り直しの受け付けから 30 秒のあいだは 429 too_many_requests。
func (t *Tenant) PutSettings(ctx context.Context, id, actorID, actorRole string, settings Doc) (*Instance, error) {
	body := map[string]any{"actor_id": actorID, "actor_role": actorRole, "settings": settings.forPut()}
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodPut, instPath(id)+"/settings", body, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// Changed は、PutSettings で変更を受け付けたか（ジョブが積まれて running でなくなったか）。
func Changed(after *Instance) bool { return after == nil || after.Status != api.StatusRunning }

// Reconfigure は settings を変えずに Headscale を作り直す（POST /v1/instances/{id}/reconfigure {actor_id, actor_role}）。
// 運営用の API キーが無効になったとき（haas-control の operator_key_rejected）に、接続を直すのに使う。
// running のときだけ（それ以外は 409 invalid_state）。状態は updating になり、履歴の種類は repair_requested。
// 前の設定の変更・作り直しの受け付けから 30 秒のあいだは 429 too_many_requests。
func (t *Tenant) Reconfigure(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodPost, instPath(id)+"/reconfigure", map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// Restart は Headscale を再起動する（POST /v1/instances/{id}/restart {actor_id, actor_role}。NaaS の tenant と同じ契約）。
// running のときだけ（それ以外は 409 invalid_state）。updating にして restart のジョブを積む。無いか、利用者が持ち主でなければ 404。
// 利用者は前の再起動から haas-tenant の RESTART_COOLDOWN_SECONDS（既定 300 秒）のあいだ 429 restart_cooldown
// （待つ秒数は本文の retry_after_seconds と Retry-After。api.RetryAfterOf で読む）。
func (t *Tenant) Restart(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	if err := t.c.Do(ctx, http.MethodPost, instPath(id)+"/restart", map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// Ignored は取り込まなかったキーと理由（reason は ReasonFixed などのコード、message は haas-tenant の説明）。
type Ignored struct {
	Key     string `json:"key"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// 取り込まなかった理由（haas-design.md 4.2 の「固定している」「使えない」「知らないキー」と、シークレット）。
const (
	ReasonFixed       = "fixed"
	ReasonUnsupported = "unsupported"
	ReasonUnknown     = "unknown"
	// ReasonSecret はシークレット（oidc.client_secret）。取り込まず、OIDC は無効の状態で返る（key は oidc の案内も入る）。
	// 保存したあと、OIDC のタブでシークレットを入力して有効にしてもらう。
	ReasonSecret = "secret"
)

// ImportResult は POST /v1/settings/import の応答（{settings, ignored}）。保存はしていない下書き。
type ImportResult struct {
	Settings Doc       `json:"settings"`
	Ignored  []Ignored `json:"ignored"`
}

// ImportConfig は貼り付けた config.yaml を settings の下書きにする（POST /v1/settings/import {config_yaml, headscale_id?}）。
// headscale_id を渡すと、ベースドメインなどの既定値がその ID で決まる。oidc.enabled は常に false で返る（シークレットを取り込まないため）。
// 誤りは 422 で、fields のキーは config_yaml、config_yaml.<キー>、settings.<項目>。
// アンカー、エイリアス、マージキー、重複したキーを含む設定ファイルも 422（fields は config_yaml）。
func (t *Tenant) ImportConfig(ctx context.Context, configYAML, headscaleID string) (*ImportResult, error) {
	var out ImportResult
	body := map[string]string{"config_yaml": configYAML}
	if headscaleID != "" {
		body["headscale_id"] = headscaleID
	}
	if err := t.c.Do(ctx, http.MethodPost, "/v1/settings/import", body, &out); err != nil {
		return nil, err
	}
	if out.Settings == nil {
		out.Settings = Doc{}
	}
	return &out, nil
}

// MaxConfigBytes は書き出した config.yaml として受け取る大きさの上限。
const MaxConfigBytes = 1 << 20

// ExportConfig は書き出した config.yaml（GET /v1/instances/{id}/config。text/yaml。シークレットは '********'）。
func (t *Tenant) ExportConfig(ctx context.Context, id, actorID, actorRole string) ([]byte, error) {
	return t.c.Text(ctx, instPath(id)+"/config"+api.Query("actor_id", actorID, "actor_role", actorRole), MaxConfigBytes)
}

func itoa(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// JobLogs はジョブとログの行を読む（GET /v1/jobs/{id}/logs。形は NaaS の tenant と同じ。admin-portal のトークンだけ）。
func (t *Tenant) JobLogs(ctx context.Context, id string, after int64, limit int) (*api.JobLogs, error) {
	var out api.JobLogs
	if err := t.c.Do(ctx, http.MethodGet, api.JobLogPath(id, after, limit), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// InstanceJobs はインスタンスのジョブの一覧（GET /v1/instances/{id}/jobs。新しい順。admin-portal のトークンだけ）。
func (t *Tenant) InstanceJobs(ctx context.Context, id string, limit int) ([]api.Job, error) {
	var out struct {
		Items []api.Job `json:"items"`
	}
	if err := t.c.Do(ctx, http.MethodGet, api.InstanceJobsPath(id, limit), nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

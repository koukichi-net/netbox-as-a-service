package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// インスタンスの状態（design.md 5 章）。
const (
	StatusPending      = "pending"
	StatusApproved     = "approved"
	StatusProvisioning = "provisioning"
	StatusRunning      = "running"
	StatusUpdating     = "updating"
	StatusFailed       = "failed"
	StatusRejected     = "rejected"
	StatusDeleting     = "deleting"
	StatusDeleted      = "deleted"
)

type Instance struct {
	ID            string   `json:"id"`
	NetboxID      string   `json:"netbox_id"`
	FQDN          string   `json:"fqdn"`
	URL           string   `json:"url"`
	OwnerID       string   `json:"owner_id"`
	OwnerEmail    string   `json:"owner_email"`
	OwnerName     string   `json:"owner_name"`
	Status        string   `json:"status"`
	Plugins       []string `json:"plugins"`
	Note          string   `json:"note"`
	RejectReason  string   `json:"reject_reason"`
	NetboxVersion string   `json:"netbox_version"`
	NetboxImage   string   `json:"netbox_image"`
	LastError     string   `json:"last_error"`
	// QueuePosition は順番待ちのときの位置（1 始まり。処理中や順番待ちでないときは nil）。
	QueuePosition *int `json:"queue_position"`
	// ExpiresAt は自動で削除される時刻（まだ稼働していなければ nil）。
	ExpiresAt *time.Time `json:"expires_at"`
	// Extendable はいま利用者が延長できるか。ExtendableFrom は延長できるようになる時刻（tenant が時刻で判定する）。
	Extendable     bool       `json:"extendable"`
	ExtendableFrom *time.Time `json:"extendable_from"`
	// ExtendDays は 1 回の延長で延びる日数、ExtendWindowDays は期限の何日前から延長できるか（tenant の設定値）。
	ExtendDays       int `json:"extend_days"`
	ExtendWindowDays int `json:"extend_window_days"`
	// DeleteReason は削除の理由（user / admin / expired / withdrawn）。削除していなければ空。
	DeleteReason string `json:"delete_reason"`
	// LastRollbackAt はプラグインの変更を巻き戻した時刻（次の変更が成功したら nil）。
	LastRollbackAt *time.Time `json:"last_rollback_at"`
	// FailedJobType は failed のとき、失敗したジョブの種類（provision / reconfigure / destroy / restart）。それ以外は空。
	FailedJobType string `json:"failed_job_type"`
	// ActiveJobType は終わっていないジョブ（順番待ちか実行中）の種類（provision / reconfigure / restart / destroy）。
	// 無ければ tenant は項目を省く（古い tenant も返さない）。updating のときに、変更か再起動かを出し分けるのに使う。
	ActiveJobType string `json:"active_job_type,omitempty"`
	// MCPEnabled は NetBox MCP サーバーを動かすか。MCPURL はその公開 URL（無効なら空）。
	MCPEnabled bool      `json:"mcp_enabled"`
	MCPURL     string    `json:"mcp_url"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// 削除の理由（Instance.DeleteReason）。
const DeleteReasonExpired = "expired"

// ジョブの種類（Instance.FailedJobType）。
const (
	JobProvision   = "provision"
	JobReconfigure = "reconfigure"
	JobDestroy     = "destroy"
	// JobRestart は再起動（POST /v1/instances/{id}/restart で積まれる）。
	JobRestart = "restart"
)

// CodeRestartCooldown は、同じインスタンスを前の再起動から間もなく再起動しようとしたときの 429 のコード
// （待つ秒数は RetryAfterOf で読む。管理者には掛からない）。
const CodeRestartCooldown = "restart_cooldown"

type Plugin struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Summary  string `json:"summary"`
	Homepage string `json:"homepage"`
	Version  string `json:"version"`
}

type Event struct {
	ID         string          `json:"id"`
	InstanceID string          `json:"instance_id"`
	ActorID    string          `json:"actor_id"`
	ActorRole  string          `json:"actor_role"`
	Type       string          `json:"type"`
	Detail     json.RawMessage `json:"detail"`
	CreatedAt  time.Time       `json:"created_at"`
}

// Availability は netbox_id の空き。Reason は invalid_format / reserved / taken。
type Availability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

// Stats は GET /v1/stats の応答。
type Stats struct {
	ByStatus map[string]int `json:"by_status"`
	// Capacity は全体の上限（Max が 0 なら無制限）と、上限に数える稼働数。
	Capacity struct {
		Max  int `json:"max"`
		Used int `json:"used"`
	} `json:"capacity"`
	// Queue は構築・変更・削除の処理中と順番待ちの件数。
	Queue struct {
		Waiting int `json:"waiting"`
		Running int `json:"running"`
	} `json:"queue"`
}

// 操作者の役割（tenant の actor_role）。
const (
	RoleUser  = "user"
	RoleAdmin = "admin"
)

type Tenant struct{ *client }

func NewTenant(base, token string, hc *http.Client) *Tenant {
	return &Tenant{newClient(base, token, hc)}
}

type instanceEnvelope struct {
	Instance Instance `json:"instance"`
}

func (t *Tenant) Plugins(ctx context.Context) ([]Plugin, error) {
	var out struct {
		Items []Plugin `json:"items"`
	}
	if err := t.do(ctx, http.MethodGet, "/v1/plugins", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

func (t *Tenant) Availability(ctx context.Context, netboxID string) (*Availability, error) {
	var out Availability
	if err := t.do(ctx, http.MethodGet, "/v1/netbox-ids/"+url.PathEscape(netboxID)+"/availability", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type CreateInstanceInput struct {
	OwnerID    string   `json:"owner_id"`
	OwnerEmail string   `json:"owner_email"`
	OwnerName  string   `json:"owner_name"`
	NetboxID   string   `json:"netbox_id"`
	Plugins    []string `json:"plugins"`
	// MCPEnabled は NetBox MCP サーバーを動かすか（tenant は省くと有効にするが、portal は必ず送る）
	MCPEnabled bool   `json:"mcp_enabled"`
	Note       string `json:"note"`
}

func (t *Tenant) CreateInstance(ctx context.Context, in CreateInstanceInput) (*Instance, error) {
	if in.Plugins == nil {
		in.Plugins = []string{}
	}
	var out instanceEnvelope
	if err := t.do(ctx, http.MethodPost, "/v1/instances", in, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

type InstanceQuery struct {
	OwnerID string
	Status  string
	Q       string
	// Sort は並び順（SortCreatedAsc か SortCreatedDesc。空なら tenant の既定の新しい順）。
	Sort    string
	Page    int
	PerPage int
}

// 一覧の並び順（tenant の sort）。
const (
	SortCreatedAsc  = "created_at_asc"
	SortCreatedDesc = "created_at_desc"
)

func (t *Tenant) ListInstances(ctx context.Context, q InstanceQuery) (*List[Instance], error) {
	var out List[Instance]
	path := "/v1/instances" + query("owner_id", q.OwnerID, "status", q.Status, "q", q.Q, "sort", q.Sort,
		"page", itoa(q.Page), "per_page", itoa(q.PerPage))
	if err := t.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (t *Tenant) GetInstance(ctx context.Context, id string) (*Instance, error) {
	var out instanceEnvelope
	if err := t.do(ctx, http.MethodGet, "/v1/instances/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

func (t *Tenant) Events(ctx context.Context, id string) ([]Event, error) {
	var out struct {
		Items []Event `json:"items"`
	}
	if err := t.do(ctx, http.MethodGet, "/v1/instances/"+url.PathEscape(id)+"/events", nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// Approve・Reject・Retry は管理者の操作なので、actor_role は必ず admin にする。

func (t *Tenant) Approve(ctx context.Context, id, actorID string) error {
	return t.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(id)+"/approve",
		map[string]string{"actor_id": actorID, "actor_role": RoleAdmin}, nil)
}

func (t *Tenant) Reject(ctx context.Context, id, actorID, reason string) error {
	return t.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(id)+"/reject",
		map[string]string{"actor_id": actorID, "actor_role": RoleAdmin, "reason": reason}, nil)
}

func (t *Tenant) Retry(ctx context.Context, id, actorID string) error {
	return t.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(id)+"/retry",
		map[string]string{"actor_id": actorID, "actor_role": RoleAdmin}, nil)
}

// SetPluginsAndMCP はプラグインの組み合わせと NetBox MCP サーバーの有無を変える（PUT /v1/instances/{id}/plugins。
// 同じ reconfigure のジョブで反映される）。plugins が nil なら plugins を送らず、プラグインは今のまま（MCP サーバーだけを変える）。
func (t *Tenant) SetPluginsAndMCP(ctx context.Context, id, actorID, actorRole string, plugins []string, mcpEnabled bool) error {
	body := map[string]any{"actor_id": actorID, "actor_role": actorRole, "mcp_enabled": mcpEnabled}
	if plugins != nil {
		body["plugins"] = plugins
	}
	return t.do(ctx, http.MethodPut, "/v1/instances/"+url.PathEscape(id)+"/plugins", body, nil)
}

func (t *Tenant) DeleteInstance(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	err := t.do(ctx, http.MethodDelete, "/v1/instances/"+url.PathEscape(id), map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out)
	if err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// Extend は有効期限を延ばす。利用者は期限の近いときだけ通る（それ以外は 409 extend_not_available）。
func (t *Tenant) Extend(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	err := t.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(id)+"/extend",
		map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out)
	if err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

// Restart はインスタンスを再起動する（POST /v1/instances/{id}/restart {actor_id, actor_role}）。
// running のときだけ受け付け、updating にして restart のジョブを積む（それ以外は 409 invalid_state）。
// 無いか、利用者が持ち主でなければ 404。利用者は前の再起動から tenant の RESTART_COOLDOWN_SECONDS（既定 300 秒）の
// あいだ 429 restart_cooldown（待つ秒数は本文の retry_after_seconds と Retry-After。RetryAfterOf で読む）。
func (t *Tenant) Restart(ctx context.Context, id, actorID, actorRole string) (*Instance, error) {
	var out instanceEnvelope
	err := t.do(ctx, http.MethodPost, "/v1/instances/"+url.PathEscape(id)+"/restart",
		map[string]string{"actor_id": actorID, "actor_role": actorRole}, &out)
	if err != nil {
		return nil, err
	}
	return &out.Instance, nil
}

func (t *Tenant) Stats(ctx context.Context) (*Stats, error) {
	var out Stats
	if err := t.do(ctx, http.MethodGet, "/v1/stats", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

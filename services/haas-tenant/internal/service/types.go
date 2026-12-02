package service

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/settings"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
)

// Timestamp は RFC 3339（UTC、秒まで）で JSON にする時刻。
type Timestamp struct{ time.Time }

func (t Timestamp) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.UTC().Format(time.RFC3339))
}

func ts(t time.Time) Timestamp { return Timestamp{t} }

func tsPtr(t *time.Time) *Timestamp {
	if t == nil {
		return nil
	}
	return &Timestamp{*t}
}

type Instance struct {
	ID               string       `json:"id"`
	HeadscaleID      string       `json:"headscale_id"`
	FQDN             string       `json:"fqdn"`
	URL              string       `json:"url"`
	OwnerID          string       `json:"owner_id"`
	OwnerEmail       string       `json:"owner_email"`
	OwnerName        string       `json:"owner_name"`
	Status           state.Status `json:"status"`
	Note             string       `json:"note"`
	RejectReason     *string      `json:"reject_reason"`
	HeadscaleVersion *string      `json:"headscale_version"`
	HeadscaleImage   *string      `json:"headscale_image"`
	LastError        *string      `json:"last_error"`
	ApprovedBy       *string      `json:"approved_by"`
	CreatedAt        Timestamp    `json:"created_at"`
	UpdatedAt        Timestamp    `json:"updated_at"`
	DeletedAt        *Timestamp   `json:"deleted_at"`
	QueuePosition    *int         `json:"queue_position"` // queued のジョブの待ち順（先頭が 1）。なければ null
	// FailedJobType は failed のとき、最後に失敗したジョブの種類（provision / reconfigure / destroy / restart）。それ以外は null
	FailedJobType *state.JobType `json:"failed_job_type"`
	// ActiveJobType は、終わっていないジョブ（queued か running）があるとき、その種類（provision / reconfigure / restart / destroy）。
	// 無ければ項目ごと省く（updating が設定の変更か再起動かを画面で出し分けるため）
	ActiveJobType *state.JobType `json:"active_job_type,omitempty"`

	// 有効期限。expires_at は最初の構築の完了時に決まる（それまでは null）
	ExpiresAt        *Timestamp `json:"expires_at"`
	Extendable       bool       `json:"extendable"`         // いま所有者が延長できるか
	ExtendableFrom   *Timestamp `json:"extendable_from"`    // 所有者が延長できるようになる時刻（expires_at - EXTEND_WINDOW_DAYS）
	TTLDays          int        `json:"ttl_days"`           // 設定値（provisioner が haas_instance_ready に使う）
	ExtendDays       int        `json:"extend_days"`        // 同上
	ExtendWindowDays int        `json:"extend_window_days"` // 同上

	DeleteReason   *string    `json:"delete_reason"`    // user / admin / expired / withdrawn（削除していなければ null）
	LastRollbackAt *Timestamp `json:"last_rollback_at"` // reconfigure を最後に巻き戻した時刻（次の reconfigure の成功で null）

	// API には出さない列
	Settings          settings.Settings  `json:"-"` // 利用者の設定（クライアントシークレットは含まない）
	PreviousSettings  *settings.Settings `json:"-"` // 変更前の設定（reconfigure の巻き戻し用。変更中でなければ nil）
	ClientSecretSet   bool               `json:"-"` // OIDC のクライアントシークレットが DB にあるか
	APIKeyPrefix      *string            `json:"-"` // 運営用の API キーの接頭辞（haas-control が一覧から隠すため）
	LastFailedJobID   *string            `json:"-"` // 再試行の戻り先を決める
	SettingsChangedAt *Timestamp         `json:"-"` // 設定の変更か修復を最後に受け付けた時刻（SETTINGS_MIN_INTERVAL の検査）
	ExpiryNoticeStage int                `json:"-"` // 送った期限の通知（残り日数のしきい値。0 は未通知）
}

// SettingsView は GET /v1/instances/{id}/settings などで返す settings（client_secret_set を埋めたもの）。
func (in *Instance) SettingsView() settings.Settings {
	s := in.Settings
	s.OIDC.ClientSecret = nil
	s.OIDC.ClientSecretSet = in.ClientSecretSet
	return s
}

type Event struct {
	ID         string          `json:"id"`
	InstanceID string          `json:"instance_id"`
	ActorID    *string         `json:"actor_id"`
	ActorRole  string          `json:"actor_role"`
	Type       string          `json:"type"`
	Detail     json.RawMessage `json:"detail"`
	CreatedAt  Timestamp       `json:"created_at"`
}

// JobInstance はジョブの instance。instance の項目に、provisioner に渡す user_config を足したもの。
// user_config は Headscale 0.29.8 のキーの形で、OIDC が有効ならクライアントシークレットが平文で入る（ジョブの応答にだけ出す）。
type JobInstance struct {
	*Instance
	UserConfig map[string]any `json:"user_config"`
}

// Job は claim の応答（design.md 5 章の job。instance は haas-design.md 5.1）。
type Job struct {
	ID       string        `json:"id"`
	Type     state.JobType `json:"type"`
	Attempts int           `json:"attempts"`
	LeaseID  string        `json:"lease_id"`
	Instance *JobInstance  `json:"instance"`

	status     string
	instanceID string
}

// 履歴に残す操作者の役割
const (
	RoleUser   = "user"
	RoleAdmin  = "admin"
	RoleSystem = "system" // provisioner などのワーカー
)

type Actor struct {
	ID   string
	Role string
}

// Error は API の利用者に返すエラー。httpapi がそのまま JSON にする。
type Error struct {
	Status  int
	Code    string
	Message string
	Fields  map[string]string
	// RetryAfter は 429 のとき、次に受け付けるまでの秒数（httpapi が Retry-After と本文の retry_after_seconds に入れる。0 なら付けない）
	RetryAfter int
	cause      error // errors.Is で原因を判定するため（例 state.ErrInvalidTransition）
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func (e *Error) Unwrap() error { return e.cause }

func errNotFound(what string) error {
	return &Error{Status: http.StatusNotFound, Code: "not_found", Message: what + "が見つかりません"}
}

func errValidation(fields map[string]string) error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Message: "入力に誤りがあります", Fields: fields}
}

// errInvalidState は状態に合わない操作。原因が状態遷移のときは state.ErrInvalidTransition を包む。
func errInvalidState(msg string, cause error) error {
	return &Error{Status: http.StatusConflict, Code: "invalid_state", Message: msg, cause: cause}
}

func errForbidden(msg string) error {
	return &Error{Status: http.StatusForbidden, Code: "forbidden", Message: msg}
}

// idGen は ULID を作る。同じミリ秒の中でも単調に増えるので、作った順に並べられる。
type idGen struct {
	mu      sync.Mutex
	entropy *ulid.MonotonicEntropy
}

func newIDGen() *idGen { return &idGen{entropy: ulid.Monotonic(rand.Reader, 0)} }

func (g *idGen) New(t time.Time) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	id, err := ulid.New(ulid.Timestamp(t), g.entropy)
	if err != nil {
		// 同じミリ秒で使い切ったときなど。新しい乱数源でやり直す
		g.entropy = ulid.Monotonic(rand.Reader, 0)
		id = ulid.MustNew(ulid.Timestamp(t), g.entropy)
	}
	return id.String()
}

// Package clients は haas-tenant と notifier の内部 API を呼ぶ。
package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// ErrLockLost は heartbeat などで 409 が返った（ジョブがほかに渡った、または終わっている）ことを表す。
var ErrLockLost = errors.New("job lock lost")

type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("api: status %d: %s %s", e.Status, e.Code, e.Message)
}

type base struct {
	url   string
	token string
	http  *http.Client
}

// newBase の peer は宛先のサービス名（トレースとメトリクスに使う）。
func newBase(peer, baseURL, token string) base {
	return base{url: baseURL, token: token, http: &http.Client{Timeout: 30 * time.Second, Transport: telemetry.Transport(peer, nil)}}
}

func (b base) do(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if raw, ok := in.(rawJSON); ok {
		body = bytes.NewReader(raw)
	} else if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.url+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return resp.StatusCode, &APIError{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	if out != nil && resp.StatusCode != http.StatusNoContent && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// Instance は haas-tenant の instance 表現のうち、provisioner が使う部分。
type Instance struct {
	ID          string `json:"id"`
	HeadscaleID string `json:"headscale_id"`
	FQDN        string `json:"fqdn"`
	URL         string `json:"url"`
	OwnerID     string `json:"owner_id"`
	OwnerEmail  string `json:"owner_email"`
	OwnerName   string `json:"owner_name"`
	Status      string `json:"status"`
	// UserConfig は haas-tenant が settings から作った Headscale の設定（Headscale のキーの形）。
	// JSON のオブジェクトか、YAML（JSON を含む）の文字列で来る。無ければ空。OIDC のクライアントシークレットが平文で入る
	UserConfig UserConfig `json:"user_config"`
	// 有効期限の設定（haas-tenant が job の instance に入れる。haas_instance_ready の本文に使う。無ければ nil）
	TTLDays          *int `json:"ttl_days"`
	ExtendDays       *int `json:"extend_days"`
	ExtendWindowDays *int `json:"extend_window_days"`
}

// UserConfig は job の instance の user_config の生の値。オブジェクトでも文字列（YAML）でも受け、解釈は stack が行う。
// 中身にクライアントシークレットが入るので、ログやエラー文にそのまま出さない。
type UserConfig []byte

func (u *UserConfig) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*u = nil
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("user_config: %w", err)
		}
		*u = UserConfig(s)
		return nil
	}
	if b[0] != '{' {
		return errors.New("user_config: must be an object or a YAML string")
	}
	*u = append(UserConfig(nil), b...)
	return nil
}

type Job struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Attempts int      `json:"attempts"`
	LeaseID  string   `json:"lease_id"` // claim のたびに tenant が発行する。以後の報告にすべて付ける
	Instance Instance `json:"instance"`
}

type Tenant struct{ base }

func NewTenant(baseURL, token string) *Tenant { return &Tenant{newBase("haas-tenant", baseURL, token)} }

// Claim はジョブを 1 件取る。なければ nil を返す。
// 応答は {"job":{...}} を正とし、job をそのまま返す形も受け付ける。
func (t *Tenant) Claim(ctx context.Context, workerID string) (*Job, error) {
	var raw json.RawMessage
	status, err := t.do(ctx, http.MethodPost, "/v1/jobs/claim", map[string]string{"worker_id": workerID}, &raw)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent || len(raw) == 0 {
		return nil, nil
	}
	var wrapped struct {
		Job *Job `json:"job"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, fmt.Errorf("decode claim: %w", err)
	}
	if wrapped.Job != nil {
		return wrapped.Job, nil
	}
	var j Job
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("decode claim: %w", err)
	}
	if j.ID == "" {
		return nil, errors.New("claim: response has no job")
	}
	return &j, nil
}

// Lease はジョブの持ち主を表す（tenant は id と lease_id の両方で照合する）。
type Lease struct {
	JobID    string
	WorkerID string
	LeaseID  string
}

func (l Lease) path(op string) string { return "/v1/jobs/" + url.PathEscape(l.JobID) + "/" + op }

func (l Lease) body(extra map[string]any) map[string]any {
	b := map[string]any{"worker_id": l.WorkerID, "lease_id": l.LeaseID}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func (t *Tenant) Heartbeat(ctx context.Context, l Lease) error {
	_, err := t.do(ctx, http.MethodPost, l.path("heartbeat"), l.body(nil), nil)
	return lockLost(err)
}

// Result は complete の result。APIKey は provision のときだけ入れる（haas-tenant が暗号化して保存する）。
// APIKey は秘密なので、Result をログに出さない。
type Result struct {
	HeadscaleVersion string `json:"headscale_version,omitempty"`
	HeadscaleImage   string `json:"headscale_image,omitempty"`
	APIKey           string `json:"api_key,omitempty"`
}

func (t *Tenant) Complete(ctx context.Context, l Lease, r Result) error {
	_, err := t.do(ctx, http.MethodPost, l.path("complete"), l.body(map[string]any{"result": r}), nil)
	return lockLost(err)
}

// Failure は fail の本文。RolledBack は reconfigure で元の構成に戻せたこと。
type Failure struct {
	Error      string
	Retryable  bool
	RolledBack bool
}

func (t *Tenant) Fail(ctx context.Context, l Lease, f Failure) error {
	_, err := t.do(ctx, http.MethodPost, l.path("fail"), l.body(map[string]any{
		"error": f.Error, "retryable": f.Retryable, "rolled_back": f.RolledBack,
	}), nil)
	return lockLost(err)
}

// Release はジョブを手放して queued に戻す（正常に停止するとき）。
func (t *Tenant) Release(ctx context.Context, l Lease) error {
	_, err := t.do(ctx, http.MethodPost, l.path("release"), l.body(nil), nil)
	return lockLost(err)
}

// AppendLogs はジョブのログの行を足す（docs/job-log-design.md 3.1）。409（リースが合わない）は ErrLockLost を包んで返す。
// 呼び出し側は ctx に telemetry.Untraced を付ける（2 秒おきに続くので span を作らない）。
// 本文は < > & をエスケープしない JSON にする（tenant は送られた JSON の大きさで 256KiB を数え、記録係も同じ形で数える）。
func (t *Tenant) AppendLogs(ctx context.Context, l Lease, lines []joblog.Line) error {
	body, err := joblog.EncodeJSON(l.body(map[string]any{"lines": lines}))
	if err != nil {
		return err
	}
	_, err = t.do(ctx, http.MethodPost, l.path("logs"), rawJSON(body), nil)
	return lockLost(err)
}

// rawJSON は、組み終えた JSON をそのまま送る本文。
type rawJSON []byte

func lockLost(err error) error {
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict {
		return fmt.Errorf("%w: %v", ErrLockLost, err)
	}
	return err
}

type Notifier struct{ base }

func NewNotifier(baseURL, token string) *Notifier {
	return &Notifier{newBase("notifier", baseURL, token)}
}

type Message struct {
	Template       string         `json:"template"`
	To             string         `json:"to"`
	Data           map[string]any `json:"data"`
	IdempotencyKey string         `json:"idempotency_key"`
}

func (n *Notifier) Send(ctx context.Context, m Message) error {
	_, err := n.do(ctx, http.MethodPost, "/v1/messages", m, nil)
	return err
}

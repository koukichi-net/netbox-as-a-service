package service

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/headscaleid"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/settings"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/telemetry"
)

// メールのテンプレート（haas-design.md 5.3。HaaS のものは haas_ で始める）
const (
	tplRequestReceived  = "haas_request_received"
	tplAdminNewRequest  = "haas_admin_new_request"
	tplRequestRejected  = "haas_request_rejected"
	tplInstanceDeleted  = "haas_instance_deleted"
	tplInstanceExpiring = "haas_instance_expiring"
	tplInstanceExtended = "haas_instance_extended"
	tplInstanceExpired  = "haas_instance_expired"
)

// AdminInstancePath は管理者ポータルの HaaS のインスタンスの画面（haas-design.md 6.2。ADMIN_PORTAL_URL の後ろに付ける）。
const AdminInstancePath = "/haas/instances/"

// mailKey は notifier の idempotency_key。NaaS の tenant（"tenant:"）とぶつからないよう "haas-tenant:" で始める。
func mailKey(instanceID string, parts ...string) string {
	return "haas-tenant:" + instanceID + ":" + strings.Join(parts, ":")
}

// 暗号文の付加データ（用途とインスタンス）。列を動かしても同じ行の中なら開ける
func secretAAD(instanceID string) string { return "oidc_client_secret:" + instanceID }
func apiKeyAAD(instanceID string) string { return "api_key:" + instanceID }

// parseSettings は settings の JSON を読んで検査する。誤りは "settings.<項目>" をキーにして返す。
// secretSet は、送られなかったときに DB にクライアントシークレットがあるか（OIDC を有効にできるか）。
func (s *Service) parseSettings(raw json.RawMessage, headscaleID string, secretSet bool) (settings.Settings, *string, map[string]string) {
	st, secret, err := settings.Parse(raw, headscaleID)
	if err != nil {
		var se settings.Errors
		if errors.As(err, &se) {
			return st, nil, se.Prefixed("settings")
		}
		return st, nil, map[string]string{"settings": "settings を解釈できません"}
	}
	fields := map[string]string{}
	if secret != nil {
		for k, v := range settings.ValidateSecret(*secret) {
			fields["settings."+k] = v
		}
	}
	errs := st.Validate(settings.ValidateOptions{
		ServerHost:      s.FQDN(headscaleID),
		AllowHTTPIssuer: s.cfg.AllowHTTPIssuer,
		SecretSet:       secret != nil || secretSet,
	})
	for k, v := range errs {
		fields["settings."+k] = v
	}
	if len(fields) > 0 {
		return st, nil, fields
	}
	return st, secret, nil
}

// checkReadActor は読み出し（GET .../settings、.../config）の操作者を確かめる。
//   - actorRequired（admin-portal 以外のトークン）なら、actor_id と actor_role=user が必須で、所有者本人に限る
//   - admin-portal のトークンでは省いてよい。user を付ければ所有者本人かを見る
//
// 書き込みの規則（checkWriteActor）とは、admin-portal のトークンで役割を省ける点が違う。
func checkReadActor(a Actor, ownerID string, actorRequired bool) error {
	a.ID = strings.TrimSpace(a.ID)
	if actorRequired {
		if a.ID == "" || len(a.ID) > maxIDLen {
			return errValidation(map[string]string{"actor_id": "必須です（64 文字以内）"})
		}
		if a.Role == RoleAdmin {
			return errForbidden("このトークンでは actor_role は user だけを受け付けます")
		}
		if a.Role != RoleUser {
			return errValidation(map[string]string{"actor_role": "user を指定してください"})
		}
	}
	switch a.Role {
	case "", RoleAdmin:
		return nil
	case RoleUser:
		if a.ID != ownerID {
			return errForbidden("所有者ではないため読めません")
		}
		return nil
	}
	return errValidation(map[string]string{"actor_role": "user か admin を指定してください"})
}

// errTooManyRequests は、設定の変更や修復を前の受け付けから SETTINGS_MIN_INTERVAL のうちに頼まれたとき。
func errTooManyRequests(wait time.Duration) error {
	secs := int(math.Ceil(wait.Seconds()))
	return &Error{Status: http.StatusTooManyRequests, Code: "too_many_requests", RetryAfter: secs,
		Message: fmt.Sprintf("変更を受け付けたばかりです。%d 秒ほど待ってからやり直してください", secs)}
}

// checkSettingsInterval は、前の設定の変更・修復の受け付けから SETTINGS_MIN_INTERVAL が過ぎたかを確かめる
// （同時に 1 件しか動かない provisioner を、1 つのインスタンスの変更の連打でふさがせないため）。
func (s *Service) checkSettingsInterval(in *Instance) error {
	if s.cfg.SettingsMinInterval <= 0 || in.SettingsChangedAt == nil {
		return nil
	}
	if wait := in.SettingsChangedAt.Add(s.cfg.SettingsMinInterval).Sub(s.Now()); wait > 0 {
		return errTooManyRequests(wait)
	}
	return nil
}

// sameSecret は、送られたクライアントシークレットが DB の今の値と同じかどうか（定数時間で比べる）。
func (s *Service) sameSecret(ctx context.Context, tx *sql.Tx, in *Instance, secret string) (bool, error) {
	if !in.ClientSecretSet {
		return false, nil
	}
	var enc []byte
	if err := tx.QueryRowContext(ctx, "SELECT oidc_client_secret_enc FROM instances WHERE id = ?", in.ID).Scan(&enc); err != nil {
		return false, err
	}
	cur, err := s.box.Open(enc, secretAAD(in.ID))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(cur, []byte(secret)) == 1, nil
}

// GetSettings は settings を返す（クライアントシークレットは client_secret_set だけ）。
func (s *Service) GetSettings(ctx context.Context, id string, reader Actor, actorRequired bool) (settings.Settings, error) {
	in, err := s.getInstance(ctx, s.db, id, false)
	if err != nil {
		return settings.Settings{}, err
	}
	if err := checkReadActor(reader, in.OwnerID, actorRequired); err != nil {
		return settings.Settings{}, err
	}
	return in.SettingsView(), nil
}

// SetSettings は settings を検査して保存し、reconfigure を積む（PUT /v1/instances/{id}/settings。running のときだけ）。
// 省いた項目は既定値にする（全体の置き換え）。oidc.client_secret を省くと今の値を残す。
// 変更前の settings とクライアントシークレットを控え、reconfigure が巻き戻されたらそれに戻す。
// 中身が今と同じ（シークレットも同じか省いた）ならジョブを積まず、今のまま返す。
// 前の変更・修復の受け付けから SETTINGS_MIN_INTERVAL のうちは 429 too_many_requests。
func (s *Service) SetSettings(ctx context.Context, id string, actor Actor, raw json.RawMessage) (*Instance, error) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, errValidation(map[string]string{"settings": "必須です"})
	}
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if err := checkWriteActor(&actor, in.OwnerID); err != nil {
			return err
		}
		st, secret, fields := s.parseSettings(raw, in.HeadscaleID, in.ClientSecretSet)
		if len(fields) > 0 {
			return errValidation(fields)
		}
		if in.Status != state.Running {
			return errInvalidState("状態が "+string(in.Status)+" のため、この操作はできません", nil)
		}
		old := in.Settings
		changed := settings.ChangedSections(old, st)
		if changed == nil {
			changed = []string{}
		}
		if secret != nil {
			same, err := s.sameSecret(ctx, tx, in, *secret)
			if err != nil {
				return err
			}
			if same {
				secret = nil
			}
		}
		if len(changed) == 0 && secret == nil {
			return nil // 何も変わらない。ジョブを積まない
		}
		if err := s.checkSettingsInterval(in); err != nil {
			return err
		}
		now := s.Now()
		if err := s.apply(ctx, tx, in, state.ChangeSettings, actor, "settings_changed",
			map[string]any{"changed": changed, "client_secret_changed": secret != nil, "oidc_enabled": st.OIDC.Enabled}, func(in *Instance) {
				in.PreviousSettings = &old
				in.Settings = st
				in.SettingsChangedAt = &Timestamp{now}
			}); err != nil {
			return err
		}
		// 今のクライアントシークレットを控え、送られたものがあれば置き換える
		if secret == nil {
			_, err := tx.ExecContext(ctx, `UPDATE instances SET previous_oidc_client_secret_enc = oidc_client_secret_enc WHERE id = ?`, in.ID)
			return err
		}
		enc, err := s.box.Seal([]byte(*secret), secretAAD(in.ID))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE instances SET previous_oidc_client_secret_enc = oidc_client_secret_enc,
			oidc_client_secret_enc = ? WHERE id = ?`, enc, in.ID)
		return err
	})
}

// Repair は settings を変えずに reconfigure を積む（POST /v1/instances/{id}/reconfigure。running のときだけ）。
// provisioner は reconfigure のたびに運営用の API キーが有効かを確かめ、失効・削除されていれば作り直して
// complete の result.api_key で返す（利用者が自分の API キーで運営用のキーを消したときの修復）。
// settings を変えないので変更前の控え（previous_settings）は作らず、失敗して巻き戻しても settings は今のまま。
// 設定の変更と合わせて SETTINGS_MIN_INTERVAL の間隔を守らせる。
func (s *Service) Repair(ctx context.Context, id string, actor Actor) (*Instance, error) {
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if err := checkWriteActor(&actor, in.OwnerID); err != nil {
			return err
		}
		if in.Status != state.Running {
			return errInvalidState("状態が "+string(in.Status)+" のため、この操作はできません", nil)
		}
		if err := s.checkSettingsInterval(in); err != nil {
			return err
		}
		now := s.Now()
		return s.apply(ctx, tx, in, state.Repair, actor, "repair_requested", nil, func(in *Instance) {
			in.SettingsChangedAt = &Timestamp{now}
		})
	})
}

// ImportSettings は貼られた config.yaml から settings の下書きを作る（POST /v1/settings/import。保存しない）。
// headscaleID（省略可）があれば、base_domain の既定値と Headscale の URL との比較に使う。
// YAML の読み取りと検査を span（settings.import）にする（属性は付けない。貼られた YAML は利用者の入力なので、中身も大きさも載せない）。
func (s *Service) ImportSettings(ctx context.Context, configYAML, headscaleID string) (*settings.ImportResult, error) {
	_, span := telemetry.StartSpan(ctx, "settings.import")
	defer span.End() // 貼られた YAML の誤りは利用者への応答なので、span はエラーにしない
	opts := settings.ValidateOptions{AllowHTTPIssuer: s.cfg.AllowHTTPIssuer}
	if headscaleID = headscaleid.Normalize(headscaleID); headscaleID != "" {
		if r := headscaleid.Check(headscaleID); r != "" && r != headscaleid.ReasonReserved {
			return nil, errValidation(map[string]string{"headscale_id": reasonMessage(r)})
		}
		opts.ServerHost = s.FQDN(headscaleID)
	}
	res, errs := settings.Import([]byte(configYAML), headscaleID, opts)
	if len(errs) > 0 {
		return nil, errValidation(errs)
	}
	return res, nil
}

// ExportConfig は settings を Headscale の config.yaml の書式で返す（クライアントシークレットは伏せる）。
func (s *Service) ExportConfig(ctx context.Context, id string, reader Actor, actorRequired bool) ([]byte, string, error) {
	in, err := s.getInstance(ctx, s.db, id, false)
	if err != nil {
		return nil, "", err
	}
	if err := checkReadActor(reader, in.OwnerID, actorRequired); err != nil {
		return nil, "", err
	}
	b, err := in.Settings.Export(in.HeadscaleID, settings.Fixed{ServerURL: in.URL, TrustedProxies: s.cfg.TrustedProxies})
	return b, in.HeadscaleID, err
}

// userConfig はジョブに入れる user_config を作る。OIDC が有効なときだけクライアントシークレットを復号する。
func (s *Service) userConfig(ctx context.Context, q queryer, in *Instance) (map[string]any, error) {
	secret := ""
	if in.Settings.OIDC.Enabled {
		var enc []byte
		if err := q.QueryRowContext(ctx, "SELECT oidc_client_secret_enc FROM instances WHERE id = ?", in.ID).Scan(&enc); err != nil {
			return nil, err
		}
		if len(enc) > 0 {
			pt, err := s.box.Open(enc, secretAAD(in.ID))
			if err != nil {
				return nil, err
			}
			secret = string(pt)
		}
	}
	return in.Settings.UserConfig(secret), nil
}

// ControlInfo は haas-control に渡すもの（GET /v1/instances/{id}/control）。
type ControlInfo struct {
	HeadscaleID string       `json:"headscale_id"`
	Status      state.Status `json:"status"`
	BaseURL     string       `json:"base_url"`
	APIKey      string       `json:"api_key"`
	// APIKeyPrefix は運営用の API キーの接頭辞（Headscale の一覧では hskey-api-<接頭辞>-*** と出る）。haas-control が一覧から隠すのに使う
	APIKeyPrefix string `json:"api_key_prefix"`
}

func errNotRunning(st state.Status) error {
	return &Error{Status: http.StatusConflict, Code: "not_running", Message: "状態が " + string(st) + " のため、Headscale を操作できません"}
}

// Control は、操作者が持ち主（または管理者）かを確かめて、テナントの Headscale を呼ぶための URL と運営用の API キーを返す。
// running と updating 以外は 409 not_running。API キーがまだ無ければ 409 api_key_unavailable。
func (s *Service) Control(ctx context.Context, id string, actor Actor) (*ControlInfo, error) {
	if err := checkActorID(&actor); err != nil {
		return nil, err
	}
	in, err := s.getInstance(ctx, s.db, id, false)
	if err != nil {
		return nil, err
	}
	if err := checkWriteActor(&actor, in.OwnerID); err != nil {
		return nil, err
	}
	if in.Status != state.Running && in.Status != state.Updating {
		return nil, errNotRunning(in.Status)
	}
	var enc []byte
	if err := s.db.QueryRowContext(ctx, "SELECT api_key_enc FROM instances WHERE id = ?", in.ID).Scan(&enc); err != nil {
		return nil, err
	}
	if len(enc) == 0 {
		return nil, &Error{Status: http.StatusConflict, Code: "api_key_unavailable", Message: "運営用の API キーがまだありません"}
	}
	key, err := s.box.Open(enc, apiKeyAAD(in.ID))
	if err != nil {
		return nil, err
	}
	out := &ControlInfo{HeadscaleID: in.HeadscaleID, Status: in.Status, BaseURL: s.InternalURL(in.HeadscaleID), APIKey: string(key)}
	if in.APIKeyPrefix != nil {
		out.APIKeyPrefix = *in.APIKeyPrefix
	}
	return out, nil
}

// apiKeyPrefixOf は Headscale の API キーから、一覧や失効に使う接頭辞を取り出す（0.29.8 の hscontrol/db/api_key.go と同じ規則）。
//   - 今の形 hskey-api-<12 文字>-<64 文字> → 12 文字
//   - 古い形 <7 文字>.<秘密> → 7 文字
//
// どちらでもなければ空。
func apiKeyPrefixOf(key string) string {
	const newPrefix = "hskey-api-"
	if rest, ok := strings.CutPrefix(key, newPrefix); ok {
		if len(rest) > 13 && rest[12] == '-' && urlSafe(rest[:12]) {
			return rest[:12]
		}
		return ""
	}
	if p, _, ok := strings.Cut(key, "."); ok && len(p) == 7 && urlSafe(p) {
		return p
	}
	return ""
}

// urlSafe は Headscale が接頭辞に使う文字（base64 の URL 用の文字 A-Z a-z 0-9 - _）だけかどうか。
func urlSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return s != ""
}

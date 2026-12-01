package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/outbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
)

// 有効期限（design.md 5 章「有効期限」。HaaS も同じ。haas-design.md 1 章）。
//   - expires_at は最初の provision の完了時に now + INSTANCE_TTL_DAYS にする
//   - 所有者は、残りが EXTEND_WINDOW_DAYS 以下のときだけ延長できる。管理者はいつでも延長できる
//   - 延長は、今の expires_at に EXTEND_DAYS を足す
//   - 期限が近づいたら、残り EXTEND_WINDOW_DAYS・3・1 日の各段階で 1 回ずつ通知する
//   - 期限を過ぎたら、ジョブが動いていないときに destroy を積む（deleting）

const day = 24 * time.Hour

// 削除の理由（instances.delete_reason）。expired は destroy の完了時のメールを変える。
const (
	DeleteReasonUser      = "user"
	DeleteReasonAdmin     = "admin"
	DeleteReasonExpired   = "expired"
	DeleteReasonWithdrawn = "withdrawn" // 承認前（pending）や却下後（rejected）に取り下げた
)

var jst = time.FixedZone("JST", 9*3600)

// jstDate はメールに載せる日付（例 "2027年1月27日"）。
func jstDate(t time.Time) string {
	t = t.In(jst)
	return fmt.Sprintf("%d年%d月%d日", t.Year(), int(t.Month()), t.Day())
}

// ownerCanExtendStatus は所有者が延長できる状態。
func ownerCanExtendStatus(st state.Status) bool {
	return st == state.Running || st == state.Updating || st == state.Failed
}

// fillExpiry は API に出す期限の補助項目（extendable など）と設定値を埋める。
func (s *Service) fillExpiry(in *Instance) {
	in.TTLDays = s.cfg.InstanceTTLDays
	in.ExtendDays = s.cfg.ExtendDays
	in.ExtendWindowDays = s.cfg.ExtendWindowDays
	in.Extendable = false
	in.ExtendableFrom = nil
	if in.ExpiresAt == nil {
		return
	}
	from := in.ExpiresAt.Add(-time.Duration(s.cfg.ExtendWindowDays) * day)
	in.ExtendableFrom = &Timestamp{from}
	in.Extendable = ownerCanExtendStatus(in.Status) && !s.Now().Before(from)
}

func errExtendNotAvailable() error {
	return &Error{Status: http.StatusConflict, Code: "extend_not_available",
		Message: "延長できるのは、有効期限まで残りが少なくなってからです"}
}

// Extend は有効期限を EXTEND_DAYS だけ延ばす（今の expires_at から）。
// 役割は呼び出し側（httpapi）で決めて渡す。user は所有者本人で、残りが EXTEND_WINDOW_DAYS 以下のときだけ。
func (s *Service) Extend(ctx context.Context, id string, actor Actor) (*Instance, error) {
	if err := checkActorID(&actor); err != nil {
		return nil, err
	}
	if actor.Role != RoleUser && actor.Role != RoleAdmin {
		return nil, errValidation(map[string]string{"actor_role": "user か admin を指定してください"})
	}
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if actor.Role == RoleUser && actor.ID != in.OwnerID {
			return errForbidden("所有者ではないため操作できません")
		}
		if in.ExpiresAt == nil || in.Status == state.Deleting || in.Status == state.Deleted {
			return errInvalidState("状態が "+string(in.Status)+" のため、延長できません", nil)
		}
		now := s.Now()
		if actor.Role == RoleUser {
			// 二重押しの 2 回目は、延長後の残りが窓の外になるのでここで断る
			if !ownerCanExtendStatus(in.Status) || in.ExpiresAt.Sub(now) > time.Duration(s.cfg.ExtendWindowDays)*day {
				return errExtendNotAvailable()
			}
		}
		from := in.ExpiresAt.Time
		to := from.Add(time.Duration(s.cfg.ExtendDays) * day)
		in.ExpiresAt = &Timestamp{to}
		in.ExpiryNoticeStage = 0
		in.UpdatedAt = ts(now)
		if err := s.saveInstance(ctx, tx, in); err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, in.ID, actor, "extended", map[string]any{
			"from": from.UTC().Format(time.RFC3339), "to": to.UTC().Format(time.RFC3339), "days": s.cfg.ExtendDays,
		}); err != nil {
			return err
		}
		return s.enqueueMail(ctx, tx, outbox.Message{
			Template: tplInstanceExtended, To: in.OwnerEmail,
			IdempotencyKey: mailKey(in.ID, tplInstanceExtended, fmt.Sprint(to.Unix())),
			Data:           map[string]any{"name": in.OwnerName, "headscale_id": in.HeadscaleID, "expires_at": jstDate(to)},
		})
	})
}

// noticeStages は期限の通知を送る残り日数（大きい順）。最初の段階は延長できるようになる時点。
func (s *Service) noticeStages() []int {
	out := []int{s.cfg.ExtendWindowDays}
	for _, d := range []int{3, 1} {
		if d < out[len(out)-1] {
			out = append(out, d)
		}
	}
	return out
}

// dueStage は、残り remaining で送るべき段階を返す（送るものがなければ 0）。
// 複数の段階をまとめて越えたときは、いちばん差し迫ったものだけを返す。
func (s *Service) dueStage(remaining time.Duration, sent int) int {
	if remaining <= 0 {
		return 0
	}
	due := 0
	for _, d := range s.noticeStages() {
		if remaining <= time.Duration(d)*day {
			due = d
		}
	}
	if due == 0 || (sent != 0 && sent <= due) {
		return 0
	}
	return due
}

// daysLeft は残り日数（切り上げ）。
func daysLeft(remaining time.Duration) int {
	return int((remaining + day - 1) / day)
}

// RunExpiry は interval ごとに ExpireOnce と、ジョブのログの片付け（PurgeJobLogs）を呼ぶ。ctx が終わると戻る。
func (s *Service) RunExpiry(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.ExpireOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("有効期限の処理に失敗", "err", err)
		}
		// 途中で止まっても（エラー、ctx の取り消し）、それまでに消した数は残す。取り消しはエラーにしない
		n, err := s.PurgeJobLogs(ctx)
		if n > 0 {
			s.log.Info("期間を過ぎたジョブのログを消しました", "jobs", n, "retention_days", s.cfg.JobLogRetentionDays)
		}
		if err != nil && ctx.Err() == nil {
			s.log.Error("ジョブのログの片付けに失敗", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ExpireOnce は期限の通知と、期限切れのインスタンスの削除を 1 回分行う。
// 1 件ずつ行ロック（SKIP LOCKED）を取って確かめ直すので、tenant が複数動いていても二重に処理しない。
func (s *Service) ExpireOnce(ctx context.Context) error {
	now := s.Now()
	window := now.Add(time.Duration(s.cfg.ExtendWindowDays) * day)
	ids, err := s.idsWhere(ctx, `status IN ('running','updating','failed') AND expires_at IS NOT NULL
		AND expires_at > ? AND expires_at <= ?`, now, window)
	if err != nil {
		return err
	}
	mailed := false
	for _, id := range ids {
		sent, err := s.noticeOne(ctx, id)
		if err != nil {
			return err
		}
		mailed = mailed || sent
	}
	ids, err = s.idsWhere(ctx, `status IN ('running','failed') AND expires_at IS NOT NULL AND expires_at <= ?`, now)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.expireOne(ctx, id); err != nil {
			return err
		}
	}
	if mailed {
		s.kickMail()
	}
	return nil
}

func (s *Service) idsWhere(ctx context.Context, cond string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM instances WHERE "+cond+" ORDER BY expires_at, id LIMIT 500", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// lockForExpiry はインスタンスを行ロックする。ほかの処理が持っていれば待たずに nil を返す（次の回に回す）。
func (s *Service) lockForExpiry(ctx context.Context, tx *sql.Tx, id string) (*Instance, error) {
	in, err := s.scanInstance(tx.QueryRowContext(ctx, selectInstance(true)+" FROM instances WHERE id = ? FOR UPDATE SKIP LOCKED", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return in, err
}

func (s *Service) noticeOne(ctx context.Context, id string) (bool, error) {
	sent := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		sent = false
		in, err := s.lockForExpiry(ctx, tx, id)
		if err != nil || in == nil || in.ExpiresAt == nil || !ownerCanExtendStatus(in.Status) {
			return err
		}
		remaining := in.ExpiresAt.Sub(s.Now())
		stage := s.dueStage(remaining, in.ExpiryNoticeStage)
		if stage == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE instances SET expiry_notice_stage = ? WHERE id = ?", stage, in.ID); err != nil {
			return err
		}
		portalURL := s.cfg.UserPortalURL
		if portalURL != "" {
			portalURL += "/instances/" + in.ID
		}
		left := daysLeft(remaining)
		if err := s.insertEvent(ctx, tx, in.ID, systemActor(""), "expiry_notice", map[string]any{
			"stage": stage, "days_left": left, "expires_at": in.ExpiresAt.UTC().Format(time.RFC3339),
		}); err != nil {
			return err
		}
		sent = true
		return s.enqueueMail(ctx, tx, outbox.Message{
			Template: tplInstanceExpiring, To: in.OwnerEmail,
			IdempotencyKey: mailKey(in.ID, tplInstanceExpiring, fmt.Sprint(in.ExpiresAt.Unix()), fmt.Sprint(stage)),
			Data: map[string]any{"name": in.OwnerName, "headscale_id": in.HeadscaleID, "url": in.URL,
				"expires_at": jstDate(in.ExpiresAt.Time), "days_left": left, "portal_url": portalURL,
				"extend_days": s.cfg.ExtendDays},
		})
	})
	return sent, err
}

// expireOne は期限切れのインスタンスに destroy を積む。updating やジョブが動いている間は次の回に回す。
func (s *Service) expireOne(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		in, err := s.lockForExpiry(ctx, tx, id)
		if err != nil || in == nil || in.ExpiresAt == nil || in.ExpiresAt.After(s.Now()) {
			return err
		}
		if in.Status != state.Running && in.Status != state.Failed {
			return nil
		}
		var inFlight int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE instance_id = ? AND status IN ('queued','running')",
			in.ID).Scan(&inFlight); err != nil {
			return err
		}
		if inFlight > 0 {
			return nil
		}
		s.log.Info("有効期限を過ぎたインスタンスを削除します", "instance_id", in.ID, "headscale_id", in.HeadscaleID)
		reason := DeleteReasonExpired
		return s.apply(ctx, tx, in, state.Delete, systemActor(""), "expired",
			map[string]any{"expires_at": in.ExpiresAt.UTC().Format(time.RFC3339)},
			func(in *Instance) { in.DeleteReason = &reason })
	})
}

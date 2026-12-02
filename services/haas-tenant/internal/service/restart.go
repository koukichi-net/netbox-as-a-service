package service

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
)

// 再起動（POST /v1/instances/{id}/restart。design.md 5 章、haas-design.md 5.1）。
//   - 設定（NaaS はプラグインと MCP サーバー、HaaS は settings）は変えず、running → updating にして restart のジョブを積む。
//     ジョブの instance は reconfigure と同じ形
//   - 成功で running に戻す。失敗は reconfigure と同じ再試行の決まりで、最後まで失敗したら failed（巻き戻しは無い）。
//     管理者のやり直し（retry）は同じ種類 restart で積み直す
//   - 利用者は所有者本人だけ。所有者でなければ、存在しない場合と同じ 404 を返す（インスタンスがあることを漏らさない）
//   - 利用者の再起動は、同じインスタンスで前の restart のジョブを積んでから RESTART_COOLDOWN_SECONDS のうちは 429 restart_cooldown。
//     管理者には掛けない。判定とジョブを積むのはインスタンスの行ロックを取った同じトランザクションの中で行う

// errRestartCooldown は、前の再起動から RESTART_COOLDOWN_SECONDS が過ぎていないとき（wait は残りの時間）。
func errRestartCooldown(wait time.Duration) error {
	secs := max(int(math.Ceil(wait.Seconds())), 1)
	return &Error{Status: http.StatusTooManyRequests, Code: "restart_cooldown", RetryAfter: secs,
		Message: fmt.Sprintf("再起動を受け付けたばかりです。%d 秒ほど待ってからやり直してください", secs)}
}

// Restart は設定を変えずに restart のジョブを積む（running のときだけ）。
// actor_role は必須（推測しない）。user のときは所有者本人に限り、違えば 404 not_found（存在しない場合と同じ）。
func (s *Service) Restart(ctx context.Context, id string, actor Actor) (*Instance, error) {
	if err := checkActorID(&actor); err != nil {
		return nil, err
	}
	if actor.Role != RoleUser && actor.Role != RoleAdmin {
		return nil, errValidation(map[string]string{"actor_role": "user か admin を指定してください"})
	}
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		// 持ち主の確認は状態より先に行う（ほかの人のインスタンスの状態も漏らさない）
		if actor.Role == RoleUser && actor.ID != in.OwnerID {
			return errNotFound("インスタンス")
		}
		if in.Status != state.Running {
			return errInvalidState("状態が "+string(in.Status)+" のため、再起動できません", nil)
		}
		if actor.Role == RoleUser {
			if err := s.checkRestartCooldown(ctx, tx, in.ID); err != nil {
				return err
			}
		}
		return s.apply(ctx, tx, in, state.Restart, actor, "restart_requested", nil, nil)
	})
}

// checkRestartCooldown は、このインスタンスで前の restart のジョブ（管理者が積んだもの、やり直しを含む）を積んでから
// RestartCooldown が過ぎたかを確かめる。呼び出し側はインスタンスの行ロックを持っていること（同時の要求を直列にする）。
func (s *Service) checkRestartCooldown(ctx context.Context, tx *sql.Tx, instanceID string) error {
	if s.cfg.RestartCooldown <= 0 {
		return nil
	}
	var last sql.NullTime
	if err := tx.QueryRowContext(ctx, "SELECT MAX(created_at) FROM jobs WHERE instance_id = ? AND type = ?",
		instanceID, state.JobRestart).Scan(&last); err != nil {
		return err
	}
	if !last.Valid {
		return nil
	}
	if wait := last.Time.Add(s.cfg.RestartCooldown).Sub(s.Now()); wait > 0 {
		return errRestartCooldown(wait)
	}
	return nil
}

package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/outbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/settings"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/textutil"
)

func errJobNotOwned() error {
	return &Error{Status: http.StatusConflict, Code: "job_not_owned", Message: "このジョブはほかのワーカーに渡っています"}
}

func errJobNotRunning(st string) error {
	return &Error{Status: http.StatusConflict, Code: "invalid_state", Message: "ジョブの状態が " + st + " のため、この操作はできません"}
}

// JobReport はワーカーからの報告（heartbeat・complete・fail・release）の共通部分。
type JobReport struct {
	WorkerID string
	LeaseID  string
}

func (r *JobReport) check() error {
	fields := map[string]string{}
	r.WorkerID = strings.TrimSpace(r.WorkerID)
	r.LeaseID = strings.TrimSpace(r.LeaseID)
	if r.WorkerID == "" || len(r.WorkerID) > maxIDLen {
		fields["worker_id"] = "必須です（64 文字以内）"
	}
	if r.LeaseID == "" || len(r.LeaseID) > 64 {
		fields["lease_id"] = "必須です（claim の応答の lease_id）"
	}
	if len(fields) > 0 {
		return errValidation(fields)
	}
	return nil
}

func checkWorker(w string) (string, error) {
	w = strings.TrimSpace(w)
	if w == "" || len(w) > maxIDLen {
		return "", errValidation(map[string]string{"worker_id": "必須です（64 文字以内）"})
	}
	return w, nil
}

// newLeaseID は claim のたびに発行する乱数（128 ビット、16 進 32 文字）。
func newLeaseID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// retryBackoff は retryable な失敗のあと、次に取り出せるようになるまでの間隔。
func retryBackoff(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 30 * time.Second
	case attempts == 2:
		return 2 * time.Minute
	}
	return 5 * time.Minute
}

type lockedJob struct {
	id, instanceID, status, lease string
	typ                           state.JobType
	attempts                      int
}

// lockJob はジョブを行ロックして読み、報告の lease_id と照合する。
// lease_id が違えば job_not_owned（持ち主が替わった）。running でないかどうかは呼び出し側が見る。
func (s *Service) lockJob(ctx context.Context, tx *sql.Tx, id string, rep JobReport) (*lockedJob, error) {
	var j lockedJob
	var lease sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, instance_id, type, status, attempts, lease_id
		FROM jobs WHERE id = ? FOR UPDATE`, id).Scan(&j.id, &j.instanceID, &j.typ, &j.status, &j.attempts, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound("ジョブ")
	}
	if err != nil {
		return nil, err
	}
	j.lease = lease.String
	if j.lease != rep.LeaseID {
		return nil, errJobNotOwned()
	}
	return &j, nil
}

func systemActor(worker string) Actor { return Actor{ID: worker, Role: RoleSystem} }

// ClaimJob は、queued で run_after を過ぎたもの、または running でロック期限を過ぎたものを 1 件だけ排他的に取る。
// 取るたびに新しい lease_id を発行する。ロックが生きている running のジョブが MAX_RUNNING_JOBS 件以上あれば取らない。
// 取れるものがなければ nil を返す。
func (s *Service) ClaimJob(ctx context.Context, worker string) (*Job, error) {
	worker, err := checkWorker(worker)
	if err != nil {
		return nil, err
	}
	var out *Job
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		out = nil
		// claim 全体を 1 つの行ロックで直列化し、ワーカーが何台あっても同時に動くジョブが上限を超えないようにする
		var name string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM global_locks WHERE name = 'claim' FOR UPDATE").Scan(&name); err != nil {
			return err
		}
		var live int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE status = 'running' AND locked_until >= ?",
			s.Now()).Scan(&live); err != nil {
			return err
		}
		if live >= s.cfg.MaxRunningJobs {
			return nil
		}
		// 取れないジョブ（インスタンスの状態と食い違う、取り直しの上限）に当たったら、失敗にして次を探す
		for range 10 {
			now := s.Now()
			var j Job
			var prevWorker sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT id, instance_id, type, status, attempts, worker_id FROM jobs
				WHERE (status = 'queued' AND run_after <= ?) OR (status = 'running' AND locked_until < ?)
				ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`, now, now).
				Scan(&j.ID, &j.instanceID, &j.Type, &j.status, &j.Attempts, &prevWorker)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			reclaimed := j.status == "running"
			in, err := s.getInstance(ctx, tx, j.instanceID, true)
			if err != nil {
				return err
			}
			if reclaimed && j.Attempts >= s.cfg.MaxAttempts {
				if err := s.giveUpExpired(ctx, tx, &j, in, prevWorker.String); err != nil {
					return err
				}
				continue
			}
			detail := map[string]any{"job_id": j.ID, "job_type": j.Type, "attempts": j.Attempts + 1, "worker_id": worker}
			if reclaimed {
				detail["reclaimed_from"] = prevWorker.String
			}
			err = s.apply(ctx, tx, in, state.StartEvent(j.Type), systemActor(worker), "job_started", detail, nil)
			if errors.Is(err, state.ErrInvalidTransition) {
				s.log.ErrorContext(ctx, "インスタンスの状態と合わないジョブを失敗にします", "job_id", j.ID, "instance_id", in.ID, "status", in.Status)
				if err := s.failJobRow(ctx, tx, j.ID, "インスタンスの状態 "+string(in.Status)+" と合わないため取り消しました", now); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			lease := newLeaseID()
			// started_at は最初に取り出した時刻（取り出し直しでは変えない）。runs は実行の回数（release でも戻さない）
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'running', worker_id = ?, lease_id = ?, attempts = attempts + 1, runs = runs + 1,
				locked_until = ?, started_at = COALESCE(started_at, ?), updated_at = ? WHERE id = ?`,
				worker, lease, now.Add(s.cfg.LockDuration), now, now, j.ID); err != nil {
				return err
			}
			if in, err = s.getInstance(ctx, tx, j.instanceID, false); err != nil {
				return err
			}
			uc, err := s.userConfig(ctx, tx, in)
			if err != nil {
				// 鍵の取り違えなど。ジョブを渡さず、運用者が気づけるようにエラーで返す（値はログに出さない）
				s.log.ErrorContext(ctx, "ジョブの user_config を作れません（DATA_KEY_FILE を確かめてください）", "job_id", j.ID, "instance_id", in.ID, "err", err)
				return err
			}
			j.status = "running"
			j.Attempts++
			j.LeaseID = lease
			j.Instance = &JobInstance{Instance: in, UserConfig: uc}
			out = &j
			return nil
		}
		return nil
	})
	return out, err
}

// failJobRow はジョブを failed にする。lease_id は残す（同じ持ち主の送り直しには invalid_state を返すため）。
func (s *Service) failJobRow(ctx context.Context, tx *sql.Tx, jobID, msg string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'failed', locked_until = NULL, error = ?, finished_at = ?, updated_at = ?
		WHERE id = ?`, msg, now, now, jobID)
	return err
}

// giveUpExpired は、ロックの期限切れで取り直そうとしたジョブが試行回数の上限に達していたときに、
// ジョブとインスタンスを failed にする（ワーカーが何度も途中で止まるジョブを延々と回さない）。
func (s *Service) giveUpExpired(ctx context.Context, tx *sql.Tx, j *Job, in *Instance, prevWorker string) error {
	now := s.Now()
	msg := "ワーカーの応答が途絶えたまま試行回数の上限に達しました（ロックの期限切れ）"
	s.log.WarnContext(ctx, "取り直しの上限に達したジョブを失敗にします", "job_id", j.ID, "instance_id", in.ID, "attempts", j.Attempts)
	if err := s.failJobRow(ctx, tx, j.ID, msg, now); err != nil {
		return err
	}
	detail := map[string]any{"job_id": j.ID, "job_type": j.Type, "attempts": j.Attempts, "error": msg,
		"retryable": false, "will_retry": false, "reason": "lock_expired", "worker_id": prevWorker}
	err := s.apply(ctx, tx, in, state.FailedEvent(j.Type), systemActor(prevWorker), "job_failed", detail, func(in *Instance) {
		in.LastError = &msg
		in.LastFailedJobID = &j.ID
	})
	if errors.Is(err, state.ErrInvalidTransition) {
		// インスタンスの状態がすでに食い違っている（本来は起きない）。ジョブだけを失敗にしておく
		s.log.ErrorContext(ctx, "インスタンスの状態と合わないジョブです", "job_id", j.ID, "instance_id", in.ID, "status", in.Status)
		return nil
	}
	return err
}

// Heartbeat はロック期限を延ばす。lease_id が違えば 409 job_not_owned、running でなければ 409 invalid_state。
func (s *Service) Heartbeat(ctx context.Context, jobID string, rep JobReport) error {
	if err := rep.check(); err != nil {
		return err
	}
	now := s.Now()
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET locked_until = ?, updated_at = ?
		WHERE id = ? AND lease_id = ? AND status = 'running'`, now.Add(s.cfg.LockDuration), now, jobID, rep.LeaseID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var st string
	var lease sql.NullString
	err = s.db.QueryRowContext(ctx, "SELECT status, lease_id FROM jobs WHERE id = ?", jobID).Scan(&st, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return errNotFound("ジョブ")
	}
	if err != nil {
		return err
	}
	if lease.String != rep.LeaseID {
		return errJobNotOwned()
	}
	return errJobNotRunning(st)
}

// CompleteResult は complete の result（haas-design.md 5.1）。
type CompleteResult struct {
	HeadscaleVersion string `json:"headscale_version"`
	HeadscaleImage   string `json:"headscale_image"`
	// APIKey は provision で作った運営用の API キー（省略可）。暗号化して保存し、接頭辞も控える
	APIKey string `json:"api_key"`
}

// maxAPIKeyLen は受け付ける API キーの長さの上限（今の形は 10 + 12 + 1 + 64 = 87 文字）。
const maxAPIKeyLen = 512

func checkAPIKey(k string) error {
	if len(k) > maxAPIKeyLen || strings.ContainsAny(k, " \t\r\n") || textutil.HasControl(k) {
		return errValidation(map[string]string{"result.api_key": "API キーの形が正しくありません"})
	}
	return nil
}

// CompleteJob はジョブを成功にする。provision、reconfigure、restart は running に、destroy は deleted にする。
// 同じ lease_id で成功済みのジョブを重ねて complete しても成功とする（送り直しのため）。
func (s *Service) CompleteJob(ctx context.Context, jobID string, rep JobReport, res CompleteResult) error {
	if err := rep.check(); err != nil {
		return err
	}
	version := textutil.Truncate(strings.TrimSpace(res.HeadscaleVersion), 64)
	image := textutil.Truncate(strings.TrimSpace(res.HeadscaleImage), 255)
	apiKey := strings.TrimSpace(res.APIKey)
	if err := checkAPIKey(apiKey); err != nil {
		return err
	}
	mailed := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		mailed = false
		j, err := s.lockJob(ctx, tx, jobID, rep)
		if err != nil {
			return err
		}
		if j.status == "succeeded" {
			return nil
		}
		if j.status != "running" {
			return errJobNotRunning(j.status)
		}
		now := s.Now()
		// 成功済みの送り直しを見分けられるよう、lease_id は残す
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'succeeded', locked_until = NULL, error = NULL, finished_at = ?, updated_at = ?
			WHERE id = ?`, now, now, j.id); err != nil {
			return err
		}
		in, err := s.getInstance(ctx, tx, j.instanceID, true)
		if err != nil {
			return err
		}
		detail := map[string]any{"job_id": j.id, "job_type": j.typ, "attempts": j.attempts}
		if version != "" {
			detail["headscale_version"] = version
		}
		if image != "" {
			detail["headscale_image"] = image
		}
		// 運営用の API キー（destroy の結果に付いていても使わない）。値は履歴にもログにも残さず、接頭辞だけを残す。
		// provisioner は reconfigure のたびに有効なキーを返す（前と同じ値か、作り直した値）。同じなら書き換えず、
		// 履歴にも残さない（キーが変わったときだけ api_key_stored を記録する）
		storeKey := apiKey != "" && j.typ != state.JobDestroy
		if storeKey {
			same, err := s.sameAPIKey(ctx, tx, in.ID, apiKey)
			if err != nil {
				return err
			}
			storeKey = !same
		}
		prefix := apiKeyPrefixOf(apiKey)
		if storeKey {
			detail["api_key_stored"] = true
			detail["api_key_prefix"] = prefix
		}
		if err := s.apply(ctx, tx, in, state.SucceededEvent(j.typ), systemActor(rep.WorkerID), "job_succeeded", detail, func(in *Instance) {
			in.LastError = nil
			if version != "" {
				in.HeadscaleVersion = &version
			}
			if image != "" {
				in.HeadscaleImage = &image
			}
			if j.typ == state.JobReconfigure {
				in.PreviousSettings = nil
				in.LastRollbackAt = nil
			}
			// 有効期限は最初の構築の完了から数える（再試行で構築し直しても延ばさない）
			if j.typ == state.JobProvision && in.ExpiresAt == nil {
				in.ExpiresAt = &Timestamp{now.Add(time.Duration(s.cfg.InstanceTTLDays) * day)}
				in.ExpiryNoticeStage = 0
			}
		}); err != nil {
			return err
		}
		if j.typ == state.JobReconfigure {
			if _, err := tx.ExecContext(ctx, "UPDATE instances SET previous_oidc_client_secret_enc = NULL WHERE id = ?", in.ID); err != nil {
				return err
			}
		}
		if storeKey {
			enc, err := s.box.Seal([]byte(apiKey), apiKeyAAD(in.ID))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE instances SET api_key_enc = ?, api_key_prefix = ? WHERE id = ?",
				enc, nullStr(&prefix), in.ID); err != nil {
				return err
			}
		}
		if j.typ != state.JobDestroy {
			return nil
		}
		expired := in.DeleteReason != nil && *in.DeleteReason == DeleteReasonExpired
		if err := s.insertEvent(ctx, tx, in.ID, systemActor(rep.WorkerID), "deleted",
			map[string]any{"job_id": j.id, "expired": expired}); err != nil {
			return err
		}
		// 消したテナントの API キーは使えないので、DB からも消す
		if _, err := tx.ExecContext(ctx, `UPDATE instances SET api_key_enc = NULL WHERE id = ?`, in.ID); err != nil {
			return err
		}
		mailed = true
		tpl := tplInstanceDeleted
		if expired {
			tpl = tplInstanceExpired
		}
		return s.enqueueMail(ctx, tx, outbox.Message{
			Template: tpl, To: in.OwnerEmail, IdempotencyKey: mailKey(in.ID, tpl),
			Data: map[string]any{"name": in.OwnerName, "headscale_id": in.HeadscaleID},
		})
	})
	if err == nil && mailed {
		s.kickMail()
	}
	return err
}

// sameAPIKey は、保存してある運営用の API キーが key と同じかどうか。保存が無い、または開けない（壊れている）なら偽で、
// 呼び出し側は上書きする。
func (s *Service) sameAPIKey(ctx context.Context, tx *sql.Tx, instanceID, key string) (bool, error) {
	var enc []byte
	if err := tx.QueryRowContext(ctx, "SELECT api_key_enc FROM instances WHERE id = ?", instanceID).Scan(&enc); err != nil {
		return false, err
	}
	if len(enc) == 0 {
		return false, nil
	}
	cur, err := s.box.Open(enc, apiKeyAAD(instanceID))
	if err != nil {
		s.log.WarnContext(ctx, "保存してある API キーを開けないため、受け取ったキーで上書きします", "instance_id", instanceID)
		return false, nil
	}
	return subtle.ConstantTimeCompare(cur, []byte(key)) == 1, nil
}

// FailInput は fail の本文。
type FailInput struct {
	Error      string
	Retryable  bool
	RolledBack bool // reconfigure で、provisioner が元の構成に戻せた
}

// FailJob はジョブの失敗を記録する。
//   - reconfigure で rolled_back が真なら、再試行せずに settings とクライアントシークレットを変更前に戻し、インスタンスを running に戻す
//   - retryable が真で試行回数が上限未満なら、間隔を空けて queued に戻す
//   - それ以外はジョブとインスタンスを failed にして last_error を残す
func (s *Service) FailJob(ctx context.Context, jobID string, rep JobReport, f FailInput) error {
	if err := rep.check(); err != nil {
		return err
	}
	msg := textutil.Truncate(strings.TrimSpace(f.Error), maxErrorLen)
	if msg == "" {
		msg = "（エラーの内容が送られませんでした）"
	}
	actor := systemActor(rep.WorkerID)
	return s.inTx(ctx, func(tx *sql.Tx) error {
		j, err := s.lockJob(ctx, tx, jobID, rep)
		if err != nil {
			return err
		}
		if j.status != "running" {
			return errJobNotRunning(j.status)
		}
		now := s.Now()
		rolledBack := f.RolledBack && j.typ == state.JobReconfigure
		willRetry := !rolledBack && f.Retryable && j.attempts < s.cfg.MaxAttempts
		detail := map[string]any{"job_id": j.id, "job_type": j.typ, "attempts": j.attempts, "error": msg,
			"retryable": f.Retryable, "will_retry": willRetry, "rolled_back": rolledBack}
		if willRetry {
			runAfter := now.Add(retryBackoff(j.attempts))
			detail["run_after"] = runAfter.Format(time.RFC3339)
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'queued', worker_id = NULL, lease_id = NULL, locked_until = NULL,
				run_after = ?, error = ?, updated_at = ? WHERE id = ?`, runAfter, msg, now, j.id); err != nil {
				return err
			}
			return s.insertEvent(ctx, tx, j.instanceID, actor, "job_failed", detail)
		}
		if err := s.failJobRow(ctx, tx, j.id, msg, now); err != nil {
			return err
		}
		in, err := s.getInstance(ctx, tx, j.instanceID, true)
		if err != nil {
			return err
		}
		if rolledBack {
			hadPrevious := in.PreviousSettings != nil
			restored := in.Settings
			if hadPrevious {
				restored = *in.PreviousSettings
			}
			restoredSections := settings.ChangedSections(restored, in.Settings)
			if restoredSections == nil {
				restoredSections = []string{}
			}
			detail["restored_sections"] = restoredSections
			if err := s.apply(ctx, tx, in, state.ReconfigureRolledBack, actor, "reconfigure_rolled_back", detail, func(in *Instance) {
				in.Settings = restored
				in.PreviousSettings = nil
				in.LastError = &msg
				in.LastRollbackAt = &Timestamp{now}
			}); err != nil {
				return err
			}
			if !hadPrevious {
				return nil
			}
			_, err := tx.ExecContext(ctx, `UPDATE instances SET oidc_client_secret_enc = previous_oidc_client_secret_enc,
				previous_oidc_client_secret_enc = NULL WHERE id = ?`, in.ID)
			return err
		}
		return s.apply(ctx, tx, in, state.FailedEvent(j.typ), actor, "job_failed", detail, func(in *Instance) {
			in.LastError = &msg
			in.LastFailedJobID = &j.id
		})
	})
}

// ReleaseJob は実行中のジョブを返す（ワーカーの正常停止）。queued に戻して attempts を 1 戻す。インスタンスの状態は変えない。
func (s *Service) ReleaseJob(ctx context.Context, jobID string, rep JobReport) error {
	if err := rep.check(); err != nil {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		j, err := s.lockJob(ctx, tx, jobID, rep)
		if err != nil {
			return err
		}
		if j.status != "running" {
			return errJobNotRunning(j.status)
		}
		now := s.Now()
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'queued', worker_id = NULL, lease_id = NULL, locked_until = NULL,
			attempts = GREATEST(attempts - 1, 0), run_after = ?, updated_at = ? WHERE id = ?`, now, now, j.id); err != nil {
			return err
		}
		return s.insertEvent(ctx, tx, j.instanceID, systemActor(rep.WorkerID), "job_released",
			map[string]any{"job_id": j.id, "job_type": j.typ, "attempts": max(j.attempts-1, 0)})
	})
}

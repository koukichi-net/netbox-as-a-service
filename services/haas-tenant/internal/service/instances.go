package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/headscaleid"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/outbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/settings"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
)

const (
	maxNoteLen   = 2000 // 文字
	maxReasonLen = 2000 // 文字
	maxErrorLen  = 4000 // バイト
	maxIDLen     = 64   // owner_id・actor_id・worker_id（列の幅と同じ）

	DefaultEventsLimit = 100
	MaxEventsLimit     = 500
)

// Availability は headscale_id が使えるかを返す。使えないときは理由（invalid_format / reserved / taken）。
func (s *Service) Availability(ctx context.Context, raw string) (bool, string, error) {
	id := headscaleid.Normalize(raw)
	if r := headscaleid.Check(id); r != "" {
		return false, r, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM instances WHERE active_headscale_id = ?", id).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return true, "", nil
	case err != nil:
		return false, "", err
	}
	return false, headscaleid.ReasonTaken, nil
}

func reasonMessage(r string) string {
	switch r {
	case headscaleid.ReasonInvalidFormat:
		return "小文字の英数字とハイフンで 3〜30 文字にしてください（先頭と末尾は英数字、ハイフンの連続は不可）"
	case headscaleid.ReasonReserved:
		return "この名前は予約されているため使えません"
	}
	return r
}

func validEmail(e string) bool {
	if len(e) > 254 || strings.ContainsAny(e, " \t\r\n") {
		return false
	}
	local, domain, ok := strings.Cut(e, "@")
	return ok && local != "" && domain != "" && !strings.Contains(domain, "@")
}

type CreateInput struct {
	OwnerID     string `json:"owner_id"`
	OwnerEmail  string `json:"owner_email"`
	OwnerName   string `json:"owner_name"`
	HeadscaleID string `json:"headscale_id"`
	Note        string `json:"note"`
	// Settings は省略できる（省くとすべて既定値）。oidc.client_secret を入れてよい
	Settings json.RawMessage `json:"settings"`
}

func (s *Service) CreateInstance(ctx context.Context, in CreateInput) (*Instance, error) {
	fields := map[string]string{}
	in.OwnerID = strings.TrimSpace(in.OwnerID)
	in.OwnerEmail = strings.ToLower(strings.TrimSpace(in.OwnerEmail))
	in.OwnerName = strings.TrimSpace(in.OwnerName)
	in.HeadscaleID = headscaleid.Normalize(in.HeadscaleID)
	if in.OwnerID == "" || len(in.OwnerID) > maxIDLen {
		fields["owner_id"] = "必須です（64 文字以内）"
	}
	if !validEmail(in.OwnerEmail) {
		fields["owner_email"] = "メールアドレスの形式が正しくありません"
	}
	if utf8.RuneCountInString(in.OwnerName) > 200 {
		fields["owner_name"] = "200 文字以内にしてください"
	}
	idOK := true
	if r := headscaleid.Check(in.HeadscaleID); r != "" {
		fields["headscale_id"] = reasonMessage(r)
		idOK = false
	}
	if utf8.RuneCountInString(in.Note) > maxNoteLen {
		fields["note"] = "2000 文字以内にしてください"
	}
	// headscale_id が正しいときだけ設定を検査する（base_domain の既定値と比較に ID を使うため）
	var st settings.Settings
	var secret *string
	if idOK {
		var serr map[string]string
		st, secret, serr = s.parseSettings(in.Settings, in.HeadscaleID, false)
		for k, v := range serr {
			fields[k] = v
		}
	}
	if len(fields) > 0 {
		return nil, errValidation(fields)
	}
	settingsJSON, err := encodeSettings(st)
	if err != nil {
		return nil, err
	}

	var inst *Instance
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// 利用者ごとの行を排他ロックして、上限の検査と登録を直列化する
		if _, err := tx.ExecContext(ctx, "INSERT INTO owner_locks (owner_id) VALUES (?) ON DUPLICATE KEY UPDATE owner_id = owner_id", in.OwnerID); err != nil {
			return err
		}
		if s.cfg.MaxInstancesPerUser > 0 {
			cond, args := statusIn("status", state.QuotaStatuses())
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM instances WHERE owner_id = ? AND "+cond,
				append([]any{in.OwnerID}, args...)...).Scan(&n); err != nil {
				return err
			}
			if n >= s.cfg.MaxInstancesPerUser {
				return &Error{Status: http.StatusConflict, Code: "quota_exceeded", Message: "持てるインスタンスの上限に達しています"}
			}
		}
		now := s.Now()
		id := s.ids.New(now)
		var secretEnc any
		if secret != nil {
			b, err := s.box.Seal([]byte(*secret), secretAAD(id))
			if err != nil {
				return err
			}
			secretEnc = b
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO instances (id, headscale_id, owner_id, owner_email, owner_name, status, settings,
			oidc_client_secret_enc, note, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)`,
			id, in.HeadscaleID, in.OwnerID, in.OwnerEmail, in.OwnerName, settingsJSON, secretEnc, in.Note, now, now)
		if isDuplicate(err, "uq_instances_active_headscale_id") {
			return &Error{Status: http.StatusConflict, Code: "headscale_id_taken", Message: "この headscale_id はすでに使われています",
				Fields: map[string]string{"headscale_id": "すでに使われています"}}
		}
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, id, Actor{ID: in.OwnerID, Role: RoleUser}, "requested", map[string]any{
			"headscale_id": in.HeadscaleID, "note": in.Note, "oidc_enabled": st.OIDC.Enabled,
		}); err != nil {
			return err
		}
		if err := s.enqueueMail(ctx, tx, outbox.Message{
			Template: tplRequestReceived, To: in.OwnerEmail, IdempotencyKey: mailKey(id, tplRequestReceived),
			Data: map[string]any{"name": in.OwnerName, "headscale_id": in.HeadscaleID, "fqdn": s.FQDN(in.HeadscaleID)},
		}); err != nil {
			return err
		}
		if s.cfg.AdminNotifyEmail != "" {
			adminURL := ""
			if s.cfg.AdminPortalURL != "" {
				adminURL = s.cfg.AdminPortalURL + AdminInstancePath + id
			}
			if err := s.enqueueMail(ctx, tx, outbox.Message{
				Template: tplAdminNewRequest, To: s.cfg.AdminNotifyEmail, IdempotencyKey: mailKey(id, tplAdminNewRequest),
				Data: map[string]any{"headscale_id": in.HeadscaleID, "requester_email": in.OwnerEmail, "admin_url": adminURL},
			}); err != nil {
				return err
			}
		}
		inst, err = s.getInstance(ctx, tx, id, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.kickMail()
	return inst, nil
}

// 一覧の並び順
const (
	SortCreatedDesc = "created_at_desc" // 既定
	SortCreatedAsc  = "created_at_asc"
)

type ListFilter struct {
	OwnerID  string
	Statuses []state.Status
	Q        string
	Sort     string // SortCreatedDesc か SortCreatedAsc（空は既定）
	Page     int
	PerPage  int
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (s *Service) ListInstances(ctx context.Context, f ListFilter) ([]*Instance, int, error) {
	var where []string
	var args []any
	if f.OwnerID != "" {
		where = append(where, "owner_id = ?")
		args = append(args, f.OwnerID)
	}
	if len(f.Statuses) > 0 {
		ph := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			ph[i] = "?"
			args = append(args, st)
		}
		where = append(where, "status IN ("+strings.Join(ph, ",")+")")
	} else {
		where = append(where, "status <> 'deleted'")
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		like := "%" + escapeLike(q) + "%"
		where = append(where, "(headscale_id LIKE ? OR owner_email LIKE ? OR owner_name LIKE ?)")
		args = append(args, like, like, like)
	}
	cond := " WHERE " + strings.Join(where, " AND ")

	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM instances"+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := " ORDER BY created_at DESC, id DESC"
	if f.Sort == SortCreatedAsc {
		order = " ORDER BY created_at, id"
	}
	rows, err := s.db.QueryContext(ctx, selectInstance(false)+" FROM instances"+cond+order+" LIMIT ? OFFSET ?",
		append(args, f.PerPage, (f.Page-1)*f.PerPage)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []*Instance{}
	for rows.Next() {
		in, err := s.scanInstance(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, in)
	}
	return items, total, rows.Err()
}

func (s *Service) GetInstance(ctx context.Context, id string) (*Instance, error) {
	return s.getInstance(ctx, s.db, id, false)
}

// ListEvents は新しいものから limit 件の履歴を、古い順に並べて返す。
func (s *Service) ListEvents(ctx context.Context, id string, limit int) ([]Event, error) {
	if limit <= 0 || limit > MaxEventsLimit {
		limit = DefaultEventsLimit
	}
	if _, err := s.getInstance(ctx, s.db, id, false); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, instance_id, actor_id, actor_role, type, detail, created_at
		FROM instance_events WHERE instance_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var e Event
		var actorID sql.NullString
		var detail []byte
		var created sql.NullTime
		if err := rows.Scan(&e.ID, &e.InstanceID, &actorID, &e.ActorRole, &e.Type, &detail, &created); err != nil {
			return nil, err
		}
		e.ActorID = strPtr(actorID)
		if len(detail) > 0 {
			e.Detail = json.RawMessage(detail)
		} else {
			e.Detail = json.RawMessage("{}")
		}
		e.CreatedAt = ts(created.Time)
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(items)
	return items, nil
}

func checkActorID(a *Actor) error {
	a.ID = strings.TrimSpace(a.ID)
	if a.ID == "" || len(a.ID) > maxIDLen {
		return errValidation(map[string]string{"actor_id": "必須です（64 文字以内）"})
	}
	return nil
}

// adminActor は管理者の操作（承認・却下・再試行）の操作者を確かめる。役割を省いたときは admin とする。
func adminActor(a *Actor) error {
	if err := checkActorID(a); err != nil {
		return err
	}
	if a.Role == "" {
		a.Role = RoleAdmin
	}
	if a.Role != RoleAdmin {
		return errForbidden("この操作は管理者だけができます")
	}
	return nil
}

// checkWriteActor は利用者も行える書き込みの操作（設定の変更・修復・削除）と control の操作者を確かめる。
// actor_id と actor_role は必須で、役割は推測しない。user のときは所有者本人でなければならない。
// 読み出しの規則（checkReadActor）とは、admin のトークンでも役割を省けない点が違う。
func checkWriteActor(a *Actor, ownerID string) error {
	if err := checkActorID(a); err != nil {
		return err
	}
	if a.Role != RoleUser && a.Role != RoleAdmin {
		return errValidation(map[string]string{"actor_role": "user か admin を指定してください"})
	}
	if a.Role == RoleUser && a.ID != ownerID {
		return errForbidden("所有者ではないため操作できません")
	}
	return nil
}

// mutateInstance はインスタンスを行ロックして fn を実行し、最新の値を返す。
func (s *Service) mutateInstance(ctx context.Context, id string, fn func(tx *sql.Tx, in *Instance) error) (*Instance, error) {
	var out *Instance
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		in, err := s.getInstance(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if err := fn(tx, in); err != nil {
			return err
		}
		out, err = s.getInstance(ctx, tx, id, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.kickMail()
	return out, nil
}

func (s *Service) Approve(ctx context.Context, id string, actor Actor) (*Instance, error) {
	if err := adminActor(&actor); err != nil {
		return nil, err
	}
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if in.Status == state.Pending {
			if err := s.checkCapacity(ctx, tx); err != nil {
				return err
			}
		}
		return s.apply(ctx, tx, in, state.Approve, actor, "approved", nil, func(in *Instance) {
			in.ApprovedBy = &actor.ID
		})
	})
}

func (s *Service) Reject(ctx context.Context, id string, actor Actor, reason string) (*Instance, error) {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > maxReasonLen {
		return nil, errValidation(map[string]string{"reason": "2000 文字以内にしてください"})
	}
	if err := adminActor(&actor); err != nil {
		return nil, err
	}
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if err := s.apply(ctx, tx, in, state.Reject, actor, "rejected", map[string]any{"reason": reason}, func(in *Instance) {
			in.RejectReason = &reason
		}); err != nil {
			return err
		}
		return s.enqueueMail(ctx, tx, outbox.Message{
			Template: tplRequestRejected, To: in.OwnerEmail, IdempotencyKey: mailKey(in.ID, tplRequestRejected),
			Data: map[string]any{"name": in.OwnerName, "headscale_id": in.HeadscaleID, "reason": reason},
		})
	})
}

// checkCapacity は全体の上限（MAX_TOTAL_INSTANCES）に達していないかを確かめる。
// 上限の行を排他ロックして、同時の承認でも上限を超えないようにする（インスタンスの行のあとに取る）。
func (s *Service) checkCapacity(ctx context.Context, tx *sql.Tx) error {
	if s.cfg.MaxTotalInstances <= 0 {
		return nil
	}
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM global_locks WHERE name = 'capacity' FOR UPDATE").Scan(&name); err != nil {
		return err
	}
	used, err := s.capacityUsed(ctx, tx)
	if err != nil {
		return err
	}
	if used >= s.cfg.MaxTotalInstances {
		return &Error{Status: http.StatusConflict, Code: "capacity_exceeded", Message: "サービス全体のインスタンス数が上限に達しています"}
	}
	return nil
}

func (s *Service) capacityUsed(ctx context.Context, q queryer) (int, error) {
	cond, args := statusIn("status", state.CapacityStatuses())
	var n int
	err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM instances WHERE "+cond, args...).Scan(&n)
	return n, err
}

// Retry は failed のインスタンスについて、最後に失敗したジョブ（last_failed_job_id）と同じ種類のジョブを積み直す。
// provision → provisioning、reconfigure → updating、destroy → deleting に戻る。
func (s *Service) Retry(ctx context.Context, id string, actor Actor) (*Instance, error) {
	if err := adminActor(&actor); err != nil {
		return nil, err
	}
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if in.Status != state.Failed {
			return errInvalidState("状態が "+string(in.Status)+" のため、再試行できません", nil)
		}
		if in.LastFailedJobID == nil {
			return errInvalidState("失敗したジョブの記録がないため、再試行できません", nil)
		}
		var last string
		err := tx.QueryRowContext(ctx, "SELECT type FROM jobs WHERE id = ?", *in.LastFailedJobID).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return errInvalidState("失敗したジョブの記録がないため、再試行できません", nil)
		}
		if err != nil {
			return err
		}
		jt := state.JobType(last)
		return s.apply(ctx, tx, in, state.RetryEvent(jt), actor, "retried",
			map[string]any{"failed_job_id": *in.LastFailedJobID, "failed_job_type": jt},
			func(in *Instance) { in.LastError = nil; in.LastFailedJobID = nil })
	})
}

// Delete は pending / rejected ならその場で deleted に、running / failed なら deleting にして destroy を積む。
func (s *Service) Delete(ctx context.Context, id string, actor Actor) (*Instance, error) {
	return s.mutateInstance(ctx, id, func(tx *sql.Tx, in *Instance) error {
		if err := checkWriteActor(&actor, in.OwnerID); err != nil {
			return err
		}
		evType := "delete_requested"
		reason := actor.Role // user か admin（checkWriteActor で検査済み）
		if to, err := state.Next(in.Status, state.Delete); err == nil && to == state.Deleted {
			evType = "deleted"
			reason = DeleteReasonWithdrawn
		}
		// 削除の理由は、そのときの操作者のものに書き換える（期限切れの削除が失敗したあとで消し直した場合も）
		return s.apply(ctx, tx, in, state.Delete, actor, evType, map[string]any{"reason": reason},
			func(in *Instance) { in.DeleteReason = &reason })
	})
}

type Capacity struct {
	Max  int `json:"max"` // 0 は無制限
	Used int `json:"used"`
}

type Queue struct {
	Waiting int `json:"waiting"` // queued のジョブ（run_after が先のものも含む）
	Running int `json:"running"` // running でロックが生きているジョブ
}

type Stats struct {
	ByStatus map[state.Status]int `json:"by_status"`
	Capacity Capacity             `json:"capacity"`
	Queue    Queue                `json:"queue"`
}

func (s *Service) Stats(ctx context.Context) (*Stats, error) {
	out := &Stats{ByStatus: map[state.Status]int{}, Capacity: Capacity{Max: s.cfg.MaxTotalInstances}}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(status = 'queued'), 0),
		COALESCE(SUM(status = 'running' AND locked_until >= ?), 0) FROM jobs WHERE status IN ('queued','running')`,
		s.Now()).Scan(&out.Queue.Waiting, &out.Queue.Running); err != nil {
		return nil, err
	}
	for _, st := range state.All {
		out.ByStatus[st] = 0
	}
	rows, err := s.db.QueryContext(ctx, "SELECT status, COUNT(*) FROM instances GROUP BY status")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st state.Status
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out.ByStatus[st] = n
		if state.UsesCapacity(st) {
			out.Capacity.Used += n
		}
	}
	return out, rows.Err()
}

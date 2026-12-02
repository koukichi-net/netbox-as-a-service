// Package service は tenant サービスの業務処理（申請、承認、状態、ジョブ）を実装する。
// 状態は必ず state.Next を通して変え、行ロックを取ったトランザクションの中で書き換える。
package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/tenant/internal/catalog"
	"github.com/koukichi-net/netbox-as-a-service/services/tenant/internal/outbox"
	"github.com/koukichi-net/netbox-as-a-service/services/tenant/internal/state"
	"github.com/koukichi-net/netbox-as-a-service/services/tenant/internal/telemetry"
)

type Config struct {
	BaseDomain          string
	PublicScheme        string
	PublicPort          string
	MaxInstancesPerUser int // 0 は上限なし
	MaxTotalInstances   int // 0 は上限なし（承認のときに検査する）
	MaxRunningJobs      int // 同時に running にできるジョブの数（既定 1）
	InstanceTTLDays     int // 有効期限（最初の構築の完了から。既定 60）
	ExtendDays          int // 1 回の延長で延びる日数（既定 30）
	ExtendWindowDays    int // 所有者が延長できるのは残りがこの日数以下のとき（既定 10）
	UserPortalURL       string
	AdminNotifyEmail    string
	AdminPortalURL      string
	MailEnabled         bool          // NOTIFIER_URL があるときだけ依頼を積む
	LockDuration        time.Duration // ジョブのロック期間（既定 2 分）
	MaxAttempts         int           // retryable な失敗を queued に戻す上限（既定 3）
	JobLogRetentionDays int           // ジョブが終わってからログを残す日数（既定 30）
	// RestartCooldown は、利用者の再起動を同じインスタンスで受け付ける最短の間隔（前の restart のジョブを積んでから。0 なら制限しない。管理者には掛けない）
	RestartCooldown time.Duration
}

// Kicker はコミット後にメール依頼の送信を促す相手（outbox.Dispatcher）。
type Kicker interface{ Kick() }

type Service struct {
	db   *sql.DB
	cat  *catalog.Catalog
	cfg  Config
	now  func() time.Time
	ids  *idGen
	kick Kicker
	log  *slog.Logger

	purge jobLogPurge // ジョブのログの片付けの進み
}

type Option func(*Service)

// WithClock は時刻の取得元を差し替える（試験でロック期限を進めるため）。
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

func WithKicker(k Kicker) Option { return func(s *Service) { s.kick = k } }

func WithLogger(l *slog.Logger) Option { return func(s *Service) { s.log = l } }

func New(db *sql.DB, cat *catalog.Catalog, cfg Config, opts ...Option) *Service {
	if cfg.LockDuration == 0 {
		cfg.LockDuration = 2 * time.Minute
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.MaxRunningJobs <= 0 {
		cfg.MaxRunningJobs = 1
	}
	if cfg.InstanceTTLDays <= 0 {
		cfg.InstanceTTLDays = 60
	}
	if cfg.ExtendDays <= 0 {
		cfg.ExtendDays = 30
	}
	if cfg.ExtendWindowDays <= 0 {
		cfg.ExtendWindowDays = 10
	}
	if cfg.PublicScheme == "" {
		cfg.PublicScheme = "https"
	}
	if cfg.JobLogRetentionDays <= 0 {
		cfg.JobLogRetentionDays = DefaultJobLogRetentionDays
	}
	s := &Service{db: db, cat: cat, cfg: cfg, now: time.Now, ids: newIDGen(), log: slog.Default()}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Now は DB の精度（マイクロ秒）にそろえた UTC の現在時刻。
func (s *Service) Now() time.Time { return s.now().UTC().Truncate(time.Microsecond) }

func (s *Service) Catalog() *catalog.Catalog { return s.cat }

func (s *Service) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// FQDN と URL（PUBLIC_SCHEME://fqdn[:PUBLIC_PORT]。既定のポートなら付けない）
func (s *Service) FQDN(netboxID string) string { return netboxID + "." + s.cfg.BaseDomain }

func (s *Service) URL(netboxID string) string {
	host := s.FQDN(netboxID)
	p := s.cfg.PublicPort
	if p != "" && !(s.cfg.PublicScheme == "http" && p == "80") && !(s.cfg.PublicScheme == "https" && p == "443") {
		host += ":" + p
	}
	return (&url.URL{Scheme: s.cfg.PublicScheme, Host: host}).String()
}

// MCPPath はテナントの NetBox MCP サーバーの公開パス（provisioner が Traefik に書く経路と同じ）。
const MCPPath = "/mcp"

// MCPURL はテナントの NetBox MCP サーバーの公開 URL。
func (s *Service) MCPURL(netboxID string) string { return s.URL(netboxID) + MCPPath }

// statusIn は状態の一覧を SQL の IN 句（"status IN (?,?)"）と引数にする。
func statusIn(col string, sts []state.Status) (string, []any) {
	ph := make([]string, len(sts))
	args := make([]any, len(sts))
	for i, st := range sts {
		ph[i] = "?"
		args[i] = st
	}
	return col + " IN (" + strings.Join(ph, ",") + ")", args
}

// ---- トランザクション ----

func isRetryableTxError(err error) bool {
	var me *mysql.MySQLError
	// 1213: デッドロック、1205: ロック待ちの時間切れ
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205)
}

func isDuplicate(err error, keyName string) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062 && strings.Contains(me.Message, keyName)
}

// inTx は fn をトランザクションで実行する。デッドロックなら数回やり直すので、fn は外部に副作用を持たないこと。
func (s *Service) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	var err error
	for attempt := range 5 {
		err = s.tryTx(ctx, fn)
		if !isRetryableTxError(err) {
			return err
		}
		s.log.WarnContext(ctx, "トランザクションをやり直します", "attempt", attempt+1, "err", err)
		// やり直す前の待ちを span にする（デッドロックとロック待ちの時間切れのときだけ通る）
		_, span := telemetry.StartSpan(ctx, "tx.retry_wait", attribute.Int("tx.attempt", attempt+1))
		select {
		case <-ctx.Done():
			telemetry.End(span, ctx.Err())
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
		}
		span.End()
	}
	return err
}

func (s *Service) tryTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---- 読み書きの部品 ----

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

const instanceCols = `id, netbox_id, owner_id, owner_email, owner_name, status, plugins, previous_plugins, mcp_enabled, previous_mcp_enabled, note,
	reject_reason, netbox_version, netbox_image, last_error, last_failed_job_id, approved_by, created_at, updated_at, deleted_at,
	expires_at, expiry_notice_stage, delete_reason, last_rollback_at, `

// queuePositionCol は、インスタンスに queued のジョブがあるとき、claim と同じ順（created_at, id）で
// 自分を含めて前に並んでいる queued のジョブの数（先頭が 1）。run_after が先のジョブも数える。なければ NULL。
const queuePositionCol = `(SELECT (SELECT COUNT(*) FROM jobs q WHERE q.status = 'queued'
		AND (q.created_at < j.created_at OR (q.created_at = j.created_at AND q.id <= j.id)))
	FROM jobs j WHERE j.instance_id = instances.id AND j.status = 'queued' ORDER BY j.created_at, j.id LIMIT 1)`

// failedJobTypeCol は、最後に失敗したジョブの種類（API では failed のときだけ出す）。
const failedJobTypeCol = `(SELECT fj.type FROM jobs fj WHERE fj.id = instances.last_failed_job_id)`

// activeJobTypeCol は、インスタンスの終わっていないジョブ（queued か running）の種類。ふつうは 1 件だけだが、
// 複数あれば running のものを、無ければ claim と同じ順（created_at, id）で先頭の queued のものを選ぶ。無ければ NULL。
// 一覧でも行ごとに別の問い合わせを投げず、同じ SELECT の中で引く（同じ文の中なので、status と同じ時点の読みになる）。
const activeJobTypeCol = `(SELECT aj.type FROM jobs aj WHERE aj.instance_id = instances.id AND aj.status IN ('queued','running')
	ORDER BY aj.status = 'running' DESC, aj.created_at, aj.id LIMIT 1)`

// selectInstance は instances を読む SELECT の列。行ロックを取る読み（forUpdate）では、ほかの表を見る列を計算しない。
func selectInstance(forUpdate bool) string {
	if forUpdate {
		return "SELECT " + instanceCols + "NULL, NULL, NULL"
	}
	return "SELECT " + instanceCols + failedJobTypeCol + ", " + queuePositionCol + ", " + activeJobTypeCol
}

type scanner interface{ Scan(dest ...any) error }

func (s *Service) scanInstance(sc scanner) (*Instance, error) {
	var (
		in                                                  Instance
		plugins, prevPlugins                                []byte
		rejectReason, netboxVersion, netboxImage, lastError sql.NullString
		lastFailedJob, approvedBy                           sql.NullString
		createdAt, updatedAt                                time.Time
		deletedAt                                           sql.NullTime
		queuePos                                            sql.NullInt64
		activeJobType                                       sql.NullString
		failedJobType                                       sql.NullString
		prevMCP                                             sql.NullBool
		expiresAt                                           sql.NullTime
		deleteReason                                        sql.NullString
		lastRollback                                        sql.NullTime
	)
	if err := sc.Scan(&in.ID, &in.NetboxID, &in.OwnerID, &in.OwnerEmail, &in.OwnerName, &in.Status, &plugins, &prevPlugins, &in.MCPEnabled, &prevMCP, &in.Note,
		&rejectReason, &netboxVersion, &netboxImage, &lastError, &lastFailedJob, &approvedBy, &createdAt, &updatedAt, &deletedAt,
		&expiresAt, &in.ExpiryNoticeStage, &deleteReason, &lastRollback, &failedJobType, &queuePos, &activeJobType); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(plugins, &in.Plugins); err != nil {
		return nil, err
	}
	if in.Plugins == nil {
		in.Plugins = []string{}
	}
	if len(prevPlugins) > 0 {
		if err := json.Unmarshal(prevPlugins, &in.PreviousPlugins); err != nil {
			return nil, err
		}
	}
	if prevMCP.Valid {
		v := prevMCP.Bool
		in.PreviousMCPEnabled = &v
	}
	in.RejectReason = strPtr(rejectReason)
	in.NetboxVersion = strPtr(netboxVersion)
	in.NetboxImage = strPtr(netboxImage)
	in.LastError = strPtr(lastError)
	in.LastFailedJobID = strPtr(lastFailedJob)
	if failedJobType.Valid && in.Status == state.Failed {
		jt := state.JobType(failedJobType.String)
		in.FailedJobType = &jt
	}
	if activeJobType.Valid {
		jt := state.JobType(activeJobType.String)
		in.ActiveJobType = &jt
	}
	if queuePos.Valid {
		n := int(queuePos.Int64)
		in.QueuePosition = &n
	}
	in.DeleteReason = strPtr(deleteReason)
	if lastRollback.Valid {
		in.LastRollbackAt = &Timestamp{lastRollback.Time}
	}
	if expiresAt.Valid {
		in.ExpiresAt = &Timestamp{expiresAt.Time}
	}
	s.fillExpiry(&in)
	in.ApprovedBy = strPtr(approvedBy)
	in.CreatedAt = ts(createdAt)
	in.UpdatedAt = ts(updatedAt)
	if deletedAt.Valid {
		in.DeletedAt = tsPtr(&deletedAt.Time)
	}
	in.FQDN = s.FQDN(in.NetboxID)
	in.URL = s.URL(in.NetboxID)
	if in.MCPEnabled {
		u := s.MCPURL(in.NetboxID)
		in.MCPURL = &u
	}
	return &in, nil
}

func tsArg(t *Timestamp) any {
	if t == nil {
		return nil
	}
	return t.Time
}

func strPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *Service) getInstance(ctx context.Context, q queryer, id string, forUpdate bool) (*Instance, error) {
	query := selectInstance(forUpdate) + " FROM instances WHERE id = ?"
	if forUpdate {
		query += " FOR UPDATE"
	}
	in, err := s.scanInstance(q.QueryRowContext(ctx, query, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound("インスタンス")
	}
	return in, err
}

// saveInstance は状態遷移で変わりうる列を書き戻す。
func (s *Service) saveInstance(ctx context.Context, tx *sql.Tx, in *Instance) error {
	plugins, err := json.Marshal(in.Plugins)
	if err != nil {
		return err
	}
	var prevPlugins any
	if in.PreviousPlugins != nil {
		if prevPlugins, err = json.Marshal(in.PreviousPlugins); err != nil {
			return err
		}
	}
	var prevMCP any
	if in.PreviousMCPEnabled != nil {
		prevMCP = *in.PreviousMCPEnabled
	}
	var deletedAt any
	if in.DeletedAt != nil {
		deletedAt = in.DeletedAt.Time
	}
	var expiresAt any
	if in.ExpiresAt != nil {
		expiresAt = in.ExpiresAt.Time
	}
	_, err = tx.ExecContext(ctx, `UPDATE instances SET status = ?, plugins = ?, previous_plugins = ?, mcp_enabled = ?, previous_mcp_enabled = ?, reject_reason = ?,
		netbox_version = ?, netbox_image = ?, last_error = ?, last_failed_job_id = ?, approved_by = ?, updated_at = ?, deleted_at = ?,
		expires_at = ?, expiry_notice_stage = ?, delete_reason = ?, last_rollback_at = ?
		WHERE id = ?`,
		in.Status, plugins, prevPlugins, in.MCPEnabled, prevMCP, nullStr(in.RejectReason), nullStr(in.NetboxVersion), nullStr(in.NetboxImage),
		nullStr(in.LastError), nullStr(in.LastFailedJobID), nullStr(in.ApprovedBy), in.UpdatedAt.Time, deletedAt,
		expiresAt, in.ExpiryNoticeStage, nullStr(in.DeleteReason), tsArg(in.LastRollbackAt), in.ID)
	return err
}

func (s *Service) insertEvent(ctx context.Context, tx *sql.Tx, instanceID string, actor Actor, typ string, detail map[string]any) error {
	var d any
	if detail != nil {
		b, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		d = b
	}
	var actorID any
	if actor.ID != "" {
		actorID = actor.ID
	}
	now := s.Now()
	_, err := tx.ExecContext(ctx, `INSERT INTO instance_events (id, instance_id, actor_id, actor_role, type, detail, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, s.ids.New(now), instanceID, actorID, actor.Role, typ, d, now)
	return err
}

func (s *Service) insertJob(ctx context.Context, tx *sql.Tx, instanceID string, jt state.JobType) (string, error) {
	now := s.Now()
	id := s.ids.New(now)
	_, err := tx.ExecContext(ctx, `INSERT INTO jobs (id, instance_id, type, status, attempts, run_after, created_at, updated_at)
		VALUES (?, ?, ?, 'queued', 0, ?, ?, ?)`, id, instanceID, jt, now, now, now)
	return id, err
}

func (s *Service) enqueueMail(ctx context.Context, tx *sql.Tx, m outbox.Message) error {
	if !s.cfg.MailEnabled || m.To == "" {
		return nil
	}
	return outbox.Enqueue(ctx, tx, s.ids.New(s.Now()), s.Now(), m)
}

func (s *Service) kickMail() {
	if s.kick != nil {
		s.kick.Kick()
	}
}

// apply は状態機械で遷移先を決めてインスタンスを書き換え、必要なジョブと履歴を積む。
// mutate は遷移と同時に変える列（理由やエラーなど）を設定する。
func (s *Service) apply(ctx context.Context, tx *sql.Tx, in *Instance, ev state.Event, actor Actor,
	eventType string, detail map[string]any, mutate func(*Instance)) error {
	from := in.Status
	to, err := state.Next(from, ev)
	if err != nil {
		return errInvalidState("状態が "+string(from)+" のため、この操作はできません", err)
	}
	now := s.Now()
	in.Status = to
	in.UpdatedAt = ts(now)
	if to == state.Deleted {
		in.DeletedAt = &Timestamp{now}
	}
	if mutate != nil {
		mutate(in)
	}
	if err := s.saveInstance(ctx, tx, in); err != nil {
		return err
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["from"] = from
	detail["to"] = to
	if jt := state.JobFor(ev, to); jt != "" {
		jobID, err := s.insertJob(ctx, tx, in.ID, jt)
		if err != nil {
			return err
		}
		detail["job_id"] = jobID
		detail["job_type"] = jt
	}
	return s.insertEvent(ctx, tx, in.ID, actor, eventType, detail)
}

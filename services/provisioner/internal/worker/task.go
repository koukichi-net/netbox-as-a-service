package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/stack"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/telemetry"
)

const AdminUsername = "admin"

// task は 1 件のジョブの実行。手順はどれも冪等にし、途中で失敗しても同じジョブをやり直せるようにする。
type task struct {
	w   *Worker
	job *clients.Job
	id  string
	log *slog.Logger
	rec *joblog.Recorder // ジョブのログ（nil なら記録しない）

	secrets   *stack.Secrets
	admin     *stack.AdminState
	image     *stack.ImageRecord
	subnet    string    // 空ならこの仕組みより前に作ったテナント（網の設定を描かない）
	logsSince time.Time // compose up を始めた時刻（コンテナのログを、これより後から追う）
}

func (t *task) redact(s string) string {
	var vals []string
	if t.secrets != nil {
		vals = append(vals, t.secrets.Values()...)
	}
	if t.admin != nil {
		vals = append(vals, t.admin.Password)
	}
	return newRedactor(vals...)(s)
}

func (t *task) compose(file string) dockercli.Compose {
	return dockercli.Compose{R: t.w.Docker, Project: stack.ProjectName(t.id), File: file}
}

func (t *task) provision(ctx context.Context) (clients.Result, error) {
	inst := t.job.Instance
	if inst.OwnerEmail == "" {
		return clients.Result{}, permanent("instance has no owner_email")
	}
	plugins, err := t.w.resolvePlugins(inst.Plugins)
	if err != nil {
		return clients.Result{}, err
	}

	// 1. 秘密（初回だけ作る）
	if err := t.ensureSecrets(ctx); err != nil {
		return clients.Result{}, err
	}

	// 2〜3. イメージと網のアドレス（どちらも一度決めたら変えない）
	if err := t.ensureImage(ctx); err != nil {
		return clients.Result{}, err
	}
	if err := t.ensureSubnet(ctx); err != nil {
		return clients.Result{}, err
	}

	// 4〜6. compose を描画して起動し、healthy とプラグインを確かめる
	mcp := inst.MCPEnabled
	c, err := t.up(ctx, plugins, mcp)
	if err != nil {
		return clients.Result{}, err
	}

	// 7. 管理者。通知済みなら利用者が名前やパスワードを変えているかもしれないので触らない
	adminResult := ""
	if t.admin.NotifiedAt == nil {
		if adminResult, err = t.ensureAdmin(ctx, c, inst.OwnerEmail); err != nil {
			return clients.Result{}, err
		}
	}

	// 8〜9. Traefik の設定と公開 URL の確認
	if err := t.route(ctx, mcp); err != nil {
		return clients.Result{}, err
	}

	// 10. 初期パスワードの通知（一度だけ）
	switch {
	case NeedNotify(t.admin, adminResult):
		if err := t.notifyReady(ctx); err != nil {
			return clients.Result{}, err
		}
	case t.admin.NotifiedAt == nil:
		t.log.Warn("instance_ready not sent: admin exists with a different password", "admin", adminResult)
	default:
		t.log.Info("instance_ready already sent")
	}
	return t.result(ctx, c), nil
}

// ensureSecrets は秘密と管理者の初期パスワードを読む（なければ作って STATE_DIR に書く）。
// 読み書き（書くときは fsync する）を span（secrets.ensure）にする。属性は作ったかどうか（created）だけで、値は載せない
// （キーに secret を入れない。Collector はキーに secret、token などを含む属性を消す。deploy/otel/config.yaml）。
func (t *task) ensureSecrets(ctx context.Context) (err error) {
	_, span := telemetry.StartSpan(ctx, "secrets.ensure")
	defer func() { telemetry.End(span, err) }()
	sec, created, err := t.w.Store.EnsureSecrets(t.id)
	if err != nil {
		return fmt.Errorf("secrets: %w", err)
	}
	span.SetAttributes(attribute.Bool("created", created))
	t.secrets = sec
	t.rec.AddSecrets(sec.Values()...)
	if created {
		t.log.Info("secrets generated")
	}
	if t.admin, err = t.w.Store.EnsureAdmin(t.id); err != nil {
		return fmt.Errorf("admin state: %w", err)
	}
	t.rec.AddSecrets(t.admin.Password)
	return nil
}

func (t *task) result(ctx context.Context, c dockercli.Compose) clients.Result {
	return clients.Result{NetboxVersion: t.netboxVersion(ctx, c), NetboxImage: t.image.Display()}
}

// notifyReady は instance_ready を依頼し、済んだら初期パスワードを STATE_DIR から消す。
func (t *task) notifyReady(ctx context.Context) (err error) {
	ctx, end := stage(ctx, "notify")
	defer end(&err)
	cfg := t.w.Cfg
	inst := t.job.Instance
	if t.admin.Password == "" {
		return permanent("admin password is not available for notification")
	}
	data := map[string]any{
		"name":           inst.OwnerName,
		"netbox_id":      t.id,
		"url":            cfg.PublicURL(cfg.FQDN(t.id)),
		"admin_username": AdminUsername,
		"admin_password": t.admin.Password,
	}
	// 有効期限の案内は、3 つの値がそろっているときだけ渡す（notifier は無ければその文を出さない）
	if inst.TTLDays != nil && inst.ExtendDays != nil && inst.ExtendWindowDays != nil {
		data["ttl_days"] = *inst.TTLDays
		data["extend_days"] = *inst.ExtendDays
		data["extend_window_days"] = *inst.ExtendWindowDays
	}
	err = t.w.Notifier.Send(ctx, clients.Message{
		Template:       "instance_ready",
		To:             inst.OwnerEmail,
		Data:           data,
		IdempotencyKey: "instance_ready:" + inst.ID,
	})
	if err != nil {
		return fmt.Errorf("notify instance_ready: %w", err)
	}
	now := time.Now().UTC()
	t.admin.NotifiedAt = &now
	t.admin.Password = ""
	if err := t.w.Store.SaveAdmin(t.id, t.admin); err != nil {
		return fmt.Errorf("save admin state: %w", err)
	}
	t.log.Info("instance_ready requested")
	return nil
}

func (t *task) reconfigure(ctx context.Context) (clients.Result, error) {
	exists, err := t.w.Store.Exists(t.id)
	if err != nil {
		return clients.Result{}, err
	}
	if !exists {
		return clients.Result{}, permanent("state for %s not found (not provisioned by this provisioner?)", t.id)
	}
	if t.secrets, err = t.w.Store.LoadSecrets(t.id); err != nil {
		return clients.Result{}, permanent("load secrets: %v", err)
	}
	t.rec.AddSecrets(t.secrets.Values()...)
	// 1. 今の構成（プラグインと MCP サーバーの有無）を控える（巻き戻しに使う）
	prev, err := t.w.Store.ConfigInCompose(t.id)
	if err != nil {
		return clients.Result{}, permanent("read current compose: %v", err)
	}
	if err := t.ensureImage(ctx); err != nil {
		return clients.Result{}, err
	}
	if err := t.ensureSubnet(ctx); err != nil {
		return clients.Result{}, err
	}

	// 2. 新しい構成で起動する。失敗したら控えた構成に戻す
	plugins, err := t.w.resolvePlugins(t.job.Instance.Plugins)
	mcp := t.job.Instance.MCPEnabled
	var c dockercli.Compose
	if err == nil {
		c, err = t.up(ctx, plugins, mcp)
	}
	if err != nil {
		return clients.Result{}, t.rollback(ctx, prev, err)
	}
	// MCP サーバーを外したときは、コンテナを消したあとで経路を外す（そのあいだの /mcp は Traefik の 502）
	if err := t.route(ctx, mcp); err != nil {
		return clients.Result{}, err
	}
	return t.result(ctx, c), nil
}

// rollback は reconfigure の失敗のあと、控えた構成で起動し直す。戻せたら rolledBackError を返す。
// ctx が終わっている（停止、ロックの喪失、期限切れ）ときは何もしない（ほかのワーカーと重ならないようにする）。
// Traefik の設定は、up が成功したあとでしか書き換えないので、巻き戻したときは元の構成のまま残っている。
func (t *task) rollback(ctx context.Context, prev *stack.StackConfig, cause error) (err error) {
	ctx, end := stage(ctx, "rollback")
	defer end(&err)
	if ctx.Err() != nil {
		joblog.Warn(ctx, "ジョブが止められたので、前の構成には戻さない")
		return cause
	}
	desc := fmt.Sprintf("[%s], mcp=%t", strings.Join(prev.Plugins, ","), prev.MCPEnabled)
	t.log.Warn("reconfigure failed; rolling back", "plugins", strings.Join(prev.Plugins, ","), "mcp", prev.MCPEnabled, "error", t.redact(cause.Error()))
	joblog.Warn(ctx, "reconfigure が失敗したので、前の構成（プラグイン "+desc+"）に戻す")
	if _, err := t.up(ctx, prev.Plugins, prev.MCPEnabled); err != nil {
		return errors.Join(cause, fmt.Errorf("rollback to %s also failed: %w", desc, err))
	}
	t.log.Info("rolled back to the previous configuration")
	joblog.Info(ctx, "前の構成に戻した")
	return rolledBackError{fmt.Errorf("%w (rolled back to the previous configuration: %s)", cause, desc)}
}

// restart はインスタンスのコンテナを起動し直す（設定は変えない。restartStack）。対象は netbox、netbox-worker、postgres、
// redis と、保存してある compose に MCP サーバーがあれば mcp（そのテナントのコンテナすべて）。データのボリュームには触れない。
// 起動の確かめ方は provision と同じ（netbox が healthy、ほかが running。mcp があれば healthy）。プラグインの確認、Traefik の
// 設定と公開 URL の確認は行わない（どれも変えないため）。
func (t *task) restart(ctx context.Context) (clients.Result, error) {
	exists, err := t.w.Store.Exists(t.id)
	if err != nil {
		return clients.Result{}, err
	}
	if !exists {
		return clients.Result{}, notFoundOnHost(t.id, "state (secrets)")
	}
	// エラー文で伏せる値（ジョブのログには registerStoredSecrets が登録済み）
	if t.secrets, err = t.w.Store.LoadSecrets(t.id); err != nil {
		return clients.Result{}, permanent("load secrets: %v", err)
	}
	if a, err := t.w.Store.LoadAdmin(t.id); err == nil {
		t.admin = a
	}
	// 対象のサービスは、保存してある compose（今動いている構成）から決める
	cur, err := t.w.Store.ConfigInCompose(t.id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return clients.Result{}, notFoundOnHost(t.id, "compose file")
	case err != nil:
		return clients.Result{}, permanent("read current compose: %v", err)
	}
	services := []string{stack.NetboxService, "netbox-worker", "postgres", "redis"}
	if cur.MCPEnabled {
		services = append(services, stack.MCPService)
	}
	if cur.MCPEnabled != t.job.Instance.MCPEnabled {
		t.log.Warn("mcp_enabled of the job differs from the saved compose; restarting as saved", "saved", cur.MCPEnabled, "job", t.job.Instance.MCPEnabled)
		joblog.Warn(ctx, fmt.Sprintf("保存してある compose の MCP サーバーの有無（%t）が、ジョブの mcp_enabled（%t）と違う。設定は変えずに、今の compose のとおりに起動し直す",
			cur.MCPEnabled, t.job.Instance.MCPEnabled))
	}
	c, err := t.restartStack(ctx, services, func(ctx context.Context, c dockercli.Compose, baseline map[string]int) error {
		return t.waitHealthy(ctx, c, baseline, cur.MCPEnabled)
	})
	if err != nil {
		return clients.Result{}, err
	}
	res := clients.Result{NetboxVersion: t.netboxVersion(ctx, c)}
	if rec, err := t.w.Store.LoadImage(t.id); err == nil {
		res.NetboxImage = rec.Display()
	}
	return res, nil
}

func (t *task) destroy(ctx context.Context) error {
	// Traefik の設定 → コンテナとボリューム → 状態ディレクトリの順に消す。どれもなければ成功とする。
	if err := stack.RemoveTraefik(t.w.Cfg.TraefikDynamicDir, t.id); err != nil {
		return fmt.Errorf("remove traefik config: %w", err)
	}
	file, err := t.w.Store.ComposePath(t.id)
	if err != nil {
		return err
	}
	// ジョブのログでは、コンテナを消すところを段階 down として記録する（span は作らない）
	logCtx, endLog := logStage(ctx, "down")
	dctx, cancel := context.WithTimeout(logCtx, downTimeout)
	downErr := t.compose(file).Down(composeOutput(dctx))
	cancel()
	if downErr != nil {
		t.log.Warn("compose down failed; removing leftovers by label", "error", t.redact(downErr.Error()))
		joblog.Warn(logCtx, "docker compose down が失敗したので、ラベルで残りを消す")
	}
	lctx, cancel := context.WithTimeout(ctx, downTimeout)
	defer cancel()
	if err := dockercli.RemoveLeftovers(lctx, t.w.Docker, stack.ProjectName(t.id)); err != nil {
		err = errors.Join(downErr, fmt.Errorf("remove leftovers: %w", err))
		endLog(err)
		return err
	}
	endLog(nil)
	// 網のアドレスとイメージの記録もここで消える（解放）
	if err := t.w.Store.Remove(t.id); err != nil {
		return fmt.Errorf("remove state: %w", err)
	}
	return nil
}

// ensureImage はテナントで使う NetBox イメージを決める。記録があればそれを使い、無ければ記録する。
func (t *task) ensureImage(ctx context.Context) (err error) {
	ctx, end := stage(ctx, "image")
	defer end(&err)
	rec, err := t.w.Store.LoadImage(t.id)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		if rec, err = t.pickImage(ctx); err != nil {
			return err
		}
		if err := t.w.Store.SaveImage(t.id, rec); err != nil {
			return fmt.Errorf("save image record: %w", err)
		}
		t.log.Info("netbox image recorded", "image", rec.Display(), "id", rec.ID)
	default:
		return permanent("image record: %v", err)
	}
	// 記録したイメージが手元にあること（無ければ、組み直さない限り直らない）
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	if _, err := dockercli.InspectImage(ictx, t.w.Docker, rec.ID); err != nil {
		if errors.Is(err, dockercli.ErrImageNotFound) {
			return permanent("recorded netbox image %s (%s) is not present on this host", rec.Display(), rec.ID)
		}
		return fmt.Errorf("inspect recorded image: %w", err)
	}
	t.image = rec
	return nil
}

// pickImage は記録の無いテナントのイメージを決める。コンテナが残っていればそのイメージ（この仕組みより前に作ったテナント）、
// 無ければ NETBOX_IMAGE を解決したもの。
func (t *task) pickImage(ctx context.Context) (*stack.ImageRecord, error) {
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	ref := t.w.Cfg.NetboxImage
	if file, err := t.w.Store.ComposePath(t.id); err == nil && file != "" {
		if states, err := t.compose(file).PS(ictx); err == nil {
			for _, s := range states {
				if s.Service != "netbox" || s.ID == "" {
					continue
				}
				if cs, err := dockercli.InspectContainers(ictx, t.w.Docker, s.ID); err == nil && len(cs) == 1 && cs[0].Image != "" {
					ref = cs[0].Image
				}
			}
		}
	}
	info, err := dockercli.InspectImage(ictx, t.w.Docker, ref)
	if err != nil {
		if errors.Is(err, dockercli.ErrImageNotFound) {
			return nil, permanent("netbox image %s is not present on this host (run make netbox-image)", ref)
		}
		return nil, fmt.Errorf("inspect netbox image: %w", err)
	}
	return &stack.ImageRecord{ID: info.ID, Tag: immutableTag(info.RepoTags), RecordedAt: time.Now().UTC()}, nil
}

// immutableTag はイメージのタグのうち、付け替えられるもの（current、latest）以外を返す。
var mutableTags = regexp.MustCompile(`:(current|latest)$`)

func immutableTag(tags []string) string {
	sorted := slices.Clone(tags)
	sort.Strings(sorted)
	for _, tag := range sorted {
		if !mutableTags.MatchString(tag) {
			return tag
		}
	}
	return ""
}

// ensureSubnet はテナントの網のアドレスを決める。記録が無く compose ファイルがあるテナントは、網を作り直さないよう割り当てない。
func (t *task) ensureSubnet(ctx context.Context) error {
	if rec, err := t.w.Store.LoadNetwork(t.id); err == nil {
		t.subnet = rec.Subnet
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return permanent("network record: %v", err)
	}
	if file, err := t.w.Store.ComposePath(t.id); err != nil {
		return err
	} else if file != "" {
		t.log.Info("tenant network predates subnet allocation; keeping it as is")
		return nil
	}
	// 割り当て（ほかのジョブとの順番待ちと、全テナントの記録の読み取り）を span にする。初回だけ通る
	_, span := telemetry.StartSpan(ctx, "subnet.allocate")
	subnet, err := t.w.Store.AllocateSubnet(t.id, t.w.Cfg.TenantSubnetPool)
	telemetry.End(span, err)
	if errors.Is(err, stack.ErrPoolExhausted) {
		return permanent("no free /28 left in TENANT_SUBNET_POOL %s", t.w.Cfg.TenantSubnetPool)
	}
	if err != nil {
		return fmt.Errorf("allocate subnet: %w", err)
	}
	t.log.Info("tenant subnet allocated", "subnet", subnet)
	t.subnet = subnet
	return nil
}

// up は compose を描画・保存して起動し、healthy になるのを待ってから、有効なプラグインを確かめる。
func (t *task) up(ctx context.Context, plugins []string, mcp bool) (_ dockercli.Compose, err error) {
	ctx, end := stage(ctx, "up")
	defer end(&err)
	path, err := t.writeCompose(ctx, plugins, mcp)
	if err != nil {
		return dockercli.Compose{}, err
	}
	c := t.compose(path)

	baseline := t.restartCounts(ctx, c)
	t.log.Info("compose up", "plugins", strings.Join(plugins, ","), "mcp", mcp, "image", t.image.Display())
	joblog.Info(ctx, fmt.Sprintf("docker compose up（プラグイン [%s]、mcp=%t、イメージ %s）", strings.Join(plugins, ","), mcp, t.image.Display()))
	t.logsSince = time.Now()
	uctx, cancel := context.WithTimeout(ctx, upTimeout)
	err = c.Up(composeOutput(uctx))
	cancel()
	if err != nil {
		return c, t.withLogs(ctx, c, fmt.Errorf("compose up: %w", err))
	}
	wctx, cancel := context.WithTimeout(ctx, t.w.Cfg.HealthTimeout)
	err = t.waitHealthy(wctx, c, baseline, mcp)
	cancel()
	if err != nil {
		return c, t.withLogs(ctx, c, err)
	}
	if err := t.verifyPlugins(ctx, c, plugins); err != nil {
		return c, err
	}
	return c, nil
}

// writeCompose は compose を描画して（span は compose.render）、env ファイルと一緒に STATE_DIR に書き（span は state.write。
// fsync する）、compose ファイルのパスを返す。
func (t *task) writeCompose(ctx context.Context, plugins []string, mcp bool) (string, error) {
	cfg := t.w.Cfg
	fqdn := cfg.FQDN(t.id)
	_, span := telemetry.StartSpan(ctx, "compose.render", attribute.Int("plugin.count", len(plugins)), attribute.Bool("mcp.enabled", mcp))
	body, err := renderCompose(stack.Params{
		NetboxID:        t.id,
		FQDN:            fqdn,
		PublicURL:       cfg.PublicURL(fqdn),
		Image:           t.image.Ref(),
		EdgeNetwork:     cfg.TenantEdgeNetwork,
		Plugins:         plugins,
		Subnet:          t.subnet,
		Netbox:          cfg.Limits.Netbox,
		Worker:          cfg.Limits.Worker,
		Postgres:        cfg.Limits.Postgres,
		Redis:           cfg.Limits.Redis,
		Tuning:          cfg.Tuning,
		MCPEnabled:      mcp,
		MCP:             cfg.Limits.MCP,
		MCPTrustedProxy: cfg.TraefikTenantEdgeIP,
	})
	telemetry.End(span, err)
	if err != nil {
		return "", permanent("render compose: %v", err)
	}
	envFiles := stack.EnvFiles(t.secrets)
	_, span = telemetry.StartSpan(ctx, "state.write", attribute.Int("file.count", len(envFiles)+1))
	path, err := t.w.Store.WriteStack(t.id, body, envFiles)
	telemetry.End(span, err)
	if err != nil {
		return "", fmt.Errorf("write compose: %w", err)
	}
	return path, nil
}

func renderCompose(p stack.Params) ([]byte, error) {
	data, err := stack.NewComposeData(p)
	if err != nil {
		return nil, err
	}
	return stack.RenderCompose(data)
}

// withLogs はエラー文に、失敗したサービスのログの末尾を付ける（どのサービスか分からなければ netbox）。
func (t *task) withLogs(ctx context.Context, c dockercli.Compose, err error) error {
	if ctx.Err() != nil {
		return err
	}
	service := stack.NetboxService
	var se *serviceError
	if errors.As(err, &se) && se.Service != "" {
		service = se.Service
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logsTimeout)
	defer cancel()
	// ログはこのジョブで作ったか起動し直したコンテナの、up を始めてからのものだけ（普段のログを残さない）
	if !startedSince(lctx, c, service, t.logsSince) {
		joblog.Info(ctx, service+" のコンテナはこのジョブで作り直しも起動し直しもしていないので、ログの末尾は付けない")
		return err
	}
	raw := strings.TrimSpace(c.Logs(lctx, service, 25, t.logsSince))
	if raw == "" {
		return err
	}
	// エラー文には時刻を付けない（これまでの見た目）。ジョブのログには docker の時刻で記録する
	logs, lines := splitTailLogs(raw, c.Project, service, true)
	block := fmt.Sprintf("\n--- %s logs ---\n%s", service, logs)
	recordAttachedLogs(ctx, service, lines, block)
	return fmt.Errorf("%w%s", err, block)
}

// serviceError は、どのサービスが原因で待つのをやめたかを持つエラー（withLogs がそのサービスのログを付ける）。
type serviceError struct {
	Service string
	Err     error
}

func (e *serviceError) Error() string { return e.Err.Error() }
func (e *serviceError) Unwrap() error { return e.Err }

func failedService(service, format string, args ...any) error {
	return &serviceError{Service: service, Err: fmt.Errorf(format, args...)}
}

// restartCounts は今あるコンテナの再起動の回数を読む（up のあとで増えたかを見るため）。
func (t *task) restartCounts(ctx context.Context, c dockercli.Compose) map[string]int {
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	out := map[string]int{}
	states, err := c.PS(ictx)
	if err != nil {
		return out
	}
	cs, err := dockercli.InspectContainers(ictx, t.w.Docker, containerIDs(states)...)
	if err != nil {
		return out
	}
	for _, s := range cs {
		out[s.ID] = s.RestartCount
	}
	return out
}

func containerIDs(states []dockercli.ServiceState) []string {
	var ids []string
	for _, s := range states {
		if s.ID != "" {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// waitHealthy は全サービスが揃うまで待つ。再起動の繰り返しや OOM などの失敗が見えたら、待たずに返す。
func (t *task) waitHealthy(ctx context.Context, c dockercli.Compose, baseline map[string]int, mcp bool) (err error) {
	ctx, end := stage(ctx, "wait_healthy")
	defer end(&err)
	// 待つ間、このジョブで作ったか起動し直したコンテナのログを追って記録する（段階が終わったら必ず止める）
	follower := startLogFollower(ctx, c, t.logsSince)
	defer follower.stop()
	interval := 5 * time.Second
	if t.w.pollInterval > 0 {
		interval = t.w.pollInterval
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	last := "no status yet"
	for {
		ictx, cancel := context.WithTimeout(telemetry.Untraced(ctx), inspectTimeout) // 数秒おきの確認には span を作らない
		states, err := c.PS(ictx)
		var inspected []dockercli.ContainerState
		if err == nil {
			inspected, err = dockercli.InspectContainers(ictx, t.w.Docker, containerIDs(states)...)
		}
		cancel()
		if err == nil {
			follower.update(states, inspected)
			status, done, ferr := evaluateHealth(states, inspected, baseline, mcp)
			if ferr != nil {
				return ferr
			}
			if done {
				return nil
			}
			last = status
		} else if ctx.Err() == nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			// last は evaluateHealth の「<サービス>: state=…」。待っていたサービスのログを付ける
			service, _, _ := strings.Cut(last, ":")
			if service != stack.MCPService && service != "netbox-worker" && service != "postgres" && service != "redis" {
				service = stack.NetboxService
			}
			return failedService(service, "timed out waiting for the tenant to become healthy (last: %s)", last)
		case <-tick.C:
		}
	}
}

// evaluateHealth は compose ps と docker inspect の結果から、待ち終わったか、失敗が確定したかを判定する。
// baseline は up の前の再起動の回数（コンテナ ID ごと。無いコンテナは 0 から数える）。
// mcp が真なら MCP サーバーも running かつ healthy になるまで待つ（偽なら見ない。--remove-orphans で消える途中のものがあっても待たない）。
func evaluateHealth(states []dockercli.ServiceState, inspected []dockercli.ContainerState, baseline map[string]int, mcp bool) (status string, done bool, err error) {
	byID := map[string]dockercli.ContainerState{}
	for _, c := range inspected {
		byID[c.ID] = c
	}
	byService := map[string]dockercli.ServiceState{}
	for _, s := range states {
		byService[s.Service] = s
	}
	others := []string{"netbox-worker", "postgres", "redis"}
	if mcp {
		others = append(others, stack.MCPService)
	}
	// 失敗の確定はサービスの順に見る（エラー文を安定させる）
	for _, name := range append([]string{"netbox"}, others...) {
		s, ok := byService[name]
		if !ok {
			continue
		}
		ci, inspectedOK := byID[s.ID]
		if !inspectedOK {
			// compose ps の ID は短い形のことがある
			for id, c := range byID {
				if s.ID != "" && strings.HasPrefix(id, s.ID) {
					ci, inspectedOK = c, true
				}
			}
		}
		switch {
		case inspectedOK && ci.OOMKilled:
			return "", false, failedService(name, "%s was killed by the OOM killer (out of memory; raise its memory limit)", name)
		case s.State == "restarting":
			return "", false, failedService(name, "%s is restarting (crash loop, exit code %d)", name, s.ExitCode)
		case inspectedOK && ci.RestartCount > baseline[ci.ID]:
			return "", false, failedService(name, "%s restarted %d time(s) while starting (exit code %d)", name, ci.RestartCount-baseline[ci.ID], ci.ExitCode)
		case s.State == "exited" || s.State == "dead":
			return "", false, failedService(name, "%s container %s (exit code %d)", name, s.State, s.ExitCode)
		case (name == "netbox" || name == stack.MCPService) && s.Health == "unhealthy":
			return "", false, failedService(name, "%s container is unhealthy", name)
		}
	}
	nb, ok := byService["netbox"]
	if !ok {
		return "netbox container not found", false, nil
	}
	status = fmt.Sprintf("netbox: state=%s health=%s", nb.State, nb.Health)
	if nb.State != "running" || nb.Health != "healthy" {
		return status, false, nil
	}
	for _, name := range others {
		s, ok := byService[name]
		if !ok || s.State != "running" || (s.Health != "" && s.Health != "healthy") {
			return fmt.Sprintf("%s: state=%s health=%s", name, s.State, s.Health), false, nil
		}
	}
	return status, true, nil
}

var pluginsActiveRe = regexp.MustCompile(`NAAS_PLUGINS_ACTIVE=(\[.*\])`)

const pluginsScript = `import json
from django.conf import settings
print("NAAS_PLUGINS_ACTIVE=" + json.dumps(list(settings.PLUGINS)))
`

// verifyPlugins は NetBox が実際に有効にしたプラグインが、要求した組み合わせと一致するかを確かめる。
func (t *task) verifyPlugins(ctx context.Context, c dockercli.Compose, want []string) (err error) {
	ctx, end := stage(ctx, "verify_plugins")
	defer end(&err)
	ectx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := c.Exec(ectx, "netbox", []byte(pluginsScript), managePyShell...)
	if err != nil {
		return fmt.Errorf("read active plugins: %w", err)
	}
	m := pluginsActiveRe.FindSubmatch(out)
	if m == nil {
		return fmt.Errorf("read active plugins: unexpected output: %s", truncate(strings.TrimSpace(string(out)), 500))
	}
	var got []string
	if err := json.Unmarshal(m[1], &got); err != nil {
		return fmt.Errorf("read active plugins: %w", err)
	}
	sort.Strings(got)
	w := slices.Clone(want)
	sort.Strings(w)
	if !slices.Equal(got, w) {
		var missing []string
		for _, k := range w {
			if !slices.Contains(got, k) {
				missing = append(missing, k)
			}
		}
		return permanent("netbox enabled plugins [%s] but [%s] was requested; missing [%s]. The tenant's NetBox image %s does not contain them "+
			"(rebuild with make netbox-image for new tenants; upgrading an existing tenant's image is not implemented)",
			strings.Join(got, ","), strings.Join(w, ","), strings.Join(missing, ","), t.image.Display())
	}
	return nil
}

var managePyShell = []string{"/opt/netbox/venv/bin/python", "/opt/netbox/netbox/manage.py",
	"shell", "--no-startup", "--no-imports", "--interface", "python"}

// 管理者を作るスクリプトの結果
const (
	AdminCreated     = "created"      // 作った
	AdminExistsSame  = "exists_same"  // いて、保存してある初期パスワードが合う
	AdminExistsOther = "exists_other" // いて、パスワードが合わない
)

var adminResultRe = regexp.MustCompile(`NAAS_ADMIN=(created|exists_same|exists_other)\b`)

// ensureAdmin は管理者を作る。パスワードはコマンドライン引数にも環境変数にも出さず、stdin のスクリプトに埋め込む。
func (t *task) ensureAdmin(ctx context.Context, c dockercli.Compose, email string) (_ string, err error) {
	ctx, end := stage(ctx, "admin")
	defer end(&err)
	if t.admin.Password == "" {
		return "", permanent("admin password is not available")
	}
	ectx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := c.Exec(ectx, "netbox", adminScript(AdminUsername, email, t.admin.Password), managePyShell...)
	if err != nil {
		return "", fmt.Errorf("create admin: %w", err)
	}
	m := adminResultRe.FindSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("create admin: unexpected output: %s", truncate(strings.TrimSpace(string(out)), 500))
	}
	result := string(m[1])
	t.log.Info("admin user checked", "result", result)
	if result == AdminCreated {
		now := time.Now().UTC()
		t.admin.CreatedAt = &now
		if err := t.w.Store.SaveAdmin(t.id, t.admin); err != nil {
			return "", fmt.Errorf("save admin state: %w", err)
		}
	}
	return result, nil
}

func adminScript(username, email, password string) []byte {
	enc := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	return []byte(fmt.Sprintf(`from users.models import User
_name, _email, _password = %s, %s, %s
_user = User.objects.filter(username=_name).first()
if _user is None:
    User.objects.create_superuser(_name, _email, _password)
    print("NAAS_ADMIN=created")
elif _user.check_password(_password):
    print("NAAS_ADMIN=exists_same")
else:
    print("NAAS_ADMIN=exists_other")
`, enc(username), enc(email), enc(password)))
}

// NeedNotify は instance_ready を送るべきかを判定する。まだ通知しておらず、管理者を今作ったか、
// 保存してある初期パスワードでログインできる（exists_same）ときだけ送る。
func NeedNotify(a *stack.AdminState, adminResult string) bool {
	if a == nil || a.NotifiedAt != nil {
		return false
	}
	return adminResult == AdminCreated || adminResult == AdminExistsSame
}

// route は Traefik の設定を置き、公開 URL（mcp が真なら MCP サーバーの経路も）が応答するのを確かめる。
func (t *task) route(ctx context.Context, mcp bool) (err error) {
	ctx, end := stage(ctx, "route")
	defer end(&err)
	cfg := t.w.Cfg
	fqdn := cfg.FQDN(t.id)
	if err := t.writeTraefik(ctx, mcp); err != nil {
		return err
	}
	if t.w.Probe == nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, cfg.ProbeTimeout)
	defer cancel()
	if err := t.w.Probe(pctx, fqdn, mcp); err != nil {
		return fmt.Errorf("probe via traefik: %w", err)
	}
	return nil
}

// writeTraefik は Traefik の動的設定を描画して置く（fsync する）。全体を span（traefik.render）にする。
func (t *task) writeTraefik(ctx context.Context, mcp bool) (err error) {
	_, span := telemetry.StartSpan(ctx, "traefik.render", attribute.Bool("mcp.enabled", mcp))
	defer func() { telemetry.End(span, err) }()
	cfg := t.w.Cfg
	data, err := stack.NewTraefikData(stack.TraefikParams{
		NetboxID: t.id, FQDN: cfg.FQDN(t.id), Entrypoint: cfg.TraefikEntrypoint, TLS: cfg.TraefikTLS, MCPEnabled: mcp,
	})
	if err != nil {
		return permanent("render traefik: %v", err)
	}
	body, err := stack.RenderTraefik(data)
	if err != nil {
		return permanent("render traefik: %v", err)
	}
	if err := stack.WriteTraefik(cfg.TraefikDynamicDir, t.id, body); err != nil {
		return fmt.Errorf("write traefik config: %w", err)
	}
	return nil
}

var versionRe = regexp.MustCompile(`(?m)^version:\s*"?([0-9][^"\s]*)"?`)

// netboxVersion は動いている NetBox のバージョンを返す。取れなくてもジョブは失敗させない。
func (t *task) netboxVersion(ctx context.Context, c dockercli.Compose) string {
	ectx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := c.Exec(ectx, "netbox", nil, "cat", "/opt/netbox/netbox/release.yaml")
	if err != nil {
		t.log.Warn("cannot read netbox version", "error", t.redact(err.Error()))
		return ""
	}
	if m := versionRe.FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return ""
}

// resolvePlugins は要求されたプラグインを検査して並べ替える。カタログにないものがあれば失敗にする
// （黙って外すと、選んだプラグインが無いままジョブが成功してしまうため）。
func (w *Worker) resolvePlugins(requested []string) ([]string, error) {
	seen := map[string]bool{}
	keys := []string{}
	var unknown []string
	for _, k := range requested {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		ok := stack.ValidPluginKey(k)
		if ok && w.Catalog != nil {
			_, ok = w.Catalog.Get(k)
		}
		if !ok {
			unknown = append(unknown, k)
			continue
		}
		keys = append(keys, k)
	}
	if len(unknown) > 0 {
		return nil, permanent("plugins not in the catalog: %s", strings.Join(unknown, ", "))
	}
	sort.Strings(keys) // 同じ組み合わせなら同じ compose になるようにする（不要な作り直しを避ける）
	return keys, nil
}

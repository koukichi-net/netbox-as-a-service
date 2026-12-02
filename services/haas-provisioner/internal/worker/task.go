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
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// 運営用の API キーの期限（docs/haas-design.md 3.3。10 年）
const (
	APIKeyExpiration = "87600h"
	apiKeyLifetime   = 87600 * time.Hour
	// apiKeyMinRemaining より残りが短い保存済みのキーは使い回さず、作り直す
	apiKeyMinRemaining = 30 * 24 * time.Hour
)

// ReadyTemplate は構築完了のメールのテンプレート（notifier）。
const ReadyTemplate = "haas_instance_ready"

// task は 1 件のジョブの実行。手順はどれも冪等にし、途中で失敗しても同じジョブをやり直せるようにする。
type task struct {
	w   *Worker
	job *clients.Job
	id  string
	log *slog.Logger

	image     *stack.ImageRecord
	subnet    string
	secrets   []string         // エラー文から伏せ字にする値（OIDC のクライアントシークレット、API キー）
	rec       *joblog.Recorder // ジョブのログ（nil なら記録しない）
	logsSince time.Time        // compose up を始めた時刻（コンテナのログを、これより後から追う）
}

func (t *task) redact(s string) string { return newRedactor(t.secrets...)(s) }

// addSecrets は、エラー文とジョブのログで伏せる運営側の値（API キー）を足す。
func (t *task) addSecrets(values ...string) {
	t.secrets = append(t.secrets, values...)
	t.rec.AddSecrets(values...)
}

// addUserSecrets は、エラー文とジョブのログで伏せる利用者の値（OIDC のクライアントシークレットなど）を足す。
// ジョブのログでは、外から来た行にだけ掛ける（joblog.Recorder.AddUserSecrets）。
func (t *task) addUserSecrets(values ...string) {
	t.secrets = append(t.secrets, values...)
	t.rec.AddUserSecrets(values...)
}

func (t *task) compose(file string) dockercli.Compose {
	return dockercli.Compose{R: t.w.Docker, Project: stack.ProjectName(t.id), File: file}
}

// userConfig は job の user_config を読み、伏せ字にする値を控える。
func (t *task) userConfig() (map[string]any, error) {
	user, err := stack.ParseUserConfig(t.job.Instance.UserConfig)
	if err != nil {
		return nil, permanent("%v", err)
	}
	t.addUserSecrets(stack.SecretValues(user)...)
	return user, nil
}

// buildConfig は利用者の設定に運営の固定値を重ねた config.yaml を作る。
func (t *task) buildConfig(user map[string]any) ([]byte, error) {
	cfg := t.w.Cfg
	body, err := stack.BuildConfig(user, stack.FixedParams{
		ServerURL:    cfg.PublicURL(cfg.FQDN(t.id)),
		TrustedProxy: cfg.TraefikTenantEdgeIP,
	})
	if err != nil {
		return nil, permanent("render config: %v", err)
	}
	return body, nil
}

// renderConfig は job の user_config を読み、運営の固定値を重ねた config.yaml を作る。全体を span（config.render）にする。
// 属性は結果の config.outcome だけ（設定の中身は利用者の入力なので載せない）。
//   - ok：作れた
//   - invalid：利用者の設定（user_config）を読めない。利用者の誤りなので span のエラーにしない
//   - error：運営の固定値との組み立てに失敗した（server_url や信頼するプロキシの設定の誤りなど）。span のエラーにする
func (t *task) renderConfig(ctx context.Context) ([]byte, error) {
	_, span := telemetry.StartSpan(ctx, "config.render")
	user, err := t.userConfig()
	if err != nil {
		span.SetAttributes(attribute.String("config.outcome", "invalid"))
		telemetry.End(span, nil)
		return nil, err
	}
	body, err := t.buildConfig(user)
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	span.SetAttributes(attribute.String("config.outcome", outcome))
	telemetry.End(span, err)
	return body, err
}

func (t *task) provision(ctx context.Context) (clients.Result, error) {
	inst := t.job.Instance
	if inst.OwnerEmail == "" {
		return clients.Result{}, permanent("instance has no owner_email")
	}
	body, err := t.renderConfig(ctx)
	if err != nil {
		return clients.Result{}, err
	}

	// 1〜2. イメージと網のアドレス（どちらも一度決めたら変えない）。テナントの秘密は作らない（noise の鍵は Headscale が作る）
	if err := t.ensureImage(ctx); err != nil {
		return clients.Result{}, err
	}
	if err := t.ensureSubnet(ctx); err != nil {
		return clients.Result{}, err
	}

	// 2〜3. config.yaml と compose を書いて起動し、healthy を待つ
	c, err := t.up(ctx, body)
	if err != nil {
		return clients.Result{}, err
	}

	// 4. 運営用の API キー（保存済みのものがまだ有効なら使い回す）
	key, err := t.ensureAPIKey(ctx, c)
	if err != nil {
		return clients.Result{}, err
	}

	// 5. Traefik の設定と、Traefik 越しの /health
	if err := t.route(ctx); err != nil {
		return clients.Result{}, err
	}

	// 7. 構築完了のメール（一度だけ。idempotency_key で notifier も二重に送らない）。complete より先に頼み、
	// 頼めなかったらジョブを失敗にしてやり直す（complete のあとでは、失敗してもやり直せないため）
	if err := t.notifyReady(ctx); err != nil {
		return clients.Result{}, err
	}

	// 6. complete（API キーは haas-tenant が暗号化して保存する）
	res := t.result(ctx, c)
	res.APIKey = key.Key
	return res, nil
}

func (t *task) result(ctx context.Context, c dockercli.Compose) clients.Result {
	return clients.Result{HeadscaleVersion: t.headscaleVersion(ctx, c), HeadscaleImage: t.image.Display()}
}

// notifyReady は haas_instance_ready を依頼する。メールには URL と案内だけを入れ、鍵や秘密は入れない。
func (t *task) notifyReady(ctx context.Context) (err error) {
	ctx, end := stage(ctx, "notify")
	defer end(&err)
	done, err := t.w.Store.Notified(t.id)
	if err != nil {
		t.log.Warn("cannot read notify record; requesting again (idempotency_key prevents duplicates)", "error", err)
	}
	if done {
		t.log.Info("haas_instance_ready already requested")
		return nil
	}
	cfg := t.w.Cfg
	inst := t.job.Instance
	data := map[string]any{
		"name":         inst.OwnerName,
		"headscale_id": t.id,
		"url":          cfg.PublicURL(cfg.FQDN(t.id)),
	}
	// 有効期限の案内は、3 つの値がそろっているときだけ渡す（notifier は無ければその文を出さない）
	if inst.TTLDays != nil && inst.ExtendDays != nil && inst.ExtendWindowDays != nil {
		data["ttl_days"] = *inst.TTLDays
		data["extend_days"] = *inst.ExtendDays
		data["extend_window_days"] = *inst.ExtendWindowDays
	}
	err = t.w.Notifier.Send(ctx, clients.Message{
		Template:       ReadyTemplate,
		To:             inst.OwnerEmail,
		Data:           data,
		IdempotencyKey: ReadyTemplate + ":" + inst.ID,
	})
	if err != nil {
		return fmt.Errorf("notify %s: %w", ReadyTemplate, err)
	}
	if err := t.w.Store.SaveNotified(t.id, time.Now().UTC()); err != nil {
		return fmt.Errorf("save notify record: %w", err)
	}
	t.log.Info("haas_instance_ready requested")
	return nil
}

func (t *task) reconfigure(ctx context.Context) (clients.Result, error) {
	exists, err := t.w.Store.Exists(t.id)
	if err != nil {
		return clients.Result{}, err
	}
	if !exists {
		return clients.Result{}, permanent("state for %s not found (not provisioned by this haas-provisioner?)", t.id)
	}
	// 1. 今の config.yaml を控える（巻き戻しに使う）。巻き戻しでは API キーを作らない（キーの確認は新しい設定で
	// 動いたあとだけ行うので、fail で返せないキーが残ることはない）
	prev, err := t.w.Store.ReadConfig(t.id)
	if err != nil {
		return clients.Result{}, permanent("read current config: %v", err)
	}
	if err := t.ensureImage(ctx); err != nil {
		return clients.Result{}, err
	}
	if err := t.ensureSubnet(ctx); err != nil {
		return clients.Result{}, err
	}
	// 2. 新しい設定を作る。作れないときは何も変えずに失敗する（動いている構成は前のまま＝巻き戻したのと同じ）
	body, err := t.renderConfig(ctx)
	if err != nil {
		return clients.Result{}, unchanged(err)
	}

	// 3. 新しい設定で起動し直し（中身が変わったときだけコンテナを作り直す）、healthy と Traefik 越しの /health を待つ。
	// どちらかが失敗したら、前の config.yaml に戻して起動し直す（巻き戻しになるのはこの 2 つの失敗だけ）
	c, err := t.up(ctx, body)
	if err == nil {
		err = t.route(ctx)
	}
	if err != nil {
		return clients.Result{}, t.rollback(ctx, prev, err)
	}

	// 4. 運営用の API キーを確かめ、無効なら作り直す（利用者が自分の API キーで失効・削除できるため）。
	// 設定が変わらない reconfigure（haas-tenant が「接続を直す」ために積むもの）でも行う。新しい設定は動いているので、
	// ここでの失敗は巻き戻さず、再試行に任せる（やり直しでもコンテナは作り直さず、保存したキーを確かめ直す）
	key, err := t.ensureAPIKey(ctx, c)
	if err != nil {
		return clients.Result{}, err
	}
	// キーは毎回返す（haas-tenant が持つキーと、ここで有効と確かめたキーを常にそろえる）
	res := t.result(ctx, c)
	res.APIKey = key.Key
	return res, nil
}

// unchanged は、新しい設定を作る前の失敗（何も変えていない）を rolled_back 扱いにする。
func unchanged(err error) error {
	return rolledBackError{fmt.Errorf("%w (nothing was changed; the previous configuration is still running)", err)}
}

// rollback は reconfigure の失敗のあと、控えた config.yaml で起動し直す。戻せたら rolledBackError を返す。
// ctx が終わっている（停止、ロックの喪失、期限切れ）ときは何もしない（ほかのワーカーと重ならないようにする）。
func (t *task) rollback(ctx context.Context, prev []byte, cause error) (err error) {
	ctx, end := stage(ctx, "rollback")
	defer end(&err)
	if ctx.Err() != nil {
		joblog.Warn(ctx, "ジョブが止められたので、前の設定には戻さない")
		return cause
	}
	t.log.Warn("reconfigure failed; rolling back to the previous config", "error", t.redact(cause.Error()))
	joblog.Warn(ctx, "reconfigure が失敗したので、前の config.yaml に戻す")
	_, err = t.up(ctx, prev)
	if err == nil {
		err = t.route(ctx)
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("rollback to the previous config also failed: %w", err))
	}
	t.log.Info("rolled back to the previous config")
	joblog.Info(ctx, "前の設定に戻した")
	return rolledBackError{fmt.Errorf("%w (rolled back to the previous configuration)", cause)}
}

// restart は Headscale のコンテナを起動し直す（設定は変えない。restartStack）。config.yaml、compose、Traefik の設定、
// 運営用の API キーには触れず、complete にも api_key を付けない（haas-tenant は空なら保存してあるキーをそのまま使う）。
// 起動の確かめ方は provision と同じ（headscale が healthy）。データのボリュームには触れない。
func (t *task) restart(ctx context.Context) (clients.Result, error) {
	exists, err := t.w.Store.Exists(t.id)
	if err != nil {
		return clients.Result{}, err
	}
	if !exists {
		return clients.Result{}, notFoundOnHost(t.id, "compose file")
	}
	// エラー文で伏せる値（ジョブのログには registerStoredSecrets が登録済み）
	if k, err := t.w.Store.LoadAPIKey(t.id); err == nil {
		t.addSecrets(apiKeySecrets(k.Key)...)
	}
	t.addUserSecrets(t.storedConfigSecrets()...)
	if user, err := stack.ParseUserConfig(t.job.Instance.UserConfig); err == nil {
		t.addUserSecrets(stack.SecretValues(user)...)
	}
	// 作り直さないので、設定のハッシュのラベルは確かめない（今のコンテナのまま）
	c, err := t.restartStack(ctx, []string{stack.HeadscaleService}, func(ctx context.Context, c dockercli.Compose, baseline map[string]int) error {
		return t.waitHealthy(ctx, c, baseline, "")
	})
	if err != nil {
		return clients.Result{}, err
	}
	res := clients.Result{HeadscaleVersion: t.headscaleVersion(ctx, c)}
	if rec, err := t.w.Store.LoadImage(t.id); err == nil {
		res.HeadscaleImage = rec.Display()
	}
	return res, nil
}

func (t *task) destroy(ctx context.Context) error {
	// Traefik の設定 → コンテナとボリューム → 状態ディレクトリの順に消す。どれもなければ成功とする。
	// 掃除は haas のプロジェクト名（haas-t-<id>）とラベル（io.haas.tenant=<id>）で絞り、NaaS の同じ ID のテナントには触れない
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
	if err := errors.Join(
		dockercli.RemoveLeftovers(lctx, t.w.Docker, stack.ProjectName(t.id)),
		dockercli.RemoveByLabel(lctx, t.w.Docker, stack.TenantLabel+"="+t.id),
	); err != nil {
		err = errors.Join(downErr, fmt.Errorf("remove leftovers: %w", err))
		endLog(err)
		return err
	}
	endLog(nil)
	// 網のアドレス、イメージ、API キーの記録もここで消える（解放）
	if err := t.w.Store.Remove(t.id); err != nil {
		return fmt.Errorf("remove state: %w", err)
	}
	return nil
}

// ensureImage はテナントで使う Headscale イメージを決める。記録があればそれを使い、無ければ HEADSCALE_IMAGE を記録する。
func (t *task) ensureImage(ctx context.Context) (err error) {
	ctx, end := stage(ctx, "image")
	defer end(&err)
	rec, err := t.w.Store.LoadImage(t.id)
	switch {
	case err == nil:
		if err := t.presentImage(ctx, rec.ID, rec.Ref); err != nil {
			return err
		}
	case errors.Is(err, fs.ErrNotExist):
		ref := t.w.Cfg.HeadscaleImage
		info, err := t.inspectOrPull(ctx, ref)
		if err != nil {
			return err
		}
		rec = &stack.ImageRecord{ID: info.ID, Ref: ref, RecordedAt: time.Now().UTC()}
		if err := t.w.Store.SaveImage(t.id, rec); err != nil {
			return fmt.Errorf("save image record: %w", err)
		}
		t.log.Info("headscale image recorded", "image", rec.Display(), "id", rec.ID)
	default:
		return permanent("image record: %v", err)
	}
	t.image = rec
	return nil
}

// presentImage は記録したイメージが手元にあることを確かめる。無ければ、digest で固定した参照からだけ取り直す
// （同じ中身になるため。タグだけの参照では別のイメージになりうるので取らない）。
func (t *task) presentImage(ctx context.Context, id, ref string) error {
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	_, err := dockercli.InspectImage(ictx, t.w.Docker, id)
	cancel()
	if err == nil {
		return nil
	}
	if !errors.Is(err, dockercli.ErrImageNotFound) {
		return fmt.Errorf("inspect recorded image: %w", err)
	}
	if !strings.Contains(ref, "@sha256:") {
		return permanent("recorded headscale image %s is not present on this host", id)
	}
	if _, err := t.inspectOrPull(ctx, ref); err != nil {
		return err
	}
	ictx, cancel = context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	if _, err := dockercli.InspectImage(ictx, t.w.Docker, id); err != nil {
		return permanent("recorded headscale image %s is not present on this host (pulled %s but the id differs)", id, ref)
	}
	return nil
}

// inspectOrPull はイメージを調べ、手元に無ければ取得してから調べ直す（ふつうは make が先に取ってある）。
func (t *task) inspectOrPull(ctx context.Context, ref string) (*dockercli.ImageInfo, error) {
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	info, err := dockercli.InspectImage(ictx, t.w.Docker, ref)
	cancel()
	if err == nil {
		return info, nil
	}
	if !errors.Is(err, dockercli.ErrImageNotFound) {
		return nil, fmt.Errorf("inspect headscale image: %w", err)
	}
	t.log.Info("headscale image not present; pulling", "image", ref)
	joblog.Info(ctx, "headscale のイメージが手元に無いので取得する（"+ref+"）")
	pctx, cancel := context.WithTimeout(ctx, pullTimeout)
	err = dockercli.PullImage(composeOutput(pctx), t.w.Docker, ref)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("pull headscale image: %w", err)
	}
	ictx, cancel = context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	if info, err = dockercli.InspectImage(ictx, t.w.Docker, ref); err != nil {
		return nil, fmt.Errorf("inspect headscale image after pull: %w", err)
	}
	return info, nil
}

// ensureSubnet はテナントの網のアドレスを決める（一度決めたら変えない）。
func (t *task) ensureSubnet(ctx context.Context) error {
	if rec, err := t.w.Store.LoadNetwork(t.id); err == nil {
		t.subnet = rec.Subnet
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return permanent("network record: %v", err)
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

// up は config.yaml と compose を書いて起動し、healthy になるのを待つ。config.yaml の中身のハッシュを compose のラベルに
// 入れるので、中身が変わったときだけ compose がコンテナを作り直す（変わらなければ動いているものをそのまま使う）。
func (t *task) up(ctx context.Context, configBody []byte) (_ dockercli.Compose, err error) {
	ctx, end := stage(ctx, "up")
	defer end(&err)
	cfg := t.w.Cfg
	hash := stack.ConfigHash(configBody)
	path, err := t.writeStack(ctx, configBody, hash)
	if err != nil {
		return dockercli.Compose{}, err
	}
	c := t.compose(path)

	baseline := t.restartCounts(ctx, c)
	t.log.Info("compose up", "image", t.image.Display(), "config_sha256", hash[:12])
	joblog.Info(ctx, fmt.Sprintf("docker compose up（イメージ %s、config_sha256 %s）", t.image.Display(), hash[:12]))
	t.logsSince = time.Now()
	uctx, cancel := context.WithTimeout(ctx, upTimeout)
	err = c.Up(composeOutput(uctx))
	cancel()
	if err != nil {
		return c, t.withLogs(ctx, c, fmt.Errorf("compose up: %w", err))
	}
	wctx, cancel := context.WithTimeout(ctx, cfg.HealthTimeout)
	err = t.waitHealthy(wctx, c, baseline, hash)
	cancel()
	if err != nil {
		return c, t.withLogs(ctx, c, err)
	}
	return c, nil
}

// writeStack は compose を描画し（span は compose.render）、config.yaml と compose を STATE_DIR に書いて
// （span は state.write。fsync する）、compose ファイルのパスを返す。
func (t *task) writeStack(ctx context.Context, configBody []byte, hash string) (string, error) {
	cfg := t.w.Cfg
	_, span := telemetry.StartSpan(ctx, "compose.render")
	body, err := renderCompose(stack.Params{
		HeadscaleID: t.id,
		Image:       t.image.ID,
		ConfigHash:  hash,
		EdgeNetwork: cfg.TenantEdgeNetwork,
		Subnet:      t.subnet,
		StateVolume: cfg.StateVolume,
		Limits:      cfg.Limits,
	})
	telemetry.End(span, err)
	if err != nil {
		return "", permanent("render compose: %v", err)
	}
	_, span = telemetry.StartSpan(ctx, "state.write", attribute.Int("file.count", 2))
	path, err := t.writeStackFiles(configBody, body)
	telemetry.End(span, err)
	return path, err
}

func (t *task) writeStackFiles(configBody, composeBody []byte) (string, error) {
	if err := t.w.Store.WriteConfig(t.id, configBody); err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	path, err := t.w.Store.WriteCompose(t.id, composeBody)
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

// withLogs はエラー文に headscale のログの末尾を付ける（設定の誤りは起動時の「Error: …」の行に出る）。
func (t *task) withLogs(ctx context.Context, c dockercli.Compose, err error) error {
	if ctx.Err() != nil {
		return err
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logsTimeout)
	defer cancel()
	// ログはこのジョブで作ったか起動し直したコンテナの、up を始めてからのものだけ（普段のログを残さない）
	if !startedSince(lctx, c, stack.HeadscaleService, t.logsSince) {
		joblog.Info(ctx, stack.HeadscaleService+" のコンテナはこのジョブで作り直しも起動し直しもしていないので、ログの末尾は付けない")
		return err
	}
	raw := strings.TrimSpace(c.Logs(lctx, stack.HeadscaleService, 20, t.logsSince))
	if raw == "" {
		return err
	}
	// エラー文には時刻を付けない（これまでの見た目）。ジョブのログには docker の時刻で記録する
	logs, lines := splitTailLogs(raw, c.Project, stack.HeadscaleService, false)
	block := fmt.Sprintf("\n--- %s logs ---\n%s", stack.HeadscaleService, logs)
	recordAttachedLogs(ctx, stack.HeadscaleService, lines, block)
	return fmt.Errorf("%w%s", err, block)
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

// waitHealthy は headscale が新しい設定のコンテナで healthy になるまで待つ。再起動の繰り返しや OOM などの失敗が
// 見えたら、待たずに返す（設定の誤りでは起動に失敗して再起動を繰り返す）。
func (t *task) waitHealthy(ctx context.Context, c dockercli.Compose, baseline map[string]int, hash string) (err error) {
	ctx, end := stage(ctx, "wait_healthy")
	defer end(&err)
	// 待つ間、このジョブで作ったか起動し直したコンテナのログを追って記録する（段階が終わったら必ず止める）
	follower := startLogFollower(ctx, c, t.logsSince)
	defer follower.stop()
	interval := 2 * time.Second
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
			status, done, ferr := evaluateHealth(states, inspected, baseline, hash)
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
			return fmt.Errorf("timed out waiting for headscale to become healthy (last: %s)", last)
		case <-tick.C:
		}
	}
}

// evaluateHealth は compose ps と docker inspect の結果から、待ち終わったか、失敗が確定したかを判定する。
// baseline は up の前の再起動の回数（コンテナ ID ごと。無いコンテナは 0 から数える）。hash が空でなければ、
// その設定のハッシュのラベルを持つコンテナであること（作り直す前の古いコンテナの healthy で終わらない）。
func evaluateHealth(states []dockercli.ServiceState, inspected []dockercli.ContainerState, baseline map[string]int, hash string) (status string, done bool, err error) {
	var s dockercli.ServiceState
	found := false
	for _, st := range states {
		if st.Service == stack.HeadscaleService {
			s, found = st, true
		}
	}
	if !found {
		return "headscale container not found", false, nil
	}
	var ci dockercli.ContainerState
	inspectedOK := false
	for _, c := range inspected {
		// compose ps の ID は短い形のことがある
		if c.ID == s.ID || (s.ID != "" && strings.HasPrefix(c.ID, s.ID)) {
			ci, inspectedOK = c, true
		}
	}
	name := stack.HeadscaleService
	switch {
	case inspectedOK && ci.OOMKilled:
		return "", false, fmt.Errorf("%s was killed by the OOM killer (out of memory; raise HEADSCALE_MEM_LIMIT)", name)
	case s.State == "restarting":
		return "", false, fmt.Errorf("%s is restarting (exit code %d; the configuration may be invalid)", name, s.ExitCode)
	case inspectedOK && ci.RestartCount > baseline[ci.ID]:
		// 再起動の合間に見ると終了コードは 0 のことがあるので出さない（理由は付けるログに出る）
		return "", false, fmt.Errorf("%s restarted %d time(s) while starting (the configuration may be invalid)", name, ci.RestartCount-baseline[ci.ID])
	case s.State == "exited" || s.State == "dead":
		return "", false, fmt.Errorf("%s container %s (exit code %d)", name, s.State, s.ExitCode)
	case s.Health == "unhealthy":
		return "", false, fmt.Errorf("%s container is unhealthy", name)
	}
	status = fmt.Sprintf("%s: state=%s health=%s", name, s.State, s.Health)
	if got := ci.Labels[stack.ConfigHashLabel]; hash != "" && inspectedOK && got != hash {
		return status + " (old container)", false, nil
	}
	return status, s.State == "running" && s.Health == "healthy", nil
}

// apiKeyRe は headscale apikeys create の出力（hskey-api-<接頭辞 12 文字>-<秘密 64 文字>。どちらも URL 安全な base64）。
var apiKeyRe = regexp.MustCompile(`^(hskey-api-[A-Za-z0-9_-]{12})-[A-Za-z0-9_-]{64}$`)

// apiKeyPrefixRe は記録する接頭辞の形（hskey-api-<12 文字>）。
var apiKeyPrefixRe = regexp.MustCompile(`^hskey-api-[A-Za-z0-9_-]{12}$`)

// ensureAPIKey は運営用の API キーを返す。保存済みのキーが Headscale にあって期限まで余裕があれば使い回し、
// 無ければ作って保存する。キーはログにもエラー文にも出さない（接頭辞だけを出す）。
func (t *task) ensureAPIKey(ctx context.Context, c dockercli.Compose) (_ *stack.APIKeyRecord, err error) {
	ctx, end := stage(ctx, "api_key")
	defer end(&err)
	var stale []string
	rec, err := t.w.Store.LoadAPIKey(t.id)
	switch {
	case err == nil:
		t.addSecrets(rec.Key)
		t.rec.AddSecrets(apiKeySecrets(rec.Key)...)
		ok, err := t.apiKeyValid(ctx, c, rec)
		if err != nil {
			return nil, err
		}
		if ok {
			t.log.Info("reusing the stored operator api key", "prefix", rec.Prefix)
			t.deleteStaleAPIKeys(ctx, c, rec)
			return rec, nil
		}
		t.log.Warn("stored operator api key is no longer valid; creating a new one", "prefix", rec.Prefix)
		// 古いキー（失効させられたものなど）は、新しいキーを保存したあとで Headscale から消す
		stale = append(slices.Clone(rec.StalePrefixes), rec.Prefix)
	case errors.Is(err, fs.ErrNotExist):
	default:
		t.log.Warn("stored operator api key is unreadable; creating a new one", "error", err)
	}

	ectx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	now := time.Now().UTC()
	out, err := c.Exec(ectx, stack.HeadscaleService, nil, "headscale", "apikeys", "create", "--expiration", APIKeyExpiration)
	if err != nil {
		// CommandError は stderr だけを持つ（キーは stdout に出る）
		return nil, fmt.Errorf("create api key: %w", err)
	}
	key := strings.TrimSpace(string(out))
	m := apiKeyRe.FindStringSubmatch(key)
	if m == nil {
		// 出力にキーが含まれているかもしれないので、中身は出さない
		return nil, fmt.Errorf("create api key: unexpected output (%d bytes)", len(out))
	}
	t.addSecrets(key)
	t.rec.AddSecrets(apiKeySecrets(key)...)
	rec = &stack.APIKeyRecord{Key: key, Prefix: m[1], CreatedAt: now, ExpiresAt: now.Add(apiKeyLifetime), StalePrefixes: stale}
	if err := t.w.Store.SaveAPIKey(t.id, rec); err != nil {
		return nil, fmt.Errorf("save api key: %w", err)
	}
	t.log.Info("operator api key created", "prefix", rec.Prefix, "expires_at", rec.ExpiresAt.Format(time.RFC3339))
	t.deleteStaleAPIKeys(ctx, c, rec)
	return rec, nil
}

// deleteStaleAPIKeys は、作り直す前の運営用のキー（rec.StalePrefixes に記録した接頭辞だけ）を Headscale から消す。
// 消し残すと、利用者の API キーの一覧に期限切れのキーとして出る（haas-control は今の運営用のキーしか隠さない）。
// すでに無いものは消せたとみなす。失敗しても構築や reconfigure は失敗にせず、警告（接頭辞だけ）を残して次の回に消し直す。
func (t *task) deleteStaleAPIKeys(ctx context.Context, c dockercli.Compose, rec *stack.APIKeyRecord) {
	if len(rec.StalePrefixes) == 0 {
		return
	}
	listed, err := t.listAPIKeyPrefixes(ctx, c)
	if err != nil {
		t.log.Warn("cannot list api keys; stale operator api keys will be deleted next time", "prefixes", rec.StalePrefixes, "error", t.redact(err.Error()))
		return
	}
	var left []string
	for _, p := range rec.StalePrefixes {
		switch {
		case p == rec.Prefix || !apiKeyPrefixRe.MatchString(p):
			// 今のキーと、形の違う記録は消さない（記録から外す）
			continue
		case !listed[p]:
			continue // すでに無い
		}
		ectx, cancel := context.WithTimeout(ctx, execTimeout)
		_, err := c.Exec(ectx, stack.HeadscaleService, nil, "headscale", "apikeys", "delete", "--prefix", p)
		cancel()
		if err != nil {
			t.log.Warn("cannot delete a stale operator api key; will retry next time", "prefix", p, "error", t.redact(err.Error()))
			left = append(left, p)
			continue
		}
		t.log.Info("stale operator api key deleted", "prefix", p)
	}
	rec.StalePrefixes = left
	if err := t.w.Store.SaveAPIKey(t.id, rec); err != nil {
		t.log.Warn("cannot save the operator api key record", "error", err)
	}
}

// listAPIKeyPrefixes は Headscale にある API キーの接頭辞（hskey-api-<12 文字>）の集合を返す。
func (t *task) listAPIKeyPrefixes(ctx context.Context, c dockercli.Compose) (map[string]bool, error) {
	keys, err := t.listAPIKeys(ctx, c)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, k := range keys {
		out[strings.TrimSuffix(k.Prefix, "-***")] = true
	}
	return out, nil
}

func (t *task) listAPIKeys(ctx context.Context, c dockercli.Compose) ([]listedAPIKey, error) {
	ectx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := c.Exec(ectx, stack.HeadscaleService, nil, "headscale", "apikeys", "list", "--output", "json")
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	return parseAPIKeyList(out)
}

// apiKeyValid は保存済みのキーが Headscale にあり、期限まで余裕があるかを apikeys list で確かめる。
func (t *task) apiKeyValid(ctx context.Context, c dockercli.Compose, rec *stack.APIKeyRecord) (bool, error) {
	keys, err := t.listAPIKeys(ctx, c)
	if err != nil {
		return false, err
	}
	for _, k := range keys {
		if k.Prefix != rec.Prefix+"-***" {
			continue
		}
		return k.Expiration == nil || time.Unix(k.Expiration.Seconds, 0).After(time.Now().Add(apiKeyMinRemaining)), nil
	}
	return false, nil
}

type listedAPIKey struct {
	Prefix     string `json:"prefix"` // hskey-api-<接頭辞>-***
	Expiration *struct {
		Seconds int64 `json:"seconds"`
	} `json:"expiration"`
}

func parseAPIKeyList(out []byte) ([]listedAPIKey, error) {
	var keys []listedAPIKey
	s := strings.TrimSpace(string(out))
	if s == "" || s == "null" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(s), &keys); err != nil {
		return nil, fmt.Errorf("list api keys: unexpected output: %w", err)
	}
	return keys, nil
}

// route は Traefik の設定を置き、Traefik 越しに GET /health が 200 を返すのを確かめる。
func (t *task) route(ctx context.Context) (err error) {
	ctx, end := stage(ctx, "route")
	defer end(&err)
	cfg := t.w.Cfg
	fqdn := cfg.FQDN(t.id)
	if err := t.writeTraefik(ctx); err != nil {
		return err
	}
	if t.w.Probe == nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, cfg.ProbeTimeout)
	defer cancel()
	if err := t.w.Probe(pctx, fqdn); err != nil {
		return fmt.Errorf("probe via traefik: %w", err)
	}
	return nil
}

// writeTraefik は Traefik の動的設定を描画して置く（fsync する）。全体を span（traefik.render）にする。
func (t *task) writeTraefik(ctx context.Context) (err error) {
	_, span := telemetry.StartSpan(ctx, "traefik.render")
	defer func() { telemetry.End(span, err) }()
	cfg := t.w.Cfg
	data, err := stack.NewTraefikData(stack.TraefikParams{
		HeadscaleID: t.id, FQDN: cfg.FQDN(t.id), Entrypoint: cfg.TraefikEntrypoint, TLS: cfg.TraefikTLS, Middlewares: cfg.TraefikMiddlewares,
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

// headscaleVersion は動いている Headscale の版（先頭の v を除いたもの。例 0.29.8）を返す。取れなくてもジョブは失敗させない。
func (t *task) headscaleVersion(ctx context.Context, c dockercli.Compose) string {
	ectx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := c.Exec(ectx, stack.HeadscaleService, nil, "headscale", "version", "--output", "json")
	if err != nil {
		t.log.Warn("cannot read headscale version", "error", t.redact(err.Error()))
		return ""
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.Version == "" {
		t.log.Warn("cannot parse headscale version", "output", truncate(strings.TrimSpace(string(out)), 200))
		return ""
	}
	return strings.TrimPrefix(v.Version, "v")
}

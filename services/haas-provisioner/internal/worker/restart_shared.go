package worker

// このファイルは provisioner と haas-provisioner に同じ中身で置く（モジュールのパスは読み替える。make check-shared が確かめる）。
// モジュールごとに違う部分（対象のサービス、起動の確かめ方、complete の結果、伏せる値）は task.go の restart に置く。

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
)

// 再起動（ジョブの種類 restart）の docker の操作の期限。stop は依存の段ごとに最長 dockercli.StopGraceSeconds 秒待つ
// （NaaS は netbox-worker と mcp → netbox → postgres と redis の 3 段）。
const (
	stopTimeout  = 5 * time.Minute
	startTimeout = 5 * time.Minute
)

// restartStack は、このインスタンスのコンテナを止めて起動し直し（段階 restart）、wait で起動を確かめる（段階 wait_healthy。
// 期限は HEALTH_TIMEOUT）。設定ファイル、compose ファイル、Traefik の設定、秘密は書き換えず、コンテナ、ボリューム、網を
// 作りも消しもしない。docker を呼ぶのは、このインスタンスの compose のプロジェクト（ProjectName(t.id) と、
// STATE_DIR/<id>/ に保存した compose ファイル）に対してだけ。
//
// コンテナを止めたあとで失敗したら、このインスタンスの止まったままのコンテナを起動してみてから（段階 recover）、元の失敗を返す。
// services は、そろっているはずのサービス（1 つでもコンテナが無ければ、何もせずに再試行しても直らない失敗にする）。
func (t *task) restartStack(ctx context.Context, services []string,
	wait func(ctx context.Context, c dockercli.Compose, baseline map[string]int) error) (dockercli.Compose, error) {
	c, baseline, stopped, err := t.restartContainers(ctx, services)
	if err == nil {
		wctx, cancel := context.WithTimeout(ctx, t.w.Cfg.HealthTimeout)
		err = wait(wctx, c, baseline)
		cancel()
		if err != nil {
			// 付けるログの末尾は、段階 wait_healthy の行として記録する
			err = t.withLogs(joblog.WithStage(ctx, "wait_healthy"), c, err)
		}
	}
	if err != nil && stopped {
		err = t.recoverStopped(ctx, c, err)
	}
	return c, err
}

// restartContainers は段階 restart：compose ファイルとコンテナがそろっていることを確かめ、docker compose stop（依存する側から
// 止める）→ docker compose start（依存される側から起動する。作り直さない）を行う。stopped は stop を始めたかどうか
// （真なら、失敗のあとで止まったままのコンテナを起動してみる）。baseline は起動したあとの再起動の回数（docker は手で起動した
// コンテナの回数を 0 に戻すので、起動の前の値は使わない）。
func (t *task) restartContainers(ctx context.Context, services []string) (c dockercli.Compose, baseline map[string]int, stopped bool, err error) {
	ctx, end := stage(ctx, "restart")
	defer end(&err)
	file, err := t.w.Store.ComposePath(t.id)
	if err != nil {
		return c, nil, false, err
	}
	if file == "" {
		return c, nil, false, notFoundOnHost(t.id, "compose file")
	}
	c = t.compose(file)
	joblog.Info(ctx, "対象は compose のプロジェクト "+c.Project+" のサービス "+strings.Join(services, ", ")+" だけ")

	// 1. コンテナがそろっていること。無ければ構築し直さず、再試行しても直らない失敗にする（構築し直すかは管理者が決める）
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	states, err := c.PS(ictx)
	cancel()
	if err != nil {
		return c, nil, false, fmt.Errorf("compose ps: %w", err)
	}
	if missing := missingServices(states, services); len(missing) > 0 {
		what := "containers (" + strings.Join(missing, ", ") + ")"
		if len(states) == 0 {
			what = "containers"
		}
		return c, nil, false, notFoundOnHost(t.id, what)
	}

	// 2. 止める。ログは起動を始めてから記録するので、止める前の普段のログ（接続ログやアクセスログ）は残さない
	t.log.Info("compose stop", "services", strings.Join(services, ","))
	joblog.Info(ctx, "docker compose stop（依存する側から止める）")
	t.logsSince = time.Now()
	sctx, cancel := context.WithTimeout(ctx, stopTimeout)
	err = c.Stop(composeOutput(sctx))
	cancel()
	if err != nil {
		return c, nil, true, fmt.Errorf("compose stop: %w", err)
	}

	// 3. 起動する（このジョブで起動し直したコンテナとして、ここからのログを記録する）
	t.log.Info("compose start", "services", strings.Join(services, ","))
	joblog.Info(ctx, "docker compose start（依存される側から起動する。コンテナは作り直さない）")
	t.logsSince = time.Now()
	uctx, cancel := context.WithTimeout(ctx, startTimeout)
	err = c.Start(composeOutput(uctx))
	cancel()
	if err != nil {
		return c, nil, true, t.withLogs(ctx, c, fmt.Errorf("compose start: %w", err))
	}
	return c, t.restartCounts(ctx, c), true, nil
}

// notFoundOnHost は、再起動するインスタンスのコンテナ（か compose ファイル）がホストに無いときの失敗（再試行しても直らない）。
// 管理者ポータルの「やり直す」は restart を積み直すだけで、構築し直す操作は無い。取れる手は、利用者に削除して申請し直して
// もらうか、管理者がホストで手で直すこと（docs/design.md 6 章「restart」）。
func notFoundOnHost(id, what string) error {
	return permanent("instance %s: %s not found on this host, so it cannot be restarted and retrying will not help; "+
		"ask the owner to delete the instance and apply again, or restore it on the host by hand", id, what)
}

// recoverStopped は、再起動が途中で失敗したとき、このインスタンスの止まったままのコンテナを起動してみる（段階 recover）。
// 起動できてもできなくても元の失敗（cause）を返し、起動できなかったときはその旨を足す。起動したものが動き続けるかは待たない。
// ctx が終わっている（停止、ロックの喪失、期限切れ）ときは何もしない（ほかのワーカーと重ならないようにする。停止で返した
// ジョブは、やり直しのときに起動し直す）。
func (t *task) recoverStopped(ctx context.Context, c dockercli.Compose, cause error) error {
	if ctx.Err() != nil {
		joblog.Warn(ctx, "ジョブが止められたので、止まったままのコンテナの起動は試みない")
		return cause
	}
	rctx, end := stage(ctx, "recover")
	started, err := t.startStopped(rctx, c)
	end(&err)
	if err != nil {
		t.log.Warn("cannot start the stopped containers after the failed restart", "error", t.redact(err.Error()))
		return errors.Join(cause, fmt.Errorf("starting the stopped containers also failed: %w", err))
	}
	if len(started) > 0 {
		t.log.Info("started the stopped containers after the failed restart", "services", strings.Join(started, ","))
	}
	return cause
}

// startStopped は、このインスタンスの止まっている（exited、created）コンテナを docker compose start で起動し、そのサービスの
// 名前を返す。止まっているものが無ければ何もしない。
func (t *task) startStopped(ctx context.Context, c dockercli.Compose) ([]string, error) {
	ictx, cancel := context.WithTimeout(ctx, inspectTimeout)
	states, err := c.PS(ictx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("compose ps: %w", err)
	}
	stopped := stoppedServices(states)
	if len(stopped) == 0 {
		joblog.Info(ctx, "止まったままのコンテナは無い")
		return nil, nil
	}
	joblog.Warn(ctx, "再起動が失敗したので、止まったままのコンテナ（"+strings.Join(stopped, ", ")+"）を起動する")
	sctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	if err := c.Start(composeOutput(sctx)); err != nil {
		return stopped, fmt.Errorf("compose start: %w", err)
	}
	joblog.Info(ctx, "止まったままのコンテナを起動した")
	return stopped, nil
}

// missingServices は、want のうち、compose ps にコンテナが無いサービスを返す。
func missingServices(states []dockercli.ServiceState, want []string) []string {
	var out []string
	for _, w := range want {
		if !slices.ContainsFunc(states, func(s dockercli.ServiceState) bool { return s.Service == w }) {
			out = append(out, w)
		}
	}
	return out
}

// stoppedServices は、compose ps で止まっている（exited、created）コンテナのサービスを、名前の順に返す。
func stoppedServices(states []dockercli.ServiceState) []string {
	var out []string
	for _, s := range states {
		if (s.State == "exited" || s.State == "created") && s.Service != "" && !slices.Contains(out, s.Service) {
			out = append(out, s.Service)
		}
	}
	slices.Sort(out)
	return out
}

package dockercli

// このファイルは provisioner と haas-provisioner に同じ中身で置く（make check-shared が確かめる）。

import (
	"context"
	"errors"
	"fmt"
)

// StopGraceSeconds は、stop で 1 つのコンテナが止まるのを待つ秒数（過ぎたら KILL）。down と同じ 30 秒にする
// （テナントの compose は stop_grace_period を書かないので、docker の既定の 10 秒では PostgreSQL の後始末に足りないことがある）。
const StopGraceSeconds = 30

// errNoProject は、プロジェクト名か compose ファイルが無いまま stop や start を呼んだこと。
// 名前が空だと docker compose は今のディレクトリの名前をプロジェクト名にし、ファイルが無いと依存の順が分からないので、
// どちらも docker を呼ばずに断る（ほかのプロジェクトに触れないため）。
var errNoProject = errors.New("compose project name and file are required")

// Stop はプロジェクトのコンテナを止める（消さない。ボリュームにも網にも触れない）。docker compose は依存の逆順
// （依存する側が先。netbox-worker と mcp → netbox → postgres と redis）に止める。
func (c Compose) Stop(ctx context.Context) error {
	if c.Project == "" || c.File == "" {
		return errNoProject
	}
	_, _, err := c.R.Run(ctx, c.args("stop", "--timeout", fmt.Sprint(StopGraceSeconds)), nil)
	return err
}

// Start はプロジェクトの、止まっているコンテナを起動する。docker compose は依存の順（依存される側が先。postgres と
// redis → netbox → netbox-worker と mcp）に起動し、depends_on の条件（service_started）を待ってから次を起動する。
// up と違い、コンテナも網も作らず、イメージも取りに行かず、作り直しもしない（コンテナの無いサービスは起動されないまま。
// 呼ぶ側がそろっていることを先に確かめる）。動いているコンテナには何もしない。
func (c Compose) Start(ctx context.Context) error {
	if c.Project == "" || c.File == "" {
		return errNoProject
	}
	_, _, err := c.R.Run(ctx, c.args("start"), nil)
	return err
}

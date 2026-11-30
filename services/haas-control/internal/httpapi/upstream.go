package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/tenant"
)

// OperatorKeyRetryInterval は、運営用のキーが断られたインスタンスについて、Headscale を呼び直さずに
// operator_key_rejected を返し続ける時間。この間も haas-tenant には問い合わせ、キーが変わっていれば（reconfigure で
// 作り直されたら）すぐに呼び直す。
const OperatorKeyRetryInterval = 30 * time.Second

var (
	// errOperatorKeyRejected は、haas-tenant から受け取り直した運営用のキーでも Headscale が 401 を返したこと。
	// 利用者が自分の API キーで Headscale を直接呼べば運営用のキーを失効・削除できるので、防げない。
	// ポータルは「接続を直す」（haas-tenant の reconfigure。provisioner がキーを作り直す）を出す。
	errOperatorKeyRejected = errors.New("運営用の API キーが無効になっています")
	// errResponded は、応答をもう書いたこと（呼び出し元は何も書かない）。
	errResponded = errors.New("応答済み")
)

type rejection struct {
	keyHash [32]byte
	until   time.Time
}

func isUnauthorized(err error) bool {
	var he *headscale.Error
	return errors.As(err, &he) && (he.HTTPStatus == http.StatusUnauthorized || (he.RPC && he.Code == headscale.CodeUnauthenticated))
}

// operatorKeyRejected は、そのインスタンスの運営用のキー key が断られたと覚えている（OperatorKeyRetryInterval のうち）か。
// 覚えたキーと違うキー（作り直したもの）なら、覚えたことを捨てて false を返す。
func (a *API) operatorKeyRejected(inst, key string) bool {
	h := sha256.Sum256([]byte(key))
	a.rmu.Lock()
	defer a.rmu.Unlock()
	r, ok := a.rejected[inst]
	if !ok {
		return false
	}
	if r.keyHash != h || !a.now().Before(r.until) {
		delete(a.rejected, inst)
		return false
	}
	return true
}

// markOperatorKeyRejected は、運営用のキーが断られたことを覚える。ログは期間ごとに 1 回だけ残す。
func (a *API) markOperatorKeyRejected(inst, key string) {
	h := sha256.Sum256([]byte(key))
	now := a.now()
	a.rmu.Lock()
	prev, ok := a.rejected[inst]
	first := !ok || prev.keyHash != h || !now.Before(prev.until)
	if len(a.rejected) >= 10_000 {
		for k, r := range a.rejected {
			if !now.Before(r.until) {
				delete(a.rejected, k)
			}
		}
	}
	a.rejected[inst] = rejection{keyHash: h, until: now.Add(OperatorKeyRetryInterval)}
	a.rmu.Unlock()
	// 覚えた結果を使い続けると、作り直したキーに気づくのが遅れるので捨てる
	a.authz.Forget(inst)
	if first {
		a.log.Error("Headscale が運営用の API キーを受け付けません。接続を直す（reconfigure）までこのインスタンスは操作できません",
			"instance", inst, "retry_after", OperatorKeyRetryInterval.String())
	}
}

// upstream は Headscale を 1 回呼ぶ。同時に呼ぶ数の枠を取り、運営用のキーが断られたら
// haas-tenant から受け取り直して 1 回だけやり直す（キーが作り直されていることがあるため）。
func (c *call) upstream(fn func(ctx context.Context, t headscale.Target) error) error {
	err := c.callGated(fn)
	if !isUnauthorized(err) {
		return err
	}
	old := c.ctl.APIKey
	c.a.authz.Forget(c.inst)
	ctl, aerr := c.a.authz.Control(c.ctx(), c.inst, c.actor)
	if aerr != nil {
		c.tenantError(aerr)
		return errResponded
	}
	if ctl.Status != tenant.StatusRunning {
		writeError(c.w, http.StatusConflict, "not_running", "インスタンスが稼働中ではありません（状態: "+ctl.Status+"）", nil)
		return errResponded
	}
	if ctl.APIKey == old {
		c.a.markOperatorKeyRejected(c.inst, old)
		return errOperatorKeyRejected
	}
	c.setControl(ctl)
	err = c.callGated(fn)
	if isUnauthorized(err) {
		c.a.markOperatorKeyRejected(c.inst, ctl.APIKey)
		return errOperatorKeyRejected
	}
	return err
}

func (c *call) callGated(fn func(ctx context.Context, t headscale.Target) error) error {
	release, err := c.a.gate.acquire(c.ctx(), c.inst, c.a.queueWait)
	if err != nil {
		return err
	}
	defer release()
	return fn(c.ctx(), c.target)
}

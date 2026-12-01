package worker

import (
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/joblog"
)

// ジョブのログで伏せる値の登録（モジュールごとに違う部分）。共通の部分は joblog_shared.go。

// registerStoredSecrets は、このテナントについて STATE_DIR に保存してある秘密（DB と Redis のパスワード、SECRET_KEY、
// API_TOKEN_PEPPER、管理者の初期パスワード）と、カタログのプラグインの設定の中の秘密を、ジョブのログで伏せる値に登録する。
// どの種類のジョブでも、最初に呼ぶ（新しく作った秘密は、作ったところで登録する）。
func (t *task) registerStoredSecrets() {
	if t.rec == nil {
		return
	}
	if sec, err := t.w.Store.LoadSecrets(t.id); err == nil {
		t.rec.AddSecrets(sec.Values()...)
	}
	if a, err := t.w.Store.LoadAdmin(t.id); err == nil {
		t.rec.AddSecrets(a.Password)
	}
	// プラグインの設定の秘密は、カタログにあるすべてのプラグインのものを登録する（reconfigure の巻き戻しで前のプラグインに
	// 戻すときなど、このジョブで頼まれたもの以外のプラグインも動くため）
	if t.w.Catalog != nil {
		for _, p := range t.w.Catalog.Plugins {
			t.rec.AddSecrets(joblog.SecretStrings(p.Config)...)
		}
	}
}

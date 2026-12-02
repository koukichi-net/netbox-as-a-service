package worker

import (
	"go.yaml.in/yaml/v3"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
)

// ジョブのログで伏せる値の登録（モジュールごとに違う部分）。共通の部分は joblog_shared.go。

// apiKeySecrets は運営用の API キーと、その秘密の部分（hskey-api-<接頭辞>- の後ろ）を返す。
func apiKeySecrets(key string) []string {
	if m := apiKeyRe.FindStringSubmatch(key); m != nil {
		return []string{key, key[len(m[1])+1:]}
	}
	return []string{key}
}

// registerStoredSecrets は、このテナントについて分かっている秘密（STATE_DIR に保存した運営用の API キーと、保存してある
// config.yaml と job の user_config に入っている利用者の値：OIDC のクライアントシークレットなど）を、ジョブのログで伏せる値に登録する。
// どの種類のジョブでも、最初に呼ぶ（新しく作った API キーは、作ったところで登録する）。noise などの鍵は Headscale が
// コンテナの中で作り、provisioner は値を知らないので、形（privkey:…）で伏せる。
func (t *task) registerStoredSecrets() {
	if t.rec == nil {
		return
	}
	if k, err := t.w.Store.LoadAPIKey(t.id); err == nil {
		t.rec.AddSecrets(apiKeySecrets(k.Key)...)
	}
	// reconfigure の巻き戻しでは、前の config.yaml（前のクライアントシークレット）で起動し直す
	t.rec.AddUserSecrets(t.storedConfigSecrets()...)
	// 利用者が決める値は、外から来た行にだけ掛ける（8 文字以上。joblog.Recorder.AddUserSecrets）
	if user, err := stack.ParseUserConfig(t.job.Instance.UserConfig); err == nil {
		t.rec.AddUserSecrets(stack.SecretValues(user)...)
		t.rec.AddUserSecrets(joblog.SecretStrings(user)...)
	}
}

// storedConfigSecrets は、保存してある config.yaml の中の利用者の秘密（名前に secret などを含むキーの値）を返す。
func (t *task) storedConfigSecrets() []string {
	body, err := t.w.Store.ReadConfig(t.id)
	if err != nil {
		return nil
	}
	var doc any
	if yaml.Unmarshal(body, &doc) != nil {
		return nil
	}
	return joblog.SecretStrings(doc)
}

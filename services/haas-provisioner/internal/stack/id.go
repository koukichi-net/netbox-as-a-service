// Package stack はテナントごとの Headscale（compose ファイル、config.yaml、Traefik 設定、状態）を扱う。
//
// 名前はすべて haas で始める（docs/haas-design.md 2.1）。NaaS の provisioner と同じ Docker ホスト、同じ
// edge-dynamic を使うので、同じ ID のテナントがあっても名前もラベルもぶつからないようにする。
package stack

import (
	"fmt"
	"regexp"
)

// headscale_id の規則（docs/haas-design.md 5.1。NaaS の netbox_id と同じ）。haas-tenant でも検査済みだが、
// ファイル名やプロジェクト名、コマンドの引数に使う前にここでも必ず検査する。
var headscaleIDRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func ValidateHeadscaleID(id string) error {
	if len(id) < 3 || len(id) > 30 || !headscaleIDRe.MatchString(id) {
		return fmt.Errorf("invalid headscale_id %q", id)
	}
	return nil
}

const (
	// TenantLabel はテナントのコンテナ、網、ボリュームに付けるラベル（値は headscale_id）。
	// NaaS は io.naas.tenant を使うので、掃除の処理が互いのものに触れない
	TenantLabel = "io.haas.tenant"
	// ConfigHashLabel は config.yaml の中身の sha256。変わると compose がコンテナを作り直す
	ConfigHashLabel = "io.haas.config-sha256"

	// HeadscaleService と HeadscalePort は compose のサービス名と Headscale の待ち受け（listen_addr）
	HeadscaleService = "headscale"
	HeadscalePort    = 8080
	// HeadscaleUID はイメージの nonroot ユーザー（distroless の uid/gid 65532）
	HeadscaleUID = 65532

	// HealthPath は Headscale の生存確認の経路（DB に届けば 200 {"status":"pass"}）
	HealthPath = "/health"
)

// ProjectName は compose のプロジェクト名。
func ProjectName(id string) string { return "haas-t-" + id }

// EdgeAlias は haas-tenant-edge 網での headscale の別名（Traefik と haas-control がつなぐ）。
func EdgeAlias(id string) string { return "haas-t-" + id + "-headscale" }

// RouterName は Traefik のルーターとサービスの名前。
func RouterName(id string) string { return "haas-tenant-" + id }

// TraefikFileName は TRAEFIK_DYNAMIC_DIR に置くファイルの名前。NaaS の tenant-<id>.yml とはぶつからない。
func TraefikFileName(id string) string { return "haas-tenant-" + id + ".yml" }

// ConfigSubpath は STATE_VOLUME の中での、テナントの設定のディレクトリ（compose の volume.subpath）。
// STATE_DIR は STATE_VOLUME の根をマウントしたものであること。
func ConfigSubpath(id string) string { return id + "/" + configDir }

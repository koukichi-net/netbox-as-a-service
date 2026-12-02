package web

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// Flash は処理のあとに一度だけ出すお知らせ。Cookie には決まったコードだけを入れる。
type Flash struct {
	Kind string // ok / error
	Text string
	Code string // flashTexts のキー（画面の data-flash に出し、試験で使う）
}

type flashText struct{ Kind, Text string }

var flashTexts = map[string]flashText{
	"signed_out":           {"ok", "ログアウトしました"},
	"requested":            {"ok", "%s の申請を受け付けました。承認されるとメールでお知らせします"},
	"plugins_updated":      {"ok", "プラグインの変更を受け付けました。反映まで数分かかります"},
	"mcp_updated":          {"ok", "MCP サーバーの変更を受け付けました。反映まで数分かかります"},
	"config_updated":       {"ok", "変更を受け付けました。反映まで数分かかります"},
	"deleting":             {"ok", "%s の削除を受け付けました"},
	"withdrawn":            {"ok", "%s の申請を取り下げました"},
	"approved":             {"ok", "%s を承認しました。構築を始めます"},
	"rejected":             {"ok", "%s を却下しました。申請者にメールで知らせます"},
	"retried":              {"ok", "%s の再試行を受け付けました"},
	"user_disabled":        {"ok", "利用者を無効にしました"},
	"user_enabled":         {"ok", "利用者を有効に戻しました"},
	"admin_granted":        {"ok", "管理者にしました"},
	"admin_revoked":        {"ok", "管理者から外しました"},
	"invalid_state":        {"error", "いまの状態ではこの操作はできません。状態を確かめてください"},
	"self_disable":         {"error", "自分自身は無効にできません"},
	"self_revoke":          {"error", "自分自身は管理者から外せません"},
	"last_admin":           {"error", "最後の管理者は、管理者から外したり無効にしたりできません。先にほかの人を管理者にしてください"},
	"reason_required":      {"error", "却下の理由を入力してください"},
	"capacity_exceeded":    {"error", "全体の稼働数が上限に達しているため、承認できません。削除などで空きができてから承認してください"},
	"forbidden":            {"error", "この操作は許可されていません"},
	"extended":             {"ok", "有効期限を %s まで延長しました"},
	"extend_not_available": {"error", "まだ延長できません。延長できるのは、有効期限が近づいてからです"},
	"restarting":           {"ok", "再起動を始めました"},
	// HaaS（Headscale）の操作。Headscale の API ですぐに反映するもの（設定の変更だけは再起動で反映する）。
	"hs_user_created":     {"ok", "ユーザーを作りました"},
	"hs_user_renamed":     {"ok", "ユーザーの名前を変えました"},
	"hs_user_deleted":     {"ok", "ユーザーを削除しました"},
	"hs_node_registered":  {"ok", "端末を登録しました"},
	"hs_node_renamed":     {"ok", "端末の名前を変えました"},
	"hs_node_tags":        {"ok", "端末のタグを変えました"},
	"hs_node_expired":     {"ok", "端末を失効させました。もう一度ログインするまで、この端末はつながりません"},
	"hs_node_deleted":     {"ok", "端末を削除しました"},
	"hs_key_expired":      {"ok", "認証キーを失効させました"},
	"hs_key_deleted":      {"ok", "認証キーを削除しました"},
	"hs_apikey_expired":   {"ok", "API キーを失効させました"},
	"hs_apikey_deleted":   {"ok", "API キーを削除しました"},
	"hs_acl_saved":        {"ok", "ACL を保存しました。すぐに反映されます"},
	"hs_settings_updated": {"ok", "設定の変更を受け付けました。Headscale を再起動して反映します。数十秒かかります"},
	"hs_settings_same":    {"ok", "いまの設定と同じため、変更はありません"},
	"hs_repair_requested": {"ok", "接続を直すため、Headscale を作り直しています。数十秒かかります"},
	"hs_too_many":         {"error", "設定の変更か作り直しを受け付けたばかりです。少し待ってから、もう一度お試しください"},
	// %s は待つ秒数。画面では WaitDuration で「30 秒」「2 分」「24 時間」にする（popFlash）
	"hs_too_many_wait": {"error", "設定の変更か作り直しを受け付けたばかりです。あと %sほど待ってから、もう一度お試しください"},

	// 経路の承認と取り消し（端末ごと）。%s は経路（10.30.0.0/24）か端末の名前（出口ノード）。
	"hs_node_routes_approved":     {"ok", "%s を承認しました"},
	"hs_node_routes_unapproved":   {"ok", "%s の承認を取り消しました"},
	"hs_node_exit_approved":       {"ok", "%s を出口ノードとして承認しました"},
	"hs_node_exit_unapproved":     {"ok", "%s の出口ノードの承認を取り消しました"},
	"hs_node_routes_approved_all": {"ok", "承認待ちを %s 件承認しました"},
	// 変えるものが無かったとき（ほかの画面で、すでに承認・取り消しをしていた）
	"hs_node_routes_already_approved":   {"ok", "%s はすでに承認されています"},
	"hs_node_routes_already_unapproved": {"ok", "%s の承認はすでに取り消されています"},
	"hs_node_exit_already_approved":     {"ok", "%s はすでに出口ノードとして承認されています"},
	"hs_node_exit_already_unapproved":   {"ok", "%s の出口ノードの承認はすでに取り消されています"},
	// 「すべて承認する」の途中で、インスタンスが稼働中でなくなった
	"hs_node_routes_approve_stopped": {"error", "承認待ちを %s 件承認したところで止まりました。いまの状態ではこの操作はできません。状態を確かめてください"},

	// ログインが切れた状態で送られた操作。ログインし直したあとの元の画面で出す。
	// _draft は入力を預かって戻したとき（KeepForm。申請の画面だけで使う）。
	"session_expired":       {"error", "ログインが切れていたため、操作は行われていません。もう一度お試しください"},
	"session_expired_draft": {"error", "ログインが切れていたため、申請は行われていません。入力した内容を戻しました。確かめてから、もう一度申請してください"},
	// HaaS の申請の画面は、設定ファイル（クライアントシークレットが入りうる）を預からない。
	"session_expired_draft_haas": {"error", "ログインが切れていたため、申請は行われていません。Headscale ID と運営への連絡は入力欄に戻しました。設定ファイルは預からないので、取り込む場合はもう一度貼り付けてください"},
}

// longFlash は、auth の画面（ログアウトの確認、ログイン）を経て戻ってくるので長めに残すお知らせ。
var longFlash = map[string]bool{"signed_out": true, "session_expired": true, "session_expired_draft": true, "session_expired_draft_haas": true}

var flashArgRe = regexp.MustCompile(`^[a-z0-9-]{1,30}$`)

// flashRouteArgRe は、経路のお知らせに添える値（CIDR か、63 文字までの端末の名前）。
var flashRouteArgRe = regexp.MustCompile(`^[a-z0-9.:/-]{1,63}$`)

var flashRouteCodes = map[string]bool{"hs_node_routes_approved": true, "hs_node_routes_unapproved": true, "hs_node_exit_approved": true, "hs_node_exit_unapproved": true,
	"hs_node_routes_already_approved": true, "hs_node_routes_already_unapproved": true, "hs_node_exit_already_approved": true, "hs_node_exit_already_unapproved": true}

// argOK は、code のお知らせに arg を添えてよいか。
func argOK(code, arg string) bool {
	if flashRouteCodes[code] {
		return flashRouteArgRe.MatchString(arg)
	}
	return flashArgRe.MatchString(arg)
}

var flashDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// SetFlash は次の画面で出すお知らせを予約する。arg は netbox_id など。
func (s *Server) SetFlash(w http.ResponseWriter, code, arg string) {
	if _, ok := flashTexts[code]; !ok {
		return
	}
	v := code
	if arg != "" && argOK(code, arg) {
		v += "." + arg
	}
	maxAge := 60
	if longFlash[code] {
		maxAge = 600
	}
	http.SetCookie(w, s.cookie(s.flashCookie, v, maxAge, time.Time{}))
}

// FlashExtended は延長のあとのお知らせ（新しい期限の日付を添える）を予約する。
func (s *Server) FlashExtended(w http.ResponseWriter, got *api.Instance) {
	arg := ""
	if got != nil && got.ExpiresAt != nil {
		arg = got.ExpiresAt.In(jst).Format("2006-01-02")
	}
	s.SetFlash(w, "extended", arg)
}

func (s *Server) popFlash(w http.ResponseWriter, r *http.Request) *Flash {
	c, err := r.Cookie(s.flashCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	s.clearCookie(w, s.flashCookie)
	code, arg, _ := strings.Cut(c.Value, ".")
	t, ok := flashTexts[code]
	if !ok {
		return nil
	}
	f := Flash{Kind: t.Kind, Text: t.Text, Code: code}
	if code == "extended" {
		// 引数は日本時間の日付（2027-01-27）。画面では「2027年1月27日」にする。
		if t, err := time.ParseInLocation("2006-01-02", arg, jst); err == nil && flashDateRe.MatchString(arg) {
			f.Text = strings.Replace(f.Text, "%s", JPDate(t), 1)
		} else {
			f.Text = "有効期限を延長しました"
		}
		return &f
	}
	if code == "hs_too_many_wait" {
		// 引数は待つ秒数。分・時間に直す。読めなければ秒数を出さない文（hs_too_many）にする
		if n, err := strconv.Atoi(arg); err == nil && argOK(code, arg) && WaitDuration(n) != "" {
			f.Text = strings.Replace(f.Text, "%s", WaitDuration(n), 1)
		} else {
			f.Text = flashTexts["hs_too_many"].Text
		}
		return &f
	}
	if strings.Contains(f.Text, "%s") {
		if argOK(code, arg) {
			f.Text = strings.Replace(f.Text, "%s", arg, 1)
		} else {
			f.Text = strings.NewReplacer("%s の", "", "%s を", "", "%s は", "", " %s 件", "").Replace(f.Text)
		}
	}
	return &f
}

package web

import (
	"net/http"
	"regexp"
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
	// ログインが切れた状態で送られた操作。ログインし直したあとの元の画面で出す。
	// _draft は入力を預かって戻したとき（KeepForm。申請の画面だけで使う）。
	"session_expired":       {"error", "ログインが切れていたため、操作は行われていません。もう一度お試しください"},
	"session_expired_draft": {"error", "ログインが切れていたため、申請は行われていません。入力した内容を戻しました。確かめてから、もう一度申請してください"},
}

// longFlash は、auth の画面（ログアウトの確認、ログイン）を経て戻ってくるので長めに残すお知らせ。
var longFlash = map[string]bool{"signed_out": true, "session_expired": true, "session_expired_draft": true}

var flashArgRe = regexp.MustCompile(`^[a-z0-9-]{1,30}$`)

var flashDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// SetFlash は次の画面で出すお知らせを予約する。arg は netbox_id など。
func (s *Server) SetFlash(w http.ResponseWriter, code, arg string) {
	if _, ok := flashTexts[code]; !ok {
		return
	}
	v := code
	if arg != "" && flashArgRe.MatchString(arg) {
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
	if strings.Contains(f.Text, "%s") {
		if flashArgRe.MatchString(arg) {
			f.Text = strings.Replace(f.Text, "%s", arg, 1)
		} else {
			f.Text = strings.NewReplacer("%s の", "", "%s を", "").Replace(f.Text)
		}
	}
	return &f
}

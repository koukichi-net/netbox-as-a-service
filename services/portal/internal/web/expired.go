package web

import (
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"
)

// ログインが切れた状態で状態を変える POST が届いたときの扱い。
// 操作は行わず、ログインし直したあとに元の画面でお知らせを出す（flash と next）。POST の内容は再実行しない。
// KeepForm を付けた経路（申請の画面）だけは、入力した値を短命の暗号化 Cookie に入れて、ログイン後の同じ画面に戻す。

// draftTTL は入力を預かる時間（ログイン前の状態の Cookie と同じ）。
const draftTTL = 10 * time.Minute

const (
	// maxDraftRunes は預かる値 1 つの長さの上限（運営への連絡の上限と同じ）。
	maxDraftRunes = 500
	// maxDraftValues は 1 つの項目で預かる値の数の上限。
	maxDraftValues = 50
)

// formDraft は預かった入力。Path は戻す画面。
type formDraft struct {
	Path    string              `json:"p"`
	Values  map[string][]string `json:"v"`
	Expires int64               `json:"exp"`
}

// expiredPost はログインが切れていた POST への応答。
// 別のサイトから送られた（同じオリジンだと確かめられない）ときは、お知らせも入力も残さずにログインへ送るだけにする。
func (s *Server) expiredPost(w http.ResponseWriter, r *http.Request, keep []string, maxBody int64) {
	if !sameOrigin(r) {
		Redirect(w, r, "/login")
		return
	}
	// 本文の上限は、その経路で受け付ける大きさにそろえる（MaxBody。小さいと、大きな申請の入力を読めずに捨ててしまう）
	if maxBody <= 0 {
		maxBody = DefaultMaxBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	parsed := r.ParseForm() == nil // 読めなければ、back も入力も無いものとして続ける
	back, code := s.backPage(r), "session_expired"
	if len(keep) > 0 {
		// 入力を預かる画面（申請の画面）は、送信した画面そのものに戻す。
		// 本文を読めなかったときは何も預からず、「入力を戻した」とは言わない。
		back = r.URL.Path
		if parsed && s.saveDraft(w, r, back, keep) {
			code = "session_expired_draft"
			if s.Product == ProductHaaS {
				code = "session_expired_draft_haas"
			}
		}
	}
	s.SetFlash(w, code, "")
	s.Logger.Info("ログインが切れていたため、操作を行いませんでした", "method", r.Method, "path", r.URL.Path)
	to := "/login"
	if back != s.home() {
		to += "?next=" + url.QueryEscape(back)
	}
	Redirect(w, r, to)
}

// sameOrigin は、要求が自分の画面から送られたことを Origin・Referer・Sec-Fetch-Site で確かめる。
func sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		return err == nil && u.Host == r.Host
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		u, err := url.Parse(ref)
		return err == nil && u.Host == r.Host
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

// backPage はお知らせを出す元の画面。送信した画面（Referer）が自分の画面ならそこへ、
// 無ければフォームの back（管理者ポータルの操作の戻り先）へ戻す。
func (s *Server) backPage(r *http.Request) string {
	if ref := r.Header.Get("Referer"); ref != "" {
		if u, err := url.Parse(ref); err == nil && u.Host == r.Host {
			if next := SafeNext(u.RequestURI()); next != "" {
				return next
			}
		}
	}
	if next := SafeNext(r.PostForm.Get("back")); next != "" {
		return next
	}
	return s.home()
}

// saveDraft は keep の項目の値を暗号化して Cookie に入れる。入らない（大きすぎる・読めない）ときは false。
func (s *Server) saveDraft(w http.ResponseWriter, r *http.Request, path string, keep []string) bool {
	d := formDraft{Path: path, Values: map[string][]string{}, Expires: s.now().Add(draftTTL).Unix()}
	for _, k := range keep {
		vals := r.PostForm[k]
		if len(vals) > maxDraftValues {
			vals = vals[:maxDraftValues]
		}
		for _, v := range vals {
			d.Values[k] = append(d.Values[k], truncateRunes(v, maxDraftRunes))
		}
	}
	val, err := s.draftSealer.seal(s.draftCookie, d)
	if err != nil || len(val) > maxCookieValue {
		s.Logger.Warn("入力を預かれませんでした", "path", path, "bytes", len(val), "err", err)
		return false
	}
	http.SetCookie(w, s.cookie(s.draftCookie, val, int(draftTTL/time.Second), time.Time{}))
	return true
}

// PopDraft は、この画面に戻すために預かった入力を取り出して消す。無ければ nil。
// 値は入力欄の初期値にだけ使う（エスケープはテンプレートに任せる）。
func (s *Server) PopDraft(w http.ResponseWriter, r *http.Request) url.Values {
	c, err := r.Cookie(s.draftCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	s.clearCookie(w, s.draftCookie)
	var d formDraft
	if err := s.draftSealer.open(s.draftCookie, c.Value, &d); err != nil {
		return nil
	}
	if d.Path != r.URL.Path || s.now().Unix() >= d.Expires {
		return nil
	}
	return url.Values(d.Values)
}

func truncateRunes(v string, n int) string {
	if utf8.RuneCountInString(v) <= n {
		return v
	}
	return string([]rune(v)[:n])
}

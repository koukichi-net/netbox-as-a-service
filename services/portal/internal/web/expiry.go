package web

import (
	"fmt"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// strongDays は、残りがこの日数以下になったら強く知らせる。
const strongDays = 3

// Expiry は有効期限の表示に使う値。日数と延長できる時刻は tenant がインスタンスごとに返す値を使う。
type Expiry struct {
	At       time.Time
	Date     string // 2027年1月27日
	DaysLeft int    // 日本時間の日付で数えた残りの日数（0 は今日まで）
	Expired  bool
	Tone     string // "" / warn（延長できる時期）/ bad（残りわずか）
	// ExtendDays は 1 回の延長で延びる日数、NewDate は延長したあとの期限（日数が分からなければ 0 と空）。
	ExtendDays int
	NewDate    string
	// From は延長できるようになる日時（「2027年1月2日 16時」。tenant は時刻で判定するので、時の単位に切り上げる）。
	// Open は、その時刻を過ぎているか。
	From string
	Open bool
}

// JPDate は日本時間の「2027年1月27日」にする。
func JPDate(t time.Time) string {
	t = t.In(jst)
	return fmt.Sprintf("%d年%d月%d日", t.Year(), int(t.Month()), t.Day())
}

// JPDateHour は日本時間の「2027年1月27日 16時」にする。端数の分は次の時に切り上げる（その時刻からは必ず操作できる）。
func JPDateHour(t time.Time) string {
	t = t.In(jst)
	h := t.Truncate(time.Hour)
	if h.Before(t) {
		h = h.Add(time.Hour)
	}
	return fmt.Sprintf("%s %d時", JPDate(h), h.Hour())
}

func dayStart(t time.Time) time.Time {
	t = t.In(jst)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, jst)
}

// ExpiryOf は有効期限の表示を作る。期限が無ければ nil。
func (s *Server) ExpiryOf(i api.Instance) *Expiry {
	if i.ExpiresAt == nil {
		return nil
	}
	now := s.now()
	e := &Expiry{At: *i.ExpiresAt, Date: JPDate(*i.ExpiresAt), ExtendDays: i.ExtendDays}
	e.DaysLeft = int(dayStart(*i.ExpiresAt).Sub(dayStart(now)).Hours()+12) / 24
	e.Expired = !now.Before(*i.ExpiresAt)
	if i.ExtendableFrom != nil {
		e.From = JPDateHour(*i.ExtendableFrom)
		e.Open = !now.Before(*i.ExtendableFrom)
	}
	switch {
	case e.Expired || e.DaysLeft <= strongDays:
		e.Tone = "bad"
	case e.Open || i.Extendable:
		e.Tone = "warn"
	}
	if i.ExtendDays > 0 {
		e.NewDate = JPDate(i.ExpiresAt.AddDate(0, 0, i.ExtendDays))
	}
	return e
}

// ExpiredDeletion は、有効期限が切れて削除されたものかどうかを返す（tenant の delete_reason で判定する）。
func ExpiredDeletion(i api.Instance) bool {
	return i.Status == api.StatusDeleted && i.DeleteReason == api.DeleteReasonExpired
}

// ShowsExpiry は有効期限の欄を出す状態か（削除中・削除済みでは出さない）。
func ShowsExpiry(i api.Instance) bool {
	return i.ExpiresAt != nil && i.Status != api.StatusDeleting && i.Status != api.StatusDeleted
}

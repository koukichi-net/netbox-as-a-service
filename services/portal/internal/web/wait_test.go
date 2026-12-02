package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWaitDuration(t *testing.T) {
	for in, want := range map[int]string{
		-1: "", 0: "", 1: "1 秒", 30: "30 秒", 59: "59 秒", 60: "1 分", 61: "2 分", 90: "2 分",
		3600: "60 分", 3601: "2 時間", 7200: "2 時間", 86400: "24 時間",
	} {
		if got := WaitDuration(in); got != want {
			t.Errorf("WaitDuration(%d) = %q, want %q", in, got, want)
		}
	}
}

// hs_too_many_wait のお知らせは、Cookie の秒数を分・時間に直して出す。読めなければ秒数の無い文にする。
func TestTooManyWaitFlash(t *testing.T) {
	s := &Server{flashCookie: "f"}
	for arg, want := range map[string]string{
		"30":    "設定の変更か作り直しを受け付けたばかりです。あと 30 秒ほど待ってから、もう一度お試しください",
		"120":   "設定の変更か作り直しを受け付けたばかりです。あと 2 分ほど待ってから、もう一度お試しください",
		"86400": "設定の変更か作り直しを受け付けたばかりです。あと 24 時間ほど待ってから、もう一度お試しください",
		"0":     flashTexts["hs_too_many"].Text,
		"x":     flashTexts["hs_too_many"].Text,
		"":      flashTexts["hs_too_many"].Text,
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		v := "hs_too_many_wait"
		if arg != "" {
			v += "." + arg
		}
		r.AddCookie(&http.Cookie{Name: "f", Value: v})
		f := s.popFlash(httptest.NewRecorder(), r)
		if f == nil || f.Text != want || f.Code != "hs_too_many_wait" {
			t.Errorf("%q: %+v", arg, f)
		}
	}
}

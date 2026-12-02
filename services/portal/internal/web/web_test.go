package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

func TestSafeNext(t *testing.T) {
	ok := []string{"/instances", "/instances/01J?x=1", "/account#pw"}
	ng := []string{"", "https://evil.example/", "//evil.example", "/\\evil.example", "javascript:alert(1)",
		"/login", "/logout?x", "/auth/callback?code=x", "instances", "/a\nb", "/a\\b", "http:/x"}
	for _, s := range ok {
		if SafeNext(s) != s {
			t.Errorf("SafeNext(%q) should pass", s)
		}
	}
	for _, s := range ng {
		if SafeNext(s) != "" {
			t.Errorf("SafeNext(%q) = %q, want empty", s, SafeNext(s))
		}
	}
}

func TestNetboxIDProblem(t *testing.T) {
	cases := map[string]string{
		"lab-tokyo": "", "abc": "", "a1-b2-c3": "", "ab": "invalid_format", "-abc": "invalid_format",
		"abc-": "invalid_format", "a--b": "invalid_format", "ABC": "invalid_format", "a_b": "invalid_format",
		"admin": "reserved", "ns1": "reserved", "": "empty",
		"abcdefghijabcdefghijabcdefghij": "", "abcdefghijabcdefghijabcdefghijk": "invalid_format",
	}
	for in, want := range cases {
		if got := NetboxIDProblem(in); got != want {
			t.Errorf("NetboxIDProblem(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHops(t *testing.T) {
	h := HopsFor(api.Instance{Status: "provisioning"})
	if len(h) != 4 || h[1].State != "done" || h[2].State != "current" || h[2].Tone != "busy" || h[3].State != "todo" {
		t.Errorf("provisioning: %+v", h)
	}
	if h := HopsFor(api.Instance{Status: "rejected"}); h[1].Label != "却下" || h[1].Tone != "bad" {
		t.Errorf("rejected: %+v", h)
	}
	if HopsFor(api.Instance{Status: "running"}) != nil {
		t.Error("running has no hops")
	}
	// failed は失敗したジョブの種類で段階を変える。種類が分からなければ出さない
	labels := func(hs []Hop) string {
		var out []string
		for _, h := range hs {
			out = append(out, h.Label+"/"+h.State)
		}
		return strings.Join(out, " ")
	}
	cases := map[string]string{
		"provision":   "申請/done 承認/done 構築/current 稼働/todo",
		"reconfigure": "変更の受付/done 変更/current 稼働/todo",
		"destroy":     "削除の受付/done 削除/current 完了/todo",
		"restart":     "再起動の受付/done 再起動/current 稼働/todo",
		"":            "",
	}
	for job, want := range cases {
		if got := labels(HopsFor(api.Instance{Status: "failed", FailedJobType: job})); got != want {
			t.Errorf("failed %q: %q, want %q", job, got, want)
		}
	}
}

func TestFieldMessage(t *testing.T) {
	if fieldMessage("plugins", "unknown plugin") != "選んだプラグインを確認してください" {
		t.Error("english message should be replaced")
	}
	if fieldMessage("note", "長すぎます") != "長すぎます" {
		t.Error("japanese message should pass through")
	}
	if got := fieldMessage("owner_email", "メールアドレスの形式が正しくありません"); !strings.Contains(got, "アカウントの画面") {
		t.Errorf("owner_email: %q", got)
	}
}

// 画面に出す場所のない項目のエラーは、黙って消さずにフォーム全体のメッセージへ移す。
func TestFormFoldsHiddenFieldErrors(t *testing.T) {
	f := NewForm(nil).Show("netbox_id")
	f.Fail("netbox_id", "使えません")
	f.Fail("owner_email", "形式が違います")
	f.Fail("zzz_new_field", "だめです")
	f.foldHidden()
	if f.Err("netbox_id") != "使えません" || f.Err("owner_email") != "" {
		t.Errorf("errors: %v", f.Errors)
	}
	if f.Message == "" || f.Code != "validation_failed" || len(f.Details) != 2 ||
		f.Details[0] != "アカウントのメールアドレス：形式が違います" || !strings.Contains(f.Details[1], "zzz_new_field") {
		t.Errorf("folded: %q %q %v", f.Message, f.Code, f.Details)
	}
	// Show を呼ばない画面では、すべての項目のエラーをまとめて出す
	g := NewForm(nil)
	g.Message = "処理できませんでした"
	g.Fail("plugins", "x")
	g.foldHidden()
	if g.Message != "処理できませんでした" || len(g.Details) != 1 {
		t.Errorf("no show: %q %v", g.Message, g.Details)
	}
}

func TestEventLabelUsesJobType(t *testing.T) {
	ev := func(typ, detail string) api.Event { return api.Event{Type: typ, Detail: json.RawMessage(detail)} }
	cases := []struct {
		e    api.Event
		want string
	}{
		{ev("requested", `{"netbox_id":"x"}`), "申請"},
		{ev("job_started", `{"job_type":"provision"}`), "構築開始"},
		{ev("job_succeeded", `{"job_type":"provision","netbox_version":"4.4.0"}`), "構築完了"},
		{ev("job_started", `{"job_type":"reconfigure"}`), "変更開始"},
		{ev("job_succeeded", `{"job_type":"reconfigure"}`), "変更完了"},
		{ev("job_started", `{"job_type":"destroy"}`), "削除開始"},
		{ev("job_failed", `{"job_type":"provision"}`), "構築に失敗"},
		{ev("job_failed", `{"job_type":"reconfigure"}`), "変更に失敗"},
		{ev("restart_requested", `{"from":"running","to":"updating"}`), "再起動の受付"},
		{ev("job_started", `{"job_type":"restart"}`), "再起動開始"},
		{ev("job_succeeded", `{"job_type":"restart"}`), "再起動完了"},
		{ev("job_failed", `{"job_type":"restart"}`), "再起動に失敗"},
		{ev("job_failed", `{}`), "失敗"},
		{ev("job_released", `{"job_type":"provision"}`), "処理の中断（あとで再開）"},
		{ev("job_started", `{}`), "ジョブ開始"},
		{ev("deleted", ``), "削除完了"},
	}
	for _, c := range cases {
		if got := EventLabel(c.e); got != c.want {
			t.Errorf("EventLabel(%s %s) = %q, want %q", c.e.Type, c.e.Detail, got, c.want)
		}
	}
}

func TestSealer(t *testing.T) {
	s1, _ := newSealer([]byte("k0123456789abcdef0123456789abcdef"), "user/session")
	s2, _ := newSealer([]byte("k0123456789abcdef0123456789abcdef"), "user/login")
	v, err := s1.seal("naas_session", session{AccessToken: "at", Subject: "u1", Expires: 1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(v, "at") && strings.Contains(v, "u1") {
		t.Error("not encrypted?")
	}
	var got session
	if err := s1.open("naas_session", v, &got); err != nil || got.Subject != "u1" {
		t.Fatalf("open: %v %+v", err, got)
	}
	if s1.open("naas_login", v, &got) == nil {
		t.Error("opened under another cookie name")
	}
	if s2.open("naas_session", v, &got) == nil {
		t.Error("opened with a key for another purpose")
	}
	if s1.open("naas_session", v[:len(v)-2]+"AA", &got) == nil {
		t.Error("opened a tampered value")
	}
}

func TestPollSigIncludesQueue(t *testing.T) {
	one, two := 1, 2
	a := PollSig([]api.Instance{{ID: "x", Status: "approved", QueuePosition: &two}})
	b := PollSig([]api.Instance{{ID: "x", Status: "approved", QueuePosition: &one}})
	c := PollSig([]api.Instance{{ID: "x", Status: "approved"}})
	if a == b || b == c {
		t.Errorf("sigs: %q %q %q", a, b, c)
	}
	if Queued(api.Instance{Status: "running", QueuePosition: &one}) != 0 {
		t.Error("running instance should not be queued")
	}
	if st := InstanceStatus(api.Instance{Status: "deleting", QueuePosition: &one}); st.Label != "削除の順番待ち" || st.Tone != "wait" {
		t.Errorf("deleting queued: %+v", st)
	}
}

func TestExpiryOf(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, jst) // 日本時間の午後 3 時
	s := &Server{Options: Options{Now: func() time.Time { return now }}}
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	day := 24 * time.Hour
	// tenant と同じく、延長できるようになる時刻は期限の 10 日前
	inst := func(exp *time.Time) api.Instance {
		from := exp.Add(-10 * day)
		return api.Instance{Status: "running", ExpiresAt: exp, ExtendableFrom: &from, Extendable: !now.Before(from),
			ExtendDays: 30, ExtendWindowDays: 10}
	}
	cases := []struct {
		exp  *time.Time
		left int
		tone string
	}{
		{at(45 * day), 45, ""},
		{at(10*day - time.Minute), 10, "warn"}, // 延長できる時刻を 1 分過ぎた
		{at(10*day + time.Minute), 10, ""},     // 同じ日付でも、延長できる時刻の前は注意を出さない
		{at(10*day + 10*time.Hour), 11, ""},
		{at(4 * day), 4, "warn"},
		{at(3 * day), 3, "bad"},
		{at(time.Hour), 0, "bad"},
		{at(-time.Hour), 0, "bad"},
	}
	for _, c := range cases {
		e := s.ExpiryOf(inst(c.exp))
		if e.DaysLeft != c.left || e.Tone != c.tone {
			t.Errorf("%s: left=%d tone=%q, want %d %q", c.exp.In(jst), e.DaysLeft, e.Tone, c.left, c.tone)
		}
	}
	e := s.ExpiryOf(inst(at(45*day + 20*time.Minute)))
	if e.Date != "2027年1月12日" || e.NewDate != "2027年2月11日" || e.From != "2027年1月2日 16時" || e.Open || e.ExtendDays != 30 {
		t.Errorf("dates: %+v", e)
	}
	// ちょうどの時刻は切り上げない。日付をまたぐ切り上げ
	if got := JPDateHour(time.Date(2027, 1, 2, 16, 0, 0, 0, jst)); got != "2027年1月2日 16時" {
		t.Errorf("exact hour: %q", got)
	}
	if got := JPDateHour(time.Date(2027, 1, 2, 23, 30, 0, 0, jst)); got != "2027年1月3日 0時" {
		t.Errorf("midnight: %q", got)
	}
	if !s.ExpiryOf(inst(at(-time.Hour))).Expired {
		t.Error("should be expired")
	}
	if s.ExpiryOf(api.Instance{}) != nil {
		t.Error("no expiry should be nil")
	}
	// 日数が分からなければ（古い tenant）、延長後の日付は出さない
	if e := s.ExpiryOf(api.Instance{ExpiresAt: at(day)}); e.NewDate != "" || e.From != "" {
		t.Errorf("unknown days: %+v", e)
	}
	// 期限切れの削除は delete_reason で判定する（更新日時からは推測しない）
	if !ExpiredDeletion(api.Instance{Status: "deleted", DeleteReason: "expired"}) ||
		ExpiredDeletion(api.Instance{Status: "deleted", DeleteReason: "user", ExpiresAt: at(-day), UpdatedAt: now}) ||
		ExpiredDeletion(api.Instance{Status: "deleting", DeleteReason: "expired"}) {
		t.Error("ExpiredDeletion")
	}
}

func TestEventLabelsForNewEvents(t *testing.T) {
	for typ, want := range map[string]string{"reconfigure_rolled_back": "変更の巻き戻し", "extended": "有効期限の延長", "expired": "有効期限切れ"} {
		if got := EventLabel(api.Event{Type: typ}); got != want {
			t.Errorf("%s: %q", typ, got)
		}
	}
}

func TestRestartWaitMinutes(t *testing.T) {
	for s, want := range map[int]int{-1: 0, 0: 0, 1: 1, 59: 1, 60: 1, 61: 2, 239: 4, 240: 4, 300: 5} {
		if got := RestartWaitMinutes(s); got != want {
			t.Errorf("RestartWaitMinutes(%d) = %d, want %d", s, got, want)
		}
	}
	if got := RestartCooldownMessage(61); got != "前の再起動から時間がたっていません。あと 2 分ほどで再起動できます" {
		t.Errorf("message: %q", got)
	}
	if got := RestartCooldownMessage(0); !strings.Contains(got, "少し待ってから") {
		t.Errorf("message without seconds: %q", got)
	}
	if JobTypeLabel(api.JobRestart) != "再起動" {
		t.Errorf("job type label: %q", JobTypeLabel(api.JobRestart))
	}
}

// updating は active_job_type が restart のときだけ再起動の表示にする。項目の無い古い応答は変更のまま。
func TestRestartingStatus(t *testing.T) {
	one := 1
	cases := []struct {
		i           api.Instance
		label, verb string
		restarting  bool
	}{
		{api.Instance{Status: "updating", ActiveJobType: "restart"}, "再起動中", "再起動", true},
		{api.Instance{Status: "updating", ActiveJobType: "restart", QueuePosition: &one}, "再起動の順番待ち", "再起動", true},
		{api.Instance{Status: "updating", ActiveJobType: "reconfigure"}, "変更中", "変更", false},
		{api.Instance{Status: "updating", QueuePosition: &one}, "変更の順番待ち", "変更", false},
		{api.Instance{Status: "updating"}, "変更中", "変更", false},
		{api.Instance{Status: "running", ActiveJobType: "restart"}, "稼働中", "構築", false},
		{api.Instance{Status: "deleting", ActiveJobType: "destroy", QueuePosition: &one}, "削除の順番待ち", "削除", false},
	}
	for _, c := range cases {
		if got := InstanceStatus(c.i).Label; got != c.label {
			t.Errorf("%+v: label %q, want %q", c.i, got, c.label)
		}
		if got := QueueVerb(c.i); got != c.verb {
			t.Errorf("%+v: verb %q, want %q", c.i, got, c.verb)
		}
		if got := Restarting(c.i); got != c.restarting {
			t.Errorf("%+v: restarting %v", c.i, got)
		}
	}
	if got := RestartCooldownMessage(3601); got != "前の再起動から時間がたっていません。あと 2 時間ほどで再起動できます" {
		t.Errorf("hours: %q", got)
	}
	if got := RestartCooldownMessage(3600); got != "前の再起動から時間がたっていません。あと 60 分ほどで再起動できます" {
		t.Errorf("60 minutes: %q", got)
	}
}

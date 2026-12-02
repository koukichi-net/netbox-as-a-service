package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
)

func TestURL(t *testing.T) {
	cases := []struct {
		scheme, port, want string
	}{
		{"https", "", "https://box.haas.example.com"},
		{"https", "443", "https://box.haas.example.com"},
		{"http", "80", "http://box.haas.example.com"},
		{"http", "8080", "http://box.haas.example.com:8080"},
		{"https", "8443", "https://box.haas.example.com:8443"},
	}
	for _, c := range cases {
		s := New(nil, nil, Config{BaseDomain: "haas.example.com", PublicScheme: c.scheme, PublicPort: c.port})
		if got := s.URL("box"); got != c.want {
			t.Errorf("URL(%s, %s) = %q, want %q", c.scheme, c.port, got, c.want)
		}
		if got := s.FQDN("box"); got != "box.haas.example.com" {
			t.Errorf("FQDN = %q", got)
		}
	}
	s := New(nil, nil, Config{BaseDomain: "haas.example.com"})
	if got := s.InternalURL("box"); got != "http://haas-t-box-headscale:8080" {
		t.Errorf("InternalURL（既定）= %q", got)
	}
	s = New(nil, nil, Config{BaseDomain: "haas.example.com", TenantInternalURLTemplate: "http://hs-%s.internal:9000"})
	if got := s.InternalURL("box"); got != "http://hs-box.internal:9000" {
		t.Errorf("InternalURL = %q", got)
	}
}

func TestAPIKeyPrefix(t *testing.T) {
	secret := strings.Repeat("s", 64)
	for key, want := range map[string]string{
		"hskey-api-AbCdEf_-1234-" + secret: "AbCdEf_-1234",
		"hskey-api-short-" + secret:        "",
		"hskey-api-AbCdEf_-1234":           "",
		"abcdefg.0123456789":               "abcdefg", // 古い形
		"abc.def":                          "",
		"hskey-api-AbCdEf/+1234-" + secret: "", // 接頭辞に使わない文字
		"abc/efg.0123456789":               "",
		"":                                 "",
	} {
		if got := apiKeyPrefixOf(key); got != want {
			t.Errorf("apiKeyPrefixOf(%.30q) = %q, want %q", key, got, want)
		}
	}
	if checkAPIKey("hskey-api-x") != nil || checkAPIKey("a\nb") == nil || checkAPIKey(strings.Repeat("a", 513)) == nil {
		t.Error("checkAPIKey")
	}
}

func TestCheckReadActor(t *testing.T) {
	for _, c := range []struct {
		a        Actor
		required bool
		want     int
	}{
		// admin-portal のトークン：省いてよい。user を付ければ所有者かを見る
		{Actor{}, false, 0},
		{Actor{ID: "u1", Role: RoleUser}, false, 0},
		{Actor{ID: "u2", Role: RoleUser}, false, 403},
		{Actor{ID: "adm", Role: RoleAdmin}, false, 0},
		{Actor{ID: "u1", Role: "root"}, false, 422},
		// それ以外のトークン：actor_id と actor_role=user が必須
		{Actor{}, true, 422},
		{Actor{ID: "u1"}, true, 422},
		{Actor{Role: RoleUser}, true, 422},
		{Actor{ID: "adm", Role: RoleAdmin}, true, 403},
		{Actor{ID: "u2", Role: RoleUser}, true, 403},
		{Actor{ID: " u1 ", Role: RoleUser}, true, 0},
	} {
		if got := apiStatus(checkReadActor(c.a, "u1", c.required)); got != c.want {
			t.Errorf("checkReadActor(%+v, required=%v) = %d, want %d", c.a, c.required, got, c.want)
		}
	}
}

func TestMailKey(t *testing.T) {
	if got := mailKey("01H", tplInstanceExpiring, "1700000000", "3"); got != "haas-tenant:01H:haas_instance_expiring:1700000000:3" {
		t.Errorf("mailKey = %q", got)
	}
	for _, tpl := range []string{tplRequestReceived, tplAdminNewRequest, tplRequestRejected, tplInstanceDeleted,
		tplInstanceExpiring, tplInstanceExtended, tplInstanceExpired} {
		if !strings.HasPrefix(tpl, "haas_") {
			t.Errorf("テンプレート名が haas_ で始まらない: %s", tpl)
		}
	}
}

func TestTimestampJSON(t *testing.T) {
	jst := time.FixedZone("JST", 9*3600)
	b, _ := json.Marshal(ts(time.Date(2026, 1, 2, 12, 0, 0, 123456000, jst)))
	if string(b) != `"2026-01-02T03:00:00Z"` {
		t.Errorf("got %s", b)
	}
}

func TestIDsAreMonotonic(t *testing.T) {
	g := newIDGen()
	now := time.Now()
	prev := ""
	for range 1000 {
		id := g.New(now)
		if len(id) != 26 || id <= prev {
			t.Fatalf("ID が単調に増えない: %s <= %s", id, prev)
		}
		prev = id
	}
}

func TestValidEmail(t *testing.T) {
	for e, want := range map[string]bool{
		"a@b.c": true, "a@b": true, "": false, "a": false, "@b": false, "a@": false, "a b@c": false, "a@b@c": false,
	} {
		if validEmail(e) != want {
			t.Errorf("validEmail(%q) != %v", e, want)
		}
	}
}

func TestEscapeLike(t *testing.T) {
	if got := escapeLike(`a%b_c\d`); got != `a\%b\_c\\d` {
		t.Errorf("got %q", got)
	}
}

func apiStatus(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func TestActorRules(t *testing.T) {
	long := strings.Repeat("a", 65)
	for _, c := range []struct {
		a    Actor
		want int
		role string
	}{
		{Actor{ID: "adm"}, 0, RoleAdmin},
		{Actor{ID: " adm ", Role: RoleAdmin}, 0, RoleAdmin},
		{Actor{ID: "adm", Role: RoleUser}, 403, ""},
		{Actor{ID: "adm", Role: "root"}, 403, ""},
		{Actor{ID: ""}, 422, ""},
		{Actor{ID: long}, 422, ""},
	} {
		a := c.a
		if got := apiStatus(adminActor(&a)); got != c.want || (c.want == 0 && a.Role != c.role) {
			t.Errorf("adminActor(%+v) = %d role=%s", c.a, got, a.Role)
		}
	}
	for _, c := range []struct {
		a    Actor
		want int
	}{
		{Actor{ID: "u1", Role: RoleUser}, 0},
		{Actor{ID: "u2", Role: RoleUser}, 403},
		{Actor{ID: "adm", Role: RoleAdmin}, 0},
		{Actor{ID: "u1"}, 422}, // 役割を推測しない
		{Actor{ID: "u1", Role: "root"}, 422},
		{Actor{ID: long, Role: RoleUser}, 422},
	} {
		a := c.a
		if got := apiStatus(checkWriteActor(&a, "u1")); got != c.want {
			t.Errorf("checkWriteActor(%+v) = %d, want %d", c.a, got, c.want)
		}
	}
}

func TestRetryBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{1: 30 * time.Second, 2: 2 * time.Minute, 3: 5 * time.Minute, 9: 5 * time.Minute} {
		if got := retryBackoff(n); got != want {
			t.Errorf("retryBackoff(%d) = %v", n, got)
		}
	}
	if a, b := newLeaseID(), newLeaseID(); len(a) != 32 || a == b {
		t.Errorf("lease_id: %q %q", a, b)
	}
}

func TestInvalidStateWrapsSentinel(t *testing.T) {
	_, terr := state.Next(state.Deleted, state.Approve)
	err := errInvalidState("x", terr)
	if !errors.Is(err, state.ErrInvalidTransition) || apiStatus(err) != 409 {
		t.Errorf("errors.Is で判定できない: %v", err)
	}
	if errors.Is(errInvalidState("x", nil), state.ErrInvalidTransition) {
		t.Error("原因のないエラーが一致した")
	}
}

func TestExpiryHelpers(t *testing.T) {
	s := New(nil, nil, Config{BaseDomain: "x"})
	if got := jstDate(time.Date(2027, 1, 26, 15, 30, 0, 0, time.UTC)); got != "2027年1月27日" {
		t.Errorf("jstDate = %q", got)
	}
	for _, c := range []struct {
		remaining time.Duration
		sent      int
		want      int
	}{
		{11 * day, 0, 0},
		{10 * day, 0, 10},
		{9 * day, 10, 0},
		{3 * day, 10, 3},
		{2 * day, 0, 3},        // 10 日の段階を飛ばしたときは、差し迫ったほうだけ
		{12 * time.Hour, 0, 1}, // 全部まとめて越えた
		{12 * time.Hour, 3, 1},
		{12 * time.Hour, 1, 0},
		{0, 0, 0}, // 期限切れは通知でなく削除で扱う
	} {
		if got := s.dueStage(c.remaining, c.sent); got != c.want {
			t.Errorf("dueStage(%v, %d) = %d, want %d", c.remaining, c.sent, got, c.want)
		}
	}
	for r, want := range map[time.Duration]int{day: 1, day + time.Second: 2, time.Hour: 1, 10 * day: 10} {
		if got := daysLeft(r); got != want {
			t.Errorf("daysLeft(%v) = %d", r, got)
		}
	}
	if st := New(nil, nil, Config{ExtendWindowDays: 2}).noticeStages(); len(st) != 2 || st[0] != 2 || st[1] != 1 {
		t.Errorf("noticeStages(window=2) = %v", st)
	}
	// Service.Now はマイクロ秒に丸める。時計がナノ秒まで刻む環境（Linux）でも窓の境がずれないよう、同じ単位に丸めておく
	now := time.Now().Truncate(time.Microsecond)
	s.now = func() time.Time { return now }
	in := &Instance{Status: state.Running, ExpiresAt: &Timestamp{now.Add(11 * day)}}
	s.fillExpiry(in)
	if in.Extendable || in.ExtendableFrom == nil || !in.ExtendableFrom.Equal(now.Add(day)) || in.TTLDays != 60 || in.ExtendDays != 30 || in.ExtendWindowDays != 10 {
		t.Errorf("fillExpiry（窓の外）: %+v", in)
	}
	in.ExpiresAt = &Timestamp{now.Add(10 * day)}
	s.fillExpiry(in)
	if !in.Extendable {
		t.Error("窓に入ったのに extendable が偽")
	}
	in.Status = state.Deleting
	s.fillExpiry(in)
	if in.Extendable {
		t.Error("deleting で extendable が真")
	}
	in.ExpiresAt = nil
	s.fillExpiry(in)
	if in.Extendable || in.ExtendableFrom != nil {
		t.Errorf("期限なし: %+v", in)
	}
}

func TestTooManyRequests(t *testing.T) {
	err := errTooManyRequests(2500 * time.Millisecond)
	var e *Error
	if !errors.As(err, &e) || e.Status != 429 || e.Code != "too_many_requests" || e.RetryAfter != 3 {
		t.Errorf("errTooManyRequests = %+v", e)
	}
}

// 再起動の冷却時間：残りは秒に切り上げ、0 秒にはしない（Retry-After: 0 だとすぐやり直されるため）
func TestRestartCooldownError(t *testing.T) {
	for wait, want := range map[time.Duration]int{2500 * time.Millisecond: 3, 300 * time.Second: 300, time.Millisecond: 1} {
		var e *Error
		if !errors.As(errRestartCooldown(wait), &e) || e.Status != 429 || e.Code != "restart_cooldown" || e.RetryAfter != want ||
			!strings.Contains(e.Message, "秒") {
			t.Errorf("errRestartCooldown(%v) = %+v, want RetryAfter %d", wait, e, want)
		}
	}
}

// active_job_type は終わっていないジョブがあるときだけ出す（無ければ項目ごと省く）。queue_position などの今の項目は変えない
func TestActiveJobTypeJSON(t *testing.T) {
	b, err := json.Marshal(&Instance{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "active_job_type") || !strings.Contains(string(b), `"queue_position":null`) {
		t.Errorf("ジョブが無いとき: %s", b)
	}
	jt := state.JobRestart
	b, _ = json.Marshal(&Instance{ActiveJobType: &jt})
	if !strings.Contains(string(b), `"active_job_type":"restart"`) {
		t.Errorf("restart のとき: %s", b)
	}
}

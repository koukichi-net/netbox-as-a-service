package headscale

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func target(t *testing.T, srv *httptest.Server) Target {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return Target{BaseURL: u, APIKey: "hskey-api-PREFIXPREFIX-secret"}
}

func TestRequestShape(t *testing.T) {
	var got struct {
		method, path, rawPath, query, auth, ctype, body string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.path, got.rawPath, got.query = r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery
		got.auth, got.ctype, got.body = r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)
		_, _ = w.Write([]byte(`{"user":{"id":"3","name":"bob@x","createdAt":"2026-11-30T09:41:20.145569764Z"}}`))
	}))
	defer srv.Close()
	c := New(time.Second)
	u, err := c.RenameUser(context.Background(), target(t, srv), 3, "bob@x")
	if err != nil {
		t.Fatal(err)
	}
	if got.method != "POST" || got.path != "/api/v1/user/3/rename/bob@x" || got.auth != "Bearer hskey-api-PREFIXPREFIX-secret" || got.body != "" {
		t.Errorf("要求が違う: %+v", got)
	}
	if u.ID != "3" || u.Name != "bob@x" || u.CreatedAt == nil || u.CreatedAt.Nanosecond() != 145569764 {
		t.Errorf("応答が違う: %+v", u)
	}

	if _, err := c.CreatePreAuthKey(context.Background(), target(t, srv), CreatePreAuthKeyInput{
		UserID: 7, Reusable: true, Expiration: time.Date(2030, 1, 1, 0, 0, 0, 0, time.FixedZone("JST", 9*3600)),
	}); err == nil {
		t.Error("preAuthKey のない応答はエラー")
	}
	want := `{"aclTags":[],"ephemeral":false,"expiration":"2029-12-31T15:00:00Z","reusable":true,"user":"7"}`
	if got.path != "/api/v1/preauthkey" || got.body != want || got.ctype != "application/json" {
		t.Errorf("要求が違う: %s %s", got.path, got.body)
	}

	_ = c.DeletePreAuthKey(context.Background(), target(t, srv), 9)
	if got.method != "DELETE" || got.path != "/api/v1/preauthkey" || got.query != "id=9" {
		t.Errorf("要求が違う: %+v", got)
	}

	// パスの区切りはエスケープする（/ や ? を入れても区切りや問い合わせにならない）
	_ = c.DeleteAPIKey(context.Background(), target(t, srv), "a/../b?x")
	if got.rawPath != "/api/v1/apikey/a%2F..%2Fb%3Fx" || got.query != "" {
		t.Errorf("エスケープされていない: %s ? %s", got.rawPath, got.query)
	}
	if err := c.DeleteAPIKey(context.Background(), target(t, srv), ".."); err == nil {
		t.Error(".. の区切りは断るはず")
	}
}

func TestErrors(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := New(time.Second)
	tg := target(t, srv)

	status, body = 500, `{"code":2,"message":"user not found","details":[]}`
	err := c.DeleteUser(context.Background(), tg, 99)
	var he *Error
	if !errors.As(err, &he) || !he.RPC || he.Code != 2 || he.Message != "user not found" || he.HTTPStatus != 500 {
		t.Errorf("gRPC の状態として読むはず: %#v", err)
	}

	status, body = 401, `Unauthorized`
	err = c.DeleteUser(context.Background(), tg, 1)
	if !errors.As(err, &he) || he.RPC || he.HTTPStatus != 401 {
		t.Errorf("401: %#v", err)
	}

	status, body = 500, `{"code":2,"message":"loading ACL from database: acl policy not found","details":[]}`
	if _, err := c.GetPolicy(context.Background(), tg); !IsPolicyNotFound(err) {
		t.Errorf("ポリシーがないことを見分けるはず: %v", err)
	}

	status, body = 200, `not json`
	if _, err := c.ListUsers(context.Background(), tg); !errors.Is(err, ErrUnavailable) {
		t.Errorf("読めない応答は ErrUnavailable: %v", err)
	}

	// リダイレクトはたどらない
	if err := c.do(context.Background(), tg, "GET", []string{"redirect"}, nil, nil, nil); !errors.As(err, &he) || he.HTTPStatus != 302 {
		t.Errorf("リダイレクトはたどらないはず: %v", err)
	}

	// 届かない
	u, _ := url.Parse("http://127.0.0.1:1")
	if _, err := c.ListUsers(context.Background(), Target{BaseURL: u, APIKey: "k"}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("ErrUnavailable のはず: %v", err)
	}
}

func TestTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	start := time.Now()
	_, err := New(200*time.Millisecond).ListNodes(context.Background(), target(t, srv))
	if !errors.Is(err, ErrUnavailable) || time.Since(start) > 2*time.Second {
		t.Errorf("時間の上限で ErrUnavailable になるはず: %v (%v)", err, time.Since(start))
	}
}

func TestAPIKeyPrefix(t *testing.T) {
	cases := map[string]string{
		"hskey-api-LPdQemGa9-lU-" + "x123456789012345678901234567890123456789012345678901234567890abcd": "LPdQemGa9-lU",
		"hskey-api-short-x":      "",
		"hskey-api-LPdQemGa9-lU": "",
		"abcdefg.secret":         "abcdefg",
		"abc.secret":             "",
		"something":              "",
	}
	for in, want := range cases {
		if got := APIKeyPrefix(in); got != want {
			t.Errorf("APIKeyPrefix(%q) = %q, want %q", in, got, want)
		}
	}
	norm := map[string]string{
		"hskey-api-LPdQemGa9-lU-***": "LPdQemGa9-lU",
		"LPdQemGa9-lU":               "LPdQemGa9-lU",
		"abcdefg***":                 "abcdefg",
		"abcdefg":                    "abcdefg",
		"hskey-api-short":            "",
		"../x":                       "",
		"":                           "",
		"abcdefgh":                   "",
		"LPdQemGa9-l/":               "",
	}
	for in, want := range norm {
		if got := NormalizeAPIKeyPrefix(in); got != want {
			t.Errorf("NormalizeAPIKeyPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResponseTooLarge(t *testing.T) {
	// users の配列を size バイトほどに膨らませた応答
	payload := func(size int) []byte {
		var b strings.Builder
		b.WriteString(`{"users":[`)
		for i := 0; b.Len() < size; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"id":"%d","name":"user%d","displayName":"%s"}`, i+1, i, strings.Repeat("x", 200))
		}
		b.WriteString(`]}`)
		return []byte(b.String())
	}
	var body []byte
	var chunked bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if chunked {
			// Content-Length を付けずに送る
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	c := New(5 * time.Second)

	body = payload(MaxResponse - 1024)
	if us, err := c.ListUsers(context.Background(), target(t, srv)); err != nil || len(us) == 0 {
		t.Fatalf("上限より小さい応答は読める: %d %v", len(us), err)
	}
	body = payload(MaxResponse + 1)
	for _, ch := range []bool{false, true} {
		chunked = ch
		_, err := c.ListUsers(context.Background(), target(t, srv))
		if !errors.Is(err, ErrTooLarge) || !errors.Is(err, ErrUnavailable) {
			t.Errorf("chunked=%v: ErrTooLarge のはず: %v", ch, err)
		}
	}
}

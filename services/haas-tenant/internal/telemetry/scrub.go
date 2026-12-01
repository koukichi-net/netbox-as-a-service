package telemetry

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// docs/otel-design.md 3.5「載せてはいけないもの」を、送る直前にもう一度落とす。
// このパッケージの span は初めから禁止の属性を付けないが、ほかから付いたものをここで消す。

// forbiddenSpanKeys は span、イベント、リンクから消す属性。
var forbiddenSpanKeys = map[string]bool{
	"url.query":               true,
	"url.path":                true, // 実際のパス（ルートのひな形は http.route に入れる）
	"url.fragment":            true,
	"client.address":          true,
	"client.port":             true,
	"network.peer.address":    true,
	"network.peer.port":       true,
	"network.local.address":   true,
	"http.client_ip":          true,
	"user_agent.original":     true,
	"user.email":              true,
	"user.name":               true,
	"user.full_name":          true,
	"enduser.id":              true,
	"db.query.text":           true,
	"db.statement":            true,
	"exception.message":       true,
	"exception.stacktrace":    true,
	"http.request.body.size":  true,
	"http.response.body.size": true,
}

// forbiddenKeyPrefixes は、この接頭辞で始まる属性を消す（ヘッダーなど）。
var forbiddenKeyPrefixes = []string{
	"http.request.header.",
	"http.response.header.",
	"rpc.request.metadata.",
	"rpc.response.metadata.",
}

func forbiddenSpanKey(k string) bool {
	if forbiddenSpanKeys[k] {
		return true
	}
	for _, p := range forbiddenKeyPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// scrubAttrs は属性から禁止の項目を落とし、文字列（スライスと map の中も）を伏せる。
// url.full はスキームとホストだけにする。
func scrubAttrs(in []attribute.KeyValue) []attribute.KeyValue {
	if len(in) == 0 {
		return in
	}
	out := make([]attribute.KeyValue, 0, len(in))
	for _, kv := range in {
		k := string(kv.Key)
		switch {
		case forbiddenSpanKey(k):
			continue
		case k == "url.full":
			out = append(out, attribute.String(k, originOnly(kv.Value.AsString())))
			continue
		}
		out = append(out, attribute.KeyValue{Key: kv.Key, Value: scrubValue(kv.Value)})
	}
	return out
}

// scrubValue は値の中の文字列を伏せる（スライスと map は中まで見る。map の禁止の名前は落とす）。
func scrubValue(v attribute.Value) attribute.Value {
	switch v.Type() {
	case attribute.STRING:
		return attribute.StringValue(redactString(v.AsString()))
	case attribute.STRINGSLICE:
		ss := v.AsStringSlice()
		for i := range ss {
			ss[i] = redactString(ss[i])
		}
		return attribute.StringSliceValue(ss)
	case attribute.MAP:
		return attribute.MapValue(scrubAttrs(v.AsMap())...)
	case attribute.SLICE:
		vs := v.AsSlice()
		for i := range vs {
			vs[i] = scrubValue(vs[i])
		}
		return attribute.SliceValue(vs...)
	}
	return v
}

// originOnly は URL をスキームとホストだけにする（パス、クエリー、利用者情報を落とす）。
func originOnly(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

// redactString は文字列の中のメールアドレスを伏せ、最初の ? から後ろ（クエリー文字列など）を伏せる。
func redactString(s string) string {
	if strings.ContainsRune(s, '@') {
		s = emailRe.ReplaceAllString(s, "[REDACTED_EMAIL]")
	}
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i+1] + "[REDACTED]"
	}
	return s
}

// scrubExporter は送る直前に span の禁止の属性を落とす（span、イベント、リンクの属性。状態の説明も消す）。
type scrubExporter struct{ next sdktrace.SpanExporter }

func (e scrubExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = newScrubbedSpan(s)
	}
	return e.next.ExportSpans(ctx, out)
}

func (e scrubExporter) Shutdown(ctx context.Context) error { return e.next.Shutdown(ctx) }

// scrubbedSpan は、属性を伏せた span。ReadOnlySpan を埋め込み、属性、イベント、リンク、状態だけを差し替える
// （ReadOnlySpan は SDK の外で実装できないため、埋め込みで残りのメソッドを引き継ぐ）。
type scrubbedSpan struct {
	sdktrace.ReadOnlySpan
	attrs  []attribute.KeyValue
	events []sdktrace.Event
	links  []sdktrace.Link
	status sdktrace.Status
}

func newScrubbedSpan(s sdktrace.ReadOnlySpan) scrubbedSpan {
	evs := s.Events()
	events := make([]sdktrace.Event, len(evs))
	for i, ev := range evs {
		ev.Attributes = scrubAttrs(ev.Attributes)
		events[i] = ev
	}
	ls := s.Links()
	links := make([]sdktrace.Link, len(ls))
	for i, l := range ls {
		l.Attributes = scrubAttrs(l.Attributes)
		links[i] = l
	}
	st := s.Status()
	st.Description = ""
	return scrubbedSpan{ReadOnlySpan: s, attrs: scrubAttrs(s.Attributes()), events: events, links: links, status: st}
}

func (s scrubbedSpan) Attributes() []attribute.KeyValue { return s.attrs }
func (s scrubbedSpan) Events() []sdktrace.Event         { return s.events }
func (s scrubbedSpan) Links() []sdktrace.Link           { return s.links }
func (s scrubbedSpan) Status() sdktrace.Status          { return s.status }

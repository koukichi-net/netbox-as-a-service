package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMilliTimestampJSON(t *testing.T) {
	jst := time.FixedZone("JST", 9*3600)
	b, _ := json.Marshal(MilliTimestamp{time.Date(2026, 1, 2, 12, 0, 0, 123456000, jst)})
	if string(b) != `"2026-01-02T03:00:00.123Z"` {
		t.Errorf("got %s", b)
	}
}

func TestNormalizeLogLines(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 987654321, time.UTC)
	s := New(nil, nil, Config{BaseDomain: "example.test"}, WithClock(func() time.Time { return now }))
	rows, err := s.normalizeLogLines([]LogLine{
		{TS: "2026-12-01T09:00:01.2345+09:00", Stage: "up", Stream: "step", Source: "compose", Level: "warn", Message: "\x1b[32mCreated\x1b[0m\r\n"},
		{Stage: strings.Repeat("s", 40), Stream: "container", Source: strings.Repeat("あ", 30), Level: "error", Message: strings.Repeat("x", 2100)},
		{Stream: "step", Message: "<b>html</b>"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := rows[0]
	if !r.TS.Equal(time.Date(2026, 12, 1, 0, 0, 1, 234000000, time.UTC)) || r.Stage != "up" || r.Source != "compose" || r.Level != "warn" || r.Message != "Created" {
		t.Errorf("1 行目: %+v", r)
	}
	r = rows[1]
	// container は level を info にする。長すぎるものは切る（UTF-8 の文字の途中では切らない）
	if r.Level != "info" || len(r.Stage) != 32 || r.Source != strings.Repeat("あ", 21) || len(r.Message) != 2000 {
		t.Errorf("2 行目: stage %d source %q message %d level %s", len(r.Stage), r.Source, len(r.Message), r.Level)
	}
	// ts を省くとサーバーの時刻（ミリ秒まで）、level を省くと info。HTML はそのまま（画面で文字として出す）
	r = rows[2]
	if !r.TS.Equal(now.Truncate(time.Millisecond)) || r.Level != "info" || r.Message != "<b>html</b>" {
		t.Errorf("3 行目: %+v", r)
	}

	_, err = s.normalizeLogLines([]LogLine{
		{Stream: "step"},
		{Stream: "stdout"},
		{Stream: "step", Level: "debug"},
		{Stream: "step", TS: "yesterday"},
		{Stream: "step", TS: "0001-01-01T00:00:00Z"},
	})
	var se *Error
	if !errors.As(err, &se) || se.Status != 422 {
		t.Fatalf("検査のエラーにならない: %v", err)
	}
	for _, k := range []string{"lines[1].stream", "lines[2].level", "lines[3].ts", "lines[4].ts"} {
		if se.Fields[k] == "" {
			t.Errorf("fields に %s がない: %v", k, se.Fields)
		}
	}
	if len(se.Fields) != 4 {
		t.Errorf("fields が多い: %v", se.Fields)
	}
}

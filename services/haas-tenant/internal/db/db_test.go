package db

import (
	"strings"
	"testing"
)

func TestSplitStatements(t *testing.T) {
	src := "-- コメント\nCREATE TABLE a (\n  x INT -- 行末のコメントは残る\n);\n\nCREATE TABLE b (y INT);\n"
	got := splitStatements(src)
	if len(got) != 2 || !strings.HasPrefix(got[0], "CREATE TABLE a") || got[1] != "CREATE TABLE b (y INT)" {
		t.Fatalf("got %q", got)
	}
}

func TestEmbeddedMigrations(t *testing.T) {
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	// HaaS は 1 から作り直した（001 にまとめ、002 から足していく）
	if len(ms) != 5 || ms[0].version != 1 || ms[1].version != 2 || ms[2].version != 3 || ms[3].version != 4 || ms[4].version != 5 {
		t.Fatalf("migrations: %+v", ms)
	}
	stmts := splitStatements(ms[0].sql)
	if len(stmts) != 7 {
		t.Errorf("001 の文の数 = %d", len(stmts))
	}
	// NetBox に固有の列を持ち込んでいない
	for _, bad := range []string{"netbox", "plugins", "mcp_enabled"} {
		if strings.Contains(ms[0].sql, bad) {
			t.Errorf("001 に %s がある", bad)
		}
	}
	// どの文も、やり直したときに「すでにある」系のエラーになるか、何も変わらない形にする
	for _, m := range ms {
		for _, st := range splitStatements(m.sql) {
			if strings.HasPrefix(st, "CREATE TABLE ") && !strings.HasPrefix(st, "CREATE TABLE IF NOT EXISTS ") {
				t.Errorf("%s: CREATE TABLE IF NOT EXISTS にする: %.40s", m.name, st)
			}
			if strings.HasPrefix(st, "INSERT INTO") {
				t.Errorf("%s: INSERT は IGNORE を付ける: %.40s", m.name, st)
			}
		}
	}
}

func TestOpenDSN(t *testing.T) {
	if _, err := Open("::bad"); err == nil {
		t.Error("不正な DSN でエラーにならない")
	}
	d, err := Open("u:p@tcp(127.0.0.1:1)/x")
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
}

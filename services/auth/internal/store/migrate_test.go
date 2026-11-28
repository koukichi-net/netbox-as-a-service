package store

import (
	"io/fs"
	"strings"
	"testing"
)

func sqls(st []Statement) []string {
	out := make([]string, len(st))
	for i, s := range st {
		out[i] = s.SQL
	}
	return out
}

func TestSplitStatements(t *testing.T) {
	src := "-- comment\nCREATE TABLE a (\n  id INT\n);\n\n  -- another\n-- @if column_exists a role\nALTER TABLE a DROP COLUMN role;\nCREATE TABLE b (id INT);\nSELECT 1"
	got := SplitStatements(src)
	want := []string{"CREATE TABLE a (\n  id INT\n)", "ALTER TABLE a DROP COLUMN role", "CREATE TABLE b (id INT)", "SELECT 1"}
	if len(got) != len(want) {
		t.Fatalf("got %d statements: %q", len(got), sqls(got))
	}
	for i := range want {
		if got[i].SQL != want[i] {
			t.Errorf("[%d] got %q want %q", i, got[i].SQL, want[i])
		}
	}
	if g := got[1].Guard; g.Kind != "column_exists" || strings.Join(g.Args, ",") != "a,role" {
		t.Errorf("guard: %+v", g)
	}
	for _, i := range []int{0, 2, 3} {
		if got[i].Guard.Kind != "" {
			t.Errorf("[%d] の条件は次の文に持ち越さない: %+v", i, got[i].Guard)
		}
	}
}

func TestParseGuard(t *testing.T) {
	for _, bad := range []string{"", "nope users", "column_exists users", "table_exists a b"} {
		if _, err := parseGuard(bad); err == nil {
			t.Errorf("%q はエラーのはず", bad)
		}
	}
}

func TestAllMigrationsParse(t *testing.T) {
	names, _ := fs.Glob(migrationFS, "migrations/*.sql")
	for _, n := range names {
		b, _ := migrationFS.ReadFile(n)
		// @if の誤りは SplitStatements の panic で分かる
		for _, st := range SplitStatements(string(b)) {
			up := strings.ToUpper(st.SQL)
			// 途中で落ちてもやり直せるよう、条件のない文は冪等の形で書く
			if st.Guard.Kind == "" && !strings.HasPrefix(up, "CREATE TABLE IF NOT EXISTS") && !strings.HasPrefix(up, "DROP TABLE IF EXISTS") &&
				!strings.HasPrefix(up, "INSERT IGNORE") {
				t.Errorf("%s: 冪等でない文: %.60s", n, st.SQL)
			}
		}
	}
}

func TestEmbeddedMigrations(t *testing.T) {
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		t.Fatalf("埋め込みのマイグレーションがありません: %v", err)
	}
	b, _ := migrationFS.ReadFile(names[0])
	stmts := sqls(SplitStatements(string(b)))
	if len(stmts) != 4 {
		t.Errorf("0001 は 4 文のはず: %d", len(stmts))
	}
	for _, tbl := range []string{"users", "sessions", "email_tokens", "login_attempts"} {
		found := false
		for _, s := range stmts {
			if strings.HasPrefix(s, "CREATE TABLE IF NOT EXISTS "+tbl+" ") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s の CREATE TABLE がありません", tbl)
		}
	}
}

func TestEscapeLike(t *testing.T) {
	if got := escapeLike(`50%_off\`); got != `50\%\_off\\` {
		t.Errorf("got %q", got)
	}
}

func TestIdentityMigration(t *testing.T) {
	b, err := migrationFS.ReadFile("migrations/0002_identity.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmts := sqls(SplitStatements(string(b)))
	joined := strings.Join(stmts, "\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS `groups`", "CREATE TABLE IF NOT EXISTS user_groups", "CREATE TABLE IF NOT EXISTS auth_sessions",
		"CREATE TABLE IF NOT EXISTS passkeys", "CREATE TABLE IF NOT EXISTS webauthn_ceremonies", "CREATE TABLE IF NOT EXISTS oidc_auth_requests",
		"CREATE TABLE IF NOT EXISTS oidc_access_tokens", "CREATE TABLE IF NOT EXISTS oidc_signing_keys", "CREATE TABLE IF NOT EXISTS secrets",
		"DROP TABLE IF EXISTS sessions", "DROP COLUMN role", "WHERE u.role = 'admin'",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("0002 に %q がありません", want)
		}
	}
	for _, s := range stmts {
		if strings.HasSuffix(s, ";") {
			t.Errorf("文の末尾に ; が残っています: %q", s)
		}
	}
}

package telemetry

import "strings"

// DB の span の名前（「操作 表」。例 SELECT jobs）を、SQL の本文から簡単な字句の読みで取り出す。
// 値や ID が名前に入らないよう（SQL の本文に値を組み込まない限り）、表は識別子の形（英数字、_、$ で 64 文字まで。
// 数字で始まるものは除く）のものだけにし、
// 少しでも怪しければ（サブクエリ、表関数、閉じていない引用符など）表を付けない。

// sqlInfo は SQL から取り出した操作と表。SQL の本文や値は持たない。
type sqlInfo struct {
	op    string // SELECT など。知らないものは OTHER
	table string // 表の名前（schema.table のこともある）。取れなければ空
}

func (i sqlInfo) spanName() string {
	if i.table == "" {
		return i.op
	}
	return i.op + " " + i.table
}

// sqlOps は span の名前と db.operation.name に使う操作。ほかは OTHER にする。
var sqlOps = []string{
	"SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "BEGIN", "COMMIT", "ROLLBACK",
	"CREATE", "ALTER", "DROP", "SET", "SHOW", "WITH", "LOCK", "UNLOCK", "DO",
}

// sqlOperation は SQL の最初の語（SELECT など）。知らないものは OTHER にする（本文は載せない）。
func sqlOperation(query string) string {
	l := sqlLexer{s: query}
	op, _ := l.operation()
	return op
}

// parseSQL は SQL の操作と表を取り出す。表を読むのは、SELECT と DELETE は FROM の直後、
// INSERT と REPLACE は INTO（省いたときは修飾の語のあと）の直後、UPDATE はその直後。
// どれも、問い合わせの外側（括弧の中でない所）にあるものだけを見る。
func parseSQL(query string) sqlInfo {
	l := sqlLexer{s: query}
	op, base := l.operation()
	var table string
	switch op {
	case "SELECT", "DELETE":
		table = l.fromTable(base)
	case "INSERT", "REPLACE":
		t := l.skipWords("LOW_PRIORITY", "DELAYED", "HIGH_PRIORITY", "IGNORE")
		if t.isWord("INTO") {
			t = l.next()
		}
		table = l.tableName(t, true)
	case "UPDATE":
		table = l.tableName(l.skipWords("LOW_PRIORITY", "IGNORE"), false)
	}
	return sqlInfo{op: op, table: table}
}

const (
	tokEOF    = iota
	tokWord   // 引用符の無い語（キーワード、識別子、数）
	tokQuoted // `...` の識別子（text は中身）
	tokString // '...' と "..."（中身は持たない）
	tokPunct  // 1 文字の記号
)

type sqlTok struct {
	kind  int
	text  string
	depth int // 括弧の深さ。( はその外側、) はその内側の深さ
}

func (t sqlTok) isWord(w string) bool { return t.kind == tokWord && strings.EqualFold(t.text, w) }

func (t sqlTok) isPunct(c string) bool { return t.kind == tokPunct && t.text == c }

// sqlLexer は MySQL の SQL を語に分ける。空白、コメント（-- 、#、/* */）を飛ばし、
// 引用符（'...'、"..."、`...`）の中は 1 つの語にする（バックスラッシュと、引用符を 2 つ重ねる書き方に対応）。
type sqlLexer struct {
	s     string
	i     int
	depth int
}

func isSQLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isSQLWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 0x80
}

func (l *sqlLexer) next() sqlTok {
	for l.i < len(l.s) {
		c := l.s[l.i]
		switch {
		case isSQLSpace(c):
			l.i++
		case c == '#' || c == '-' && strings.HasPrefix(l.s[l.i:], "--") && (l.i+2 == len(l.s) || isSQLSpace(l.s[l.i+2])):
			if j := strings.IndexByte(l.s[l.i:], '\n'); j >= 0 {
				l.i += j + 1
			} else {
				l.i = len(l.s)
			}
		case c == '/' && strings.HasPrefix(l.s[l.i:], "/*"):
			j := strings.Index(l.s[l.i+2:], "*/")
			if j < 0 { // 閉じていないコメント
				l.i = len(l.s)
				return sqlTok{kind: tokEOF}
			}
			l.i += 2 + j + 2
		case c == '\'' || c == '"' || c == '`':
			start := l.i + 1
			if !l.skipQuoted(c) { // 閉じていない引用符
				return sqlTok{kind: tokEOF}
			}
			if c == '`' {
				return sqlTok{kind: tokQuoted, text: l.s[start : l.i-1], depth: l.depth}
			}
			return sqlTok{kind: tokString, depth: l.depth}
		case isSQLWordByte(c):
			start := l.i
			for l.i < len(l.s) && isSQLWordByte(l.s[l.i]) {
				l.i++
			}
			return sqlTok{kind: tokWord, text: l.s[start:l.i], depth: l.depth}
		default:
			t := sqlTok{kind: tokPunct, text: l.s[l.i : l.i+1], depth: l.depth}
			l.i++
			switch c {
			case '(':
				l.depth++
			case ')':
				if l.depth > 0 {
					l.depth--
				}
			}
			return t
		}
	}
	return sqlTok{kind: tokEOF, depth: l.depth}
}

// skipQuoted は l.i にある引用符 q で始まる文字列を読み飛ばす。閉じていなければ false。
func (l *sqlLexer) skipQuoted(q byte) bool {
	l.i++
	for l.i < len(l.s) {
		c := l.s[l.i]
		switch {
		case c == '\\' && q != '`':
			l.i += 2
		case c == q:
			if l.i+1 < len(l.s) && l.s[l.i+1] == q {
				l.i += 2
				continue
			}
			l.i++
			return true
		default:
			l.i++
		}
	}
	l.i = len(l.s)
	return false
}

// operation は最初の語を操作として返す（先頭の括弧は飛ばす）。base はその語の括弧の深さ。
func (l *sqlLexer) operation() (op string, base int) {
	t := l.next()
	for t.isPunct("(") {
		t = l.next()
	}
	if t.kind != tokWord {
		return "OTHER", 0
	}
	for _, o := range sqlOps {
		if strings.EqualFold(t.text, o) {
			return o, t.depth
		}
	}
	return "OTHER", t.depth
}

// skipWords は words のどれかである語を読み飛ばし、そうでない最初の語を返す。
func (l *sqlLexer) skipWords(words ...string) sqlTok {
	for {
		t := l.next()
		skip := false
		for _, w := range words {
			if t.isWord(w) {
				skip = true
				break
			}
		}
		if !skip {
			return t
		}
	}
}

// fromTable は、深さ base の FROM の直後の表を返す。base の外へ出たとき、文の区切り（;）や
// UNION などに当たったとき、FROM が無いときは空。
func (l *sqlLexer) fromTable(base int) string {
	for {
		t := l.next()
		switch {
		case t.kind == tokEOF:
			return ""
		case t.depth != base:
			continue
		case t.isPunct(";") || t.isPunct(")") || t.isWord("UNION") || t.isWord("INTERSECT") || t.isWord("EXCEPT"):
			return ""
		case t.isWord("FROM"):
			return l.tableName(l.next(), false)
		}
	}
}

// notTables は、FROM などの直後に来ても表ではない語。
var notTables = []string{"DUAL", "LATERAL", "SELECT", "VALUES", "VALUE", "SET", "WHERE", "JSON_TABLE"}

// tableName は t から始まる表の名前（table か schema.table）を返す。表の名前の形でなければ空。
// 直後が ( なら、paren が真（INSERT INTO t (列)）のときだけ表とみなす（偽なら表関数かもしれないので空）。
func (l *sqlLexer) tableName(t sqlTok, paren bool) string {
	name, ok := identPart(t)
	if !ok {
		return ""
	}
	n := l.next()
	if n.isPunct(".") {
		part, ok := identPart(l.next())
		if !ok {
			return ""
		}
		name = name + "." + part
		n = l.next()
	}
	if n.isPunct("(") && !paren {
		return ""
	}
	return name
}

// identPart は、識別子 1 つ（英数字、_、$ で 1〜64 文字）なら中身を返す。
// 数字で始まるものは除く（数や 0x41424344、0b1010、1e5 のような値の字句を表の名前にしない。
// MySQL では数字で始まる識別子も書けるが、このリポジトリでは使わない）。
func identPart(t sqlTok) (string, bool) {
	if t.kind != tokWord && t.kind != tokQuoted {
		return "", false
	}
	s := t.text
	if len(s) == 0 || len(s) > 64 || s[0] >= '0' && s[0] <= '9' {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || !isSQLWordByte(c) {
			return "", false
		}
	}
	if t.kind == tokWord {
		for _, w := range notTables {
			if strings.EqualFold(s, w) {
				return "", false
			}
		}
	}
	return s, true
}

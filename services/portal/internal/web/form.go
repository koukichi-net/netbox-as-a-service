package web

import (
	"errors"
	"net/url"
	"slices"
	"sort"
	"unicode"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/netboxid"
)

// Form は入力値とエラーを画面に戻すための入れ物。
type Form struct {
	// Name はどのフォームから送られたか（同じ画面に複数のフォームがあるとき、値とエラーを出す場所を決める）。
	Name    string
	Values  url.Values
	Errors  map[string]string
	Message string // フォーム全体へのエラー
	Code    string // Message の元になったエラーコード（画面の data-code に出し、試験で使う）
	// Details は Message に添える文。画面に出す場所のない項目のエラーをここに移す。
	Details []string
	// shown は画面が項目のそばにエラーを出せる項目。Show で決める。
	shown map[string]bool
}

func NewForm(v url.Values) *Form {
	if v == nil {
		v = url.Values{}
	}
	return &Form{Values: v, Errors: map[string]string{}}
}

func (f *Form) Get(k string) string { return f.Values.Get(k) }
func (f *Form) Err(k string) string { return f.Errors[k] }
func (f *Form) Has(k, v string) bool {
	return slices.Contains(f.Values[k], v)
}
func (f *Form) Fail(k, msg string) {
	if _, ok := f.Errors[k]; !ok {
		f.Errors[k] = msg
	}
}
func (f *Form) OK() bool { return len(f.Errors) == 0 && f.Message == "" }

// Show は、この画面が項目のそばにエラーを出せる項目を決める。ここに無い項目のエラーは、
// 描画の前に Message と Details へ移す（項目が増えても、エラーが黙って消えないように）。
func (f *Form) Show(fields ...string) *Form {
	if f.shown == nil {
		f.shown = map[string]bool{}
	}
	for _, k := range fields {
		f.shown[k] = true
	}
	return f
}

// foldHidden は、出す場所のない項目のエラーをフォーム全体のメッセージに移す（Render が呼ぶ）。
func (f *Form) foldHidden() {
	var keys []string
	for k := range f.Errors {
		if !f.shown[k] {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	for _, k := range keys {
		f.Details = append(f.Details, FieldLabel(k)+"："+f.Errors[k])
		delete(f.Errors, k)
	}
	if f.Message == "" {
		f.Message, f.Code = "入力内容を確認してください", "validation_failed"
	}
}

// --- 入力の検査（tenant と同じ規則をここでも先に確かめる） ---

// NetboxIDProblem は netbox_id の規則違反を理由の文字列で返す（問題なければ空）。
func NetboxIDProblem(id string) string {
	if id == "" {
		return "empty"
	}
	return netboxid.Check(id)
}

// NetboxIDMessage は空き確認の理由を画面の文に変える。
func NetboxIDMessage(reason string) string {
	switch reason {
	case "empty":
		return "NetBox ID を入力してください"
	case netboxid.ReasonInvalidFormat:
		return "小文字の英数字とハイフンで 3〜30 文字にしてください。先頭と末尾は英数字で、ハイフンは続けられません"
	case netboxid.ReasonReserved:
		return "この名前はサービスで使うため予約されています。別の名前にしてください"
	case netboxid.ReasonTaken:
		return "この NetBox ID はすでに使われています"
	}
	return ""
}

// ApplyAPIError は相手のエラーをフォームに写す。対応できたら true。
func ApplyAPIError(f *Form, err error) bool {
	code := api.CodeOf(err)
	if code == "" {
		return false
	}
	var ae *api.Error
	_ = errors.As(err, &ae)
	switch code {
	case "netbox_id_taken":
		f.Fail("netbox_id", NetboxIDMessage(netboxid.ReasonTaken))
	case "validation_failed":
		if ae != nil && len(ae.Fields) > 0 {
			for k, m := range ae.Fields {
				f.Fail(k, fieldMessage(k, m))
			}
		} else {
			f.Message, f.Code = "入力内容を確認してください", code
		}
	default:
		f.Message, f.Code = Message(code), code
	}
	return true
}

// FieldLabel は項目の名前を画面の言葉にする（出す場所のないエラーを、フォーム全体のメッセージに書くときに使う）。
func FieldLabel(field string) string {
	switch field {
	case "netbox_id":
		return "NetBox ID"
	case "plugins":
		return "プラグイン"
	case "note":
		return "運営への連絡"
	case "owner_email":
		return "アカウントのメールアドレス"
	case "owner_name":
		return "アカウントの表示名"
	case "confirm":
		return "確認の入力"
	}
	return "入力内容（" + field + "）"
}

// fieldMessage は項目ごとのエラーを日本語にする。相手の文面が日本語ならそのまま使う。
func fieldMessage(field, msg string) string {
	ja := false
	for _, r := range msg {
		if unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Han) {
			ja = true
			break
		}
	}
	if field == "owner_email" || field == "owner_name" {
		// 申請の画面では入力しない項目（アカウントの登録内容を送っている）なので、直す場所を添える。
		if !ja {
			msg = "登録内容を使えませんでした"
		}
		return msg + "（アカウントの画面で確かめてください）"
	}
	if ja {
		return msg
	}
	switch field {
	case "netbox_id":
		return NetboxIDMessage(netboxid.ReasonInvalidFormat)
	case "plugins":
		return "選んだプラグインを確認してください"
	case "note":
		return "運営への連絡を確認してください"
	}
	return "入力内容を確認してください"
}

// Message はエラーコードを画面の文に変える。
func Message(code string) string {
	switch code {
	case "quota_exceeded":
		return "持てる NetBox の数が上限に達しています。使っていないものを削除してから申請してください"
	case "invalid_state":
		return "いまの状態ではこの操作はできません。画面を更新して状態を確かめてください"
	case "not_found":
		return "対象が見つかりません"
	case "unauthenticated":
		return "ログインしてください"
	case "forbidden":
		return "この操作は許可されていません。画面を開き直しても続く場合は、運営にお問い合わせください"
	case "extend_not_available":
		return "まだ延長できません。延長できるのは、有効期限が近づいてからです"
	case "capacity_exceeded":
		return "全体の稼働数が上限に達しているため、承認できません"
	case api.CodeRestartCooldown:
		return "前の再起動から時間がたっていません。少し待ってから、もう一度お試しください"
	case api.CodeUnavailable:
		return "内部のサービスに接続できませんでした。しばらくしてから、もう一度お試しください"
	}
	return "処理できませんでした。しばらくしてから、もう一度お試しください"
}

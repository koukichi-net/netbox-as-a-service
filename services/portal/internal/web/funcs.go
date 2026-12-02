package web

import (
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

func itoa(n int) string { return strconv.Itoa(n) }

// 表示は日本時間にする（distroless に tzdata が無くても動くよう固定の時差にする）。
var jst = time.FixedZone("JST", 9*60*60)

// StatusInfo は状態の表示名と色の種類。
type StatusInfo struct {
	Label string
	Tone  string // ok / busy / wait / bad / off
	Busy  bool
}

func Status(s string) StatusInfo {
	switch s {
	case api.StatusPending:
		return StatusInfo{"承認待ち", "wait", false}
	case api.StatusApproved:
		return StatusInfo{"構築待ち", "busy", true}
	case api.StatusProvisioning:
		return StatusInfo{"構築中", "busy", true}
	case api.StatusRunning:
		return StatusInfo{"稼働中", "ok", false}
	case api.StatusUpdating:
		return StatusInfo{"変更中", "busy", true}
	case api.StatusFailed:
		return StatusInfo{"失敗", "bad", false}
	case api.StatusRejected:
		return StatusInfo{"却下", "off", false}
	case api.StatusDeleting:
		return StatusInfo{"削除中", "busy", true}
	case api.StatusDeleted:
		return StatusInfo{"削除済み", "off", false}
	}
	return StatusInfo{s, "off", false}
}

// IsBusy は処理中（画面を取り直す対象）かどうか。
func IsBusy(s string) bool { return Status(s).Busy }

// Queued は順番待ちの位置（1 始まり）を返す。順番待ちでなければ 0。
func Queued(i api.Instance) int {
	if i.QueuePosition == nil || *i.QueuePosition < 1 || !IsBusy(i.Status) {
		return 0
	}
	return *i.QueuePosition
}

// Restarting は再起動の途中（順番待ちを含む）かどうか。updating のうち、終わっていないジョブが restart のもの。
// active_job_type の無い応答（古い tenant）は変更として扱う。
func Restarting(i api.Instance) bool {
	return i.Status == api.StatusUpdating && i.ActiveJobType == api.JobRestart
}

// InstanceStatus は順番待ちを含めた表示名と色を返す。
func InstanceStatus(i api.Instance) StatusInfo {
	st := Status(i.Status)
	if ExpiredDeletion(i) {
		st.Label = "期限切れで削除"
		return st
	}
	if Restarting(i) {
		st.Label = "再起動中"
	}
	if Queued(i) == 0 {
		return st
	}
	switch i.Status {
	case api.StatusApproved, api.StatusProvisioning:
		st.Label = "構築の順番待ち"
	case api.StatusUpdating:
		st.Label = "変更の順番待ち"
		if Restarting(i) {
			st.Label = "再起動の順番待ち"
		}
	case api.StatusDeleting:
		st.Label = "削除の順番待ち"
	}
	st.Tone = "wait"
	return st
}

// QueueVerb は順番待ちの案内に使う動作の名前（構築・変更・再起動・削除）。
func QueueVerb(i api.Instance) string {
	switch i.Status {
	case api.StatusUpdating:
		if Restarting(i) {
			return "再起動"
		}
		return "変更"
	case api.StatusDeleting:
		return "削除"
	}
	return "構築"
}

// PollSig は状態の組み合わせを 1 つの文字列にする。画面と JSON で同じものを使う。
// 順番待ちの位置も含め、前の件が終わって数字が減ったら画面を読み直す。
func PollSig(items []api.Instance) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, it.ID+":"+it.Status+":"+itoa(Queued(it)))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (s *Server) funcs() template.FuncMap {
	return template.FuncMap{
		"asset":       s.AssetPath,
		"status":      Status,
		"istatus":     InstanceStatus,
		"queued":      Queued,
		"queueVerb":   QueueVerb,
		"restarting":  Restarting,
		"expiry":      s.ExpiryOf,
		"showsExpiry": ShowsExpiry,
		"expiredDel":  ExpiredDeletion,
		"busy":        IsBusy,
		"when":        func(t time.Time) string { return fmtTime(t) },
		"whenp":       func(t *time.Time) string { return fmtTimePtr(t) },
		"date":        func(t time.Time) string { return fmtDate(t) },
		"rfc3339":     func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"host":        fqdnHost,
		"domain":      func(i api.Instance) string { return fqdnDomain(i, s.BaseDomain) },
		"contains":    func(xs []string, x string) bool { return slices.Contains(xs, x) },
		"add":         func(a, b int) int { return a + b },
		"eventLabel":  EventLabel,
		"mailLabel":   MailTemplateLabel,
		"mailStatus":  MailStatus,
		"roleLabel":   RoleLabel,
		"isAdmin":     func(u api.User) bool { return u.InGroup(AdminGroup) },
		"otherGroups": otherGroups,
		"pluginNames": pluginNames,
		"pageURL":     pageURL,
		"dict":        dict,
		"eventDetail": eventDetail,
		"hops":        HopsFor,
		"join":        strings.Join,
		"jobStatus":   JobStatus,
		"jobType":     JobTypeLabel,
		"jobDuration": func(j api.Job) string { return JobDuration(j, s.now()) },
		"secs":        fmtSeconds,
		"num":         fmtNum,
	}
}

// fmtNum は 3 桁ごとにカンマを入れる（1,234）。
func fmtNum(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + fmtNum(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(jst).Format("2006-01-02 15:04")
}

func fmtTimePtr(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return fmtTime(*t)
}

func fmtDate(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(jst).Format("2006-01-02")
}

// fqdnHost は FQDN のうち netbox_id の部分を返す。
func fqdnHost(i api.Instance) string {
	if i.FQDN != "" {
		if h, _, ok := strings.Cut(i.FQDN, "."); ok {
			return h
		}
		return i.FQDN
	}
	return i.NetboxID
}

// fqdnDomain は FQDN のうちドメインの部分を "." 付きで返す。
func fqdnDomain(i api.Instance, base string) string {
	if i.FQDN != "" {
		if _, d, ok := strings.Cut(i.FQDN, "."); ok {
			return "." + d
		}
		return ""
	}
	return "." + base
}

// EventKind は履歴の種類を表示用の名前にする。tenant はジョブの開始・完了・失敗を
// job_started / job_succeeded / job_failed で記録し、ジョブの種類を detail.job_type に入れる。
func EventKind(e api.Event) string {
	var stage string
	switch e.Type {
	case "job_started":
		stage = "_started"
	case "job_succeeded":
		stage = "_succeeded"
	case "job_failed":
		stage = "_failed"
	default:
		return e.Type
	}
	var d struct {
		JobType string `json:"job_type"`
	}
	_ = json.Unmarshal(e.Detail, &d)
	switch d.JobType {
	case api.JobProvision, api.JobReconfigure, api.JobDestroy, api.JobRestart:
		return d.JobType + stage
	}
	return e.Type
}

// EventLabel は履歴の 1 件の表示名を返す（tenant が記録する種類だけを扱い、知らない種類はそのまま出す）。
func EventLabel(e api.Event) string {
	switch t := EventKind(e); t {
	case "requested":
		return "申請"
	case "approved":
		return "承認"
	case "rejected":
		return "却下"
	case "provision_started":
		return "構築開始"
	case "provision_succeeded":
		return "構築完了"
	case "provision_failed":
		return "構築に失敗"
	case "reconfigure_started":
		return "変更開始"
	case "reconfigure_succeeded":
		return "変更完了"
	case "reconfigure_failed":
		return "変更に失敗"
	case "destroy_started":
		return "削除開始"
	case "destroy_succeeded":
		return "削除処理の完了"
	case "destroy_failed":
		return "削除に失敗"
	case "restart_requested":
		return "再起動の受付"
	case "restart_started":
		return "再起動開始"
	case "restart_succeeded":
		return "再起動完了"
	case "restart_failed":
		return "再起動に失敗"
	case "job_started":
		return "ジョブ開始"
	case "job_succeeded":
		return "ジョブ完了"
	case "job_failed":
		return "失敗"
	case "job_released":
		return "処理の中断（あとで再開）"
	case "retried":
		return "再試行"
	case "plugins_changed":
		return "プラグイン変更"
	case "settings_changed":
		return "設定の変更"
	case "repair_requested":
		return "接続の修復（作り直し）"
	case "reconfigure_rolled_back":
		return "変更の巻き戻し"
	case "delete_requested":
		return "削除の受付"
	case "deleted":
		return "削除完了"
	case "extended":
		return "有効期限の延長"
	case "expiry_notice":
		return "期限の通知"
	case "expired":
		return "有効期限切れ"
	default:
		return t
	}
}

func MailTemplateLabel(t string) string {
	switch t {
	case "verify_email":
		return "メールアドレスの確認"
	case "password_reset":
		return "パスワードの再設定"
	case "passkey_changed":
		return "パスキーの変更"
	case "account_exists":
		return "登録済みのお知らせ"
	case "instance_expiring":
		return "有効期限が近い"
	case "instance_extended":
		return "有効期限の延長"
	case "instance_expired":
		return "有効期限切れで削除"
	case "request_received":
		return "申請の受付"
	case "admin_new_request":
		return "新しい申請（管理者宛て）"
	case "request_rejected":
		return "却下の通知"
	case "instance_ready":
		return "構築完了"
	case "instance_deleted":
		return "削除完了"
	}
	// HaaS のテンプレート（haas_ で始まる）は、NaaS の同じ名前のものに製品の名前を添える。
	if rest, ok := strings.CutPrefix(t, "haas_"); ok {
		if l := MailTemplateLabel(rest); l != rest {
			return l + "（Headscale）"
		}
	}
	return t
}

func MailStatus(s string) StatusInfo {
	switch s {
	case "queued":
		return StatusInfo{"送信待ち", "wait", false}
	case "sent":
		return StatusInfo{"送信済み", "ok", false}
	case "failed":
		return StatusInfo{"失敗", "bad", false}
	}
	return StatusInfo{s, "off", false}
}

func RoleLabel(r string) string {
	switch r {
	case "admin":
		return "管理者"
	case "user":
		return "利用者"
	case "system":
		return "システム"
	}
	return r
}

// otherGroups は管理者のグループ以外のグループを返す。
func otherGroups(u api.User) []string {
	var out []string
	for _, g := range u.Groups {
		if g != AdminGroup {
			out = append(out, g)
		}
	}
	return out
}

// pluginNames はキーの一覧を表示名に変える。一覧に無いキーはそのまま出す。
func pluginNames(keys []string, catalog []api.Plugin) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		name := k
		for _, p := range catalog {
			if p.Key == k {
				name = p.Name
				break
			}
		}
		out = append(out, name)
	}
	return out
}

func pageURL(base string, q url.Values, page int) string {
	v := url.Values{}
	for k, vs := range q {
		v[k] = vs
	}
	v.Set("page", itoa(page))
	return base + "?" + v.Encode()
}

func lastPage(total, perPage int) int {
	if perPage <= 0 {
		return 1
	}
	n := (total + perPage - 1) / perPage
	if n < 1 {
		return 1
	}
	return n
}

func dict(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		m[k] = kv[i+1]
	}
	return m
}

// eventDetail は履歴の detail（JSON）から、表示する値を短い文にまとめる。
func eventDetail(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return string(raw)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		b, _ := json.Marshal(m[k])
		v := string(b)
		if s, ok := m[k].(string); ok {
			v = s
		}
		parts = append(parts, k+"="+v)
	}
	out := strings.Join(parts, "  ")
	if len(out) > 400 {
		out = out[:400] + "…"
	}
	return out
}

// Hop は申請から稼働までなどの段階の 1 つ。
type Hop struct {
	Label string
	State string // done / current / todo
	Tone  string // current のときの色（wait / busy / bad / ok）
}

var (
	buildHops   = []string{"申請", "承認", "構築", "稼働"}
	changeHops  = []string{"変更の受付", "変更", "稼働"}
	destroyHops = []string{"削除の受付", "削除", "完了"}
	restartHops = []string{"再起動の受付", "再起動", "稼働"}
)

// HopsFor はインスタンスの段階の表示。段階で表さない状態（失敗したジョブの種類が分からない failed を含む）では nil を返す。
// 順番待ちのあいだは、いまの段階を待ちの色にする。
func HopsFor(i api.Instance) []Hop {
	labels, cur, tone := buildHops, -1, ""
	switch i.Status {
	case api.StatusPending:
		cur, tone = 1, "wait"
	case api.StatusApproved, api.StatusProvisioning:
		cur, tone = 2, "busy"
	case api.StatusRejected:
		cur, tone = 1, "bad"
	case api.StatusFailed:
		switch i.FailedJobType {
		case api.JobProvision:
			cur, tone = 2, "bad"
		case api.JobReconfigure:
			labels, cur, tone = changeHops, 1, "bad"
		case api.JobDestroy:
			labels, cur, tone = destroyHops, 1, "bad"
		case api.JobRestart:
			labels, cur, tone = restartHops, 1, "bad"
		default:
			return nil
		}
	default:
		return nil
	}
	if Queued(i) > 0 {
		tone = "wait"
	}
	hops := make([]Hop, len(labels))
	for k, l := range labels {
		h := Hop{Label: l, State: "todo"}
		switch {
		case k < cur:
			h.State = "done"
		case k == cur:
			h.State, h.Tone = "current", tone
		}
		hops[k] = h
	}
	if i.Status == api.StatusRejected {
		hops[1].Label = "却下"
	}
	return hops
}

// Pager は一覧の前後のページへの導線。
type Pager struct {
	Base     string
	Query    url.Values
	Page     int
	LastPage int
}

func NewPager(base string, q url.Values, page, total, perPage int) Pager {
	qq := url.Values{}
	for k, vs := range q {
		if k != "page" && len(vs) > 0 && vs[0] != "" {
			qq[k] = vs
		}
	}
	if page < 1 {
		page = 1
	}
	return Pager{Base: base, Query: qq, Page: page, LastPage: lastPage(total, perPage)}
}

// PageParam は ?page= を読む（不正なら 1）。
func PageParam(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 || n > 100000 {
		return 1
	}
	return n
}

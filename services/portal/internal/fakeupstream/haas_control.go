package fakeupstream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Headscale はテナントの Headscale の中身（haas-control の偽物が読み書きする）。
type Headscale struct {
	Users       []*HSUser
	Nodes       []*HSNode
	PreAuthKeys []*HSPreAuthKey
	APIKeys     []*HSAPIKey
	Policy      string
	PolicyAt    *time.Time
	// OperatorPrefix は運営用の API キーの接頭辞（一覧に出さず、失効も削除もさせない）。
	OperatorPrefix string
	next           int
}

type HSUser struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	DisplayName string    `json:"display_name"`
	Email       string    `json:"email"`
	Provider    string    `json:"provider"`
	CreatedAt   time.Time `json:"created_at"`
}

type HSUserRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type HSNode struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Hostname        string     `json:"hostname"`
	User            *HSUserRef `json:"user"` // タグ付きの端末は null
	IPAddresses     []string   `json:"ip_addresses"`
	Online          bool       `json:"online"`
	LastSeen        *time.Time `json:"last_seen"`
	Expiry          *time.Time `json:"expiry"`
	Tags            []string   `json:"tags"`
	ApprovedRoutes  []string   `json:"approved_routes"`
	AvailableRoutes []string   `json:"available_routes"`
	CreatedAt       time.Time  `json:"created_at"`
	RegisterMethod  string     `json:"register_method"`
	// hs は subnet_routes を決めるときに、同じ経路を出すほかの端末を見るのに使う（AddNode が入れる）。
	hs *Headscale
}

func (n *HSNode) expired() bool {
	return n.Expiry != nil && n.Expiry.Year() > 1 && !time.Now().Before(*n.Expiry)
}

// serves は端末が経路 r を広告していて、承認されているか。
func (n *HSNode) serves(r string) bool {
	return slices.Contains(n.AvailableRoutes, r) && slices.Contains(n.ApprovedRoutes, r)
}

// subnetRoutes は Headscale（0.29）の subnet_routes をまねる。サブネットの経路は、同じ経路を出す端末のうち
// オンラインのもの 1 台だけ（ここでは ID の小さいもの）が中継する。出口ノードの経路は、広告していて承認されていれば入る。
func (n HSNode) subnetRoutes() []string {
	out := []string{}
	for _, r := range n.AvailableRoutes {
		if !n.serves(r) {
			continue
		}
		if r == "0.0.0.0/0" || r == "::/0" {
			out = append(out, r)
			continue
		}
		if !n.Online || n.expired() || n.hs == nil {
			continue
		}
		var primary *HSNode
		for _, o := range n.hs.Nodes {
			if o.Online && !o.expired() && o.serves(r) && (primary == nil || idLess(o.ID, primary.ID)) {
				primary = o
			}
		}
		if primary != nil && primary.ID == n.ID {
			out = append(out, r)
		}
	}
	return out
}

func idLess(a, b string) bool {
	x, _ := strconv.Atoi(a)
	y, _ := strconv.Atoi(b)
	return x < y
}

// MarshalJSON は haas-control と同じく expired と subnet_routes を足す。
func (n HSNode) MarshalJSON() ([]byte, error) {
	type plain HSNode
	return json.Marshal(struct {
		plain
		Expired      bool     `json:"expired"`
		SubnetRoutes []string `json:"subnet_routes"`
	}{plain(n), n.expired(), n.subnetRoutes()})
}

type HSPreAuthKey struct {
	ID         string     `json:"id"`
	Key        string     `json:"-"`
	User       *HSUserRef `json:"user"`
	Reusable   bool       `json:"reusable"`
	Ephemeral  bool       `json:"ephemeral"`
	Used       bool       `json:"used"`
	Expiration *time.Time `json:"expiration"`
	CreatedAt  time.Time  `json:"created_at"`
	Tags       []string   `json:"tags"`
}

// MarshalJSON は一覧の形（キーの本体は伏せた key_prefix だけ）。
func (k HSPreAuthKey) MarshalJSON() ([]byte, error) {
	type plain HSPreAuthKey
	prefix := ""
	if len(k.Key) > 12 {
		prefix = k.Key[:12] + "***"
	}
	return json.Marshal(struct {
		plain
		KeyPrefix string `json:"key_prefix"`
		Expired   bool   `json:"expired"`
	}{plain(k), prefix, k.Expiration != nil && !time.Now().Before(*k.Expiration)})
}

type HSAPIKey struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	Key        string     `json:"-"`
	Expiration *time.Time `json:"expiration"`
	CreatedAt  time.Time  `json:"created_at"`
	LastSeen   *time.Time `json:"last_seen"`
}

func (k HSAPIKey) MarshalJSON() ([]byte, error) {
	type plain HSAPIKey
	return json.Marshal(struct {
		plain
		DisplayPrefix string `json:"display_prefix"`
		Expired       bool   `json:"expired"`
	}{plain(k), k.Prefix + "***", k.Expiration != nil && !time.Now().Before(*k.Expiration)})
}

func newHeadscale() *Headscale { return &Headscale{OperatorPrefix: "hsop" + randToken()[:6]} }

func (hs *Headscale) nextID() string {
	hs.next++
	return strconv.Itoa(hs.next)
}

// AddUser・AddNode・AddPreAuthKey・AddAPIKey は見本のデータを入れる（ID が空なら振る）。

func (hs *Headscale) AddUser(u HSUser) *HSUser {
	if u.ID == "" {
		u.ID = hs.nextID()
	}
	hs.Users = append(hs.Users, &u)
	return &u
}

func (hs *Headscale) AddNode(n HSNode) *HSNode {
	if n.ID == "" {
		n.ID = hs.nextID()
	}
	if n.Tags == nil {
		n.Tags = []string{}
	}
	if n.ApprovedRoutes == nil {
		n.ApprovedRoutes = []string{}
	}
	if n.AvailableRoutes == nil {
		n.AvailableRoutes = []string{}
	}
	n.hs = hs
	hs.Nodes = append(hs.Nodes, &n)
	return &n
}

func (hs *Headscale) AddPreAuthKey(k HSPreAuthKey) *HSPreAuthKey {
	if k.ID == "" {
		k.ID = hs.nextID()
	}
	if k.Key == "" {
		k.Key = randToken()
	}
	if k.Tags == nil {
		k.Tags = []string{}
	}
	hs.PreAuthKeys = append(hs.PreAuthKeys, &k)
	return &k
}

func (hs *Headscale) AddAPIKey(k HSAPIKey) *HSAPIKey {
	if k.ID == "" {
		k.ID = hs.nextID()
	}
	if k.Prefix == "" {
		k.Prefix = randToken()[:10]
	}
	hs.APIKeys = append(hs.APIKeys, &k)
	return &k
}

func (hs *Headscale) user(id string) *HSUser {
	for _, u := range hs.Users {
		if u.ID == id {
			return u
		}
	}
	return nil
}

func (hs *Headscale) node(id string) *HSNode {
	for _, n := range hs.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

var (
	hsUserRe = regexp.MustCompile(`^[a-z][a-z0-9._@-]{1,62}$`)
	hsNodeRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	hsTagRe  = regexp.MustCompile(`^tag:[a-z][a-z0-9-]{0,62}$`)
	hsAuthRe = regexp.MustCompile(`^[A-Za-z0-9:_-]{8,128}$`)
)

func upstreamRejected(w http.ResponseWriter, msg string) {
	writeErr(w, 422, "upstream_rejected", msg, nil)
}

// control は haas-control の経路（/v1/instances/{id}/hs/…）。
func (h *HaaS) control(w http.ResponseWriter, r *http.Request, caller string, parts []string, route string, in map[string]any) {
	str := func(k string) string { s, _ := in[k].(string); return s }
	actor, role := str("actor_id"), str("actor_role")
	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		actor, role = r.URL.Query().Get("actor_id"), r.URL.Query().Get("actor_role")
	}
	if actor == "" || (role != "user" && role != "admin") {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"actor": "actor_id と actor_role（user か admin）が必要です"})
		return
	}
	if caller == CallerControlUser && role != "user" {
		writeErr(w, 403, "forbidden", "このトークンでは actor_role は user だけを受け付けます", nil)
		return
	}
	it, ok := h.Instances[parts[2]]
	if !ok {
		writeErr(w, 404, "not_found", "インスタンスが見つかりません", nil)
		return
	}
	if role == "user" && it.OwnerID != actor {
		writeErr(w, 403, "forbidden", "自分のインスタンスだけを操作できます", nil)
		return
	}
	if it.Status != "running" {
		writeErr(w, 409, "not_running", "インスタンスが稼働していません", nil)
		return
	}
	if h.Unreachable[it.ID] {
		writeErr(w, 502, "upstream_unavailable", "Headscale に接続できません", nil)
		return
	}
	if h.OperatorKeyRejected[it.ID] {
		writeErr(w, 502, "operator_key_rejected", "運営用のキーが無効になっています。「接続を直す」で作り直してください", nil)
		return
	}
	hs := h.HS[it.ID]
	now := time.Now().UTC()
	pid := func(i int) string {
		if len(parts) > i {
			return parts[i]
		}
		return ""
	}
	sub := strings.TrimPrefix(route, r.Method+" /v1/instances/:id/hs")
	switch r.Method + " " + sub {
	// ユーザー
	case "GET /users":
		writeJSON(w, 200, map[string]any{"items": orEmpty(hs.Users)})
	case "POST /users":
		name := strings.TrimSpace(str("name"))
		if !hsUserRe.MatchString(name) {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"name": "英字で始め、英数字と . _ - @ で 2〜63 文字にしてください"})
			return
		}
		for _, u := range hs.Users {
			if u.Name == name {
				upstreamRejected(w, "creating user: constraint failed: UNIQUE constraint failed: users.name")
				return
			}
		}
		u := hs.AddUser(HSUser{Name: name, DisplayName: str("display_name"), Email: str("email"), CreatedAt: now})
		writeJSON(w, 201, map[string]any{"user": u})
	case "POST /users/:user/rename":
		u := hs.user(pid(5))
		if u == nil {
			writeErr(w, 404, "not_found", "ユーザーが見つかりません", nil)
			return
		}
		name := strings.TrimSpace(str("new_name"))
		if !hsUserRe.MatchString(name) {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"new_name": "英字で始め、英数字と . _ - @ で 2〜63 文字にしてください"})
			return
		}
		u.Name = name
		writeJSON(w, 200, map[string]any{"user": u})
	case "DELETE /users/:user":
		u := hs.user(pid(5))
		if u == nil {
			writeErr(w, 404, "not_found", "ユーザーが見つかりません", nil)
			return
		}
		for _, n := range hs.Nodes {
			if n.User != nil && n.User.ID == u.ID {
				upstreamRejected(w, "deleting user: user not empty: node(s) found")
				return
			}
		}
		hs.Users = slices.DeleteFunc(hs.Users, func(x *HSUser) bool { return x.ID == u.ID })
		w.WriteHeader(204)

	// 端末
	case "GET /nodes":
		writeJSON(w, 200, map[string]any{"items": orEmpty(hs.Nodes)})
	case "GET /nodes/:node":
		n := hs.node(pid(5))
		if n == nil {
			writeErr(w, 404, "not_found", "端末が見つかりません", nil)
			return
		}
		writeJSON(w, 200, map[string]any{"node": n})
	case "POST /nodes/register":
		u := hs.user(str("user_id"))
		auth := strings.TrimSpace(str("auth_id"))
		fields := map[string]string{}
		if u == nil {
			fields["user_id"] = "ユーザーを選んでください"
		}
		if !hsAuthRe.MatchString(auth) {
			fields["auth_id"] = "登録の ID の形ではありません"
		}
		if len(fields) > 0 {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", fields)
			return
		}
		if strings.HasPrefix(auth, "expired") {
			upstreamRejected(w, "registering node: node not found in registration cache")
			return
		}
		ip := fmt.Sprintf("100.64.0.%d", len(hs.Nodes)+10)
		exp := now.Add(180 * 24 * time.Hour)
		n := hs.AddNode(HSNode{Name: "node-" + strings.ToLower(auth[len(auth)-4:]), Hostname: "new-device", User: &HSUserRef{ID: u.ID, Name: u.Name},
			IPAddresses: []string{ip}, Online: true, LastSeen: &now, Expiry: &exp, CreatedAt: now, RegisterMethod: "cli"})
		writeJSON(w, 200, map[string]any{"node": n})
	case "POST /nodes/:node/rename":
		n := hs.node(pid(5))
		if n == nil {
			writeErr(w, 404, "not_found", "端末が見つかりません", nil)
			return
		}
		name := strings.TrimSpace(str("new_name"))
		if !hsNodeRe.MatchString(name) {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"new_name": "小文字の英数字とハイフンで 63 文字までにしてください"})
			return
		}
		n.Name = name
		writeJSON(w, 200, map[string]any{"node": n})
	case "POST /nodes/:node/tags":
		n := hs.node(pid(5))
		if n == nil {
			writeErr(w, 404, "not_found", "端末が見つかりません", nil)
			return
		}
		tags := strList(in["tags"])
		for _, t := range tags {
			if !hsTagRe.MatchString(t) {
				writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"tags": "タグは tag: で始めてください: " + t})
				return
			}
		}
		n.Tags = tags
		writeJSON(w, 200, map[string]any{"node": n})
	case "POST /nodes/:node/routes":
		n := hs.node(pid(5))
		if n == nil {
			writeErr(w, 404, "not_found", "端末が見つかりません", nil)
			return
		}
		// Headscale 0.29 の approve_routes と同じく、広告していない経路も受け付け（前もって承認できる）、
		// 出口ノードの経路は片方だけでも対の両方を承認する
		routes := []string{}
		for _, rt := range strList(in["routes"]) {
			if _, err := netip.ParsePrefix(rt); err != nil {
				writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"routes": "CIDR の形にしてください: " + rt})
				return
			}
			add := []string{rt}
			if rt == "0.0.0.0/0" || rt == "::/0" {
				add = []string{"0.0.0.0/0", "::/0"}
			}
			for _, x := range add {
				if !slices.Contains(routes, x) {
					routes = append(routes, x)
				}
			}
		}
		n.ApprovedRoutes = routes
		writeJSON(w, 200, map[string]any{"node": n})
	case "POST /nodes/:node/expire":
		n := hs.node(pid(5))
		if n == nil {
			writeErr(w, 404, "not_found", "端末が見つかりません", nil)
			return
		}
		n.Expiry, n.Online = &now, false
		writeJSON(w, 200, map[string]any{"node": n})
	case "DELETE /nodes/:node":
		if hs.node(pid(5)) == nil {
			writeErr(w, 404, "not_found", "端末が見つかりません", nil)
			return
		}
		hs.Nodes = slices.DeleteFunc(hs.Nodes, func(x *HSNode) bool { return x.ID == pid(5) })
		w.WriteHeader(204)

	// 事前認証キー
	case "GET /preauthkeys":
		writeJSON(w, 200, map[string]any{"items": orEmpty(hs.PreAuthKeys)})
	case "POST /preauthkeys":
		fields := map[string]string{}
		var ref *HSUserRef
		if uid := str("user_id"); uid != "" {
			u := hs.user(uid)
			if u == nil {
				fields["user_id"] = "ユーザーが見つかりません"
			} else {
				ref = &HSUserRef{ID: u.ID, Name: u.Name}
			}
		}
		tags := strList(in["tags"])
		for _, t := range tags {
			if !hsTagRe.MatchString(t) {
				fields["tags"] = "タグは tag: で始めてください: " + t
			}
		}
		if ref == nil && len(tags) == 0 && fields["user_id"] == "" {
			fields["user_id"] = "ユーザーを選ぶか、タグを指定してください"
		}
		exp, err := time.Parse(time.RFC3339, str("expiration"))
		if err != nil || !exp.After(now) || exp.After(now.AddDate(10, 0, 0)) {
			fields["expiration"] = "期限は今より後、10 年以内にしてください"
		}
		if len(fields) > 0 {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", fields)
			return
		}
		reusable, _ := in["reusable"].(bool)
		ephemeral, _ := in["ephemeral"].(bool)
		k := hs.AddPreAuthKey(HSPreAuthKey{Key: "hskey-auth-" + randToken(), User: ref, Reusable: reusable, Ephemeral: ephemeral,
			Expiration: &exp, CreatedAt: now, Tags: tags})
		writeJSON(w, 201, map[string]any{"pre_auth_key": withKey(k, k.Key)})
	case "POST /preauthkeys/:preauthkey/expire":
		for _, k := range hs.PreAuthKeys {
			if k.ID == pid(5) {
				k.Expiration = &now
				w.WriteHeader(204)
				return
			}
		}
		writeErr(w, 404, "not_found", "キーが見つかりません", nil)
	case "DELETE /preauthkeys/:preauthkey":
		n := len(hs.PreAuthKeys)
		hs.PreAuthKeys = slices.DeleteFunc(hs.PreAuthKeys, func(x *HSPreAuthKey) bool { return x.ID == pid(5) })
		if len(hs.PreAuthKeys) == n {
			writeErr(w, 404, "not_found", "キーが見つかりません", nil)
			return
		}
		w.WriteHeader(204)

	// API キー（運営用のキーは出さない）
	case "GET /apikeys":
		var out []*HSAPIKey
		for _, k := range hs.APIKeys {
			if k.Prefix != hs.OperatorPrefix {
				out = append(out, k)
			}
		}
		writeJSON(w, 200, map[string]any{"items": orEmpty(out)})
	case "POST /apikeys":
		exp, err := time.Parse(time.RFC3339, str("expiration"))
		if err != nil || !exp.After(now) {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"expiration": "期限は未来の時刻にしてください"})
			return
		}
		prefix := randToken()[:10]
		k := hs.AddAPIKey(HSAPIKey{Prefix: prefix, Key: prefix + "." + randToken(), Expiration: &exp, CreatedAt: now})
		writeJSON(w, 201, map[string]any{"api_key": withKey(k, k.Key)})
	case "POST /apikeys/:apikey/expire", "DELETE /apikeys/:apikey":
		prefix := pid(5)
		if prefix == hs.OperatorPrefix {
			writeErr(w, 403, "forbidden", "運営用のキーは操作できません", nil)
			return
		}
		for _, k := range hs.APIKeys {
			if k.Prefix == prefix {
				if r.Method == http.MethodDelete {
					hs.APIKeys = slices.DeleteFunc(hs.APIKeys, func(x *HSAPIKey) bool { return x.Prefix == prefix })
					w.WriteHeader(204)
					return
				}
				k.Expiration = &now
				w.WriteHeader(204)
				return
			}
		}
		writeErr(w, 404, "not_found", "キーが見つかりません", nil)

	// ACL
	case "GET /policy":
		writeJSON(w, 200, map[string]any{"policy": hs.Policy, "updated_at": hs.PolicyAt, "stored": hs.Policy != ""})
	case "POST /policy/check", "PUT /policy":
		pol := str("policy")
		if strings.TrimSpace(pol) == "" {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"policy": "空のポリシーは保存できません"})
			return
		}
		if len(pol) > 512<<10 {
			writeErr(w, 413, "too_large", "ポリシーが大きすぎます", nil)
			return
		}
		if msg := checkHuJSON(pol); msg != "" {
			if msg == errNoRules {
				writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"policy": "acls か grants を 1 つ以上書いてください（空のポリシーはすべてを許可してしまいます）"})
				return
			}
			upstreamRejected(w, msg)
			return
		}
		if r.Method == http.MethodPut {
			hs.Policy, hs.PolicyAt = pol, &now
			writeJSON(w, 200, map[string]any{"policy": pol, "updated_at": now, "stored": true})
			return
		}
		writeJSON(w, 200, map[string]any{"valid": true})
	default:
		writeErr(w, 404, "not_found", "no route "+route, nil)
	}
}

// withKey は作成の応答だけに、キーの本体を入れる。
func withKey(v any, key string) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["key"] = key
	return m
}

func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

var (
	lineComment   = regexp.MustCompile(`(?m)^\s*//.*$|\s//[^"\n]*$`)
	blockComment  = regexp.MustCompile(`(?s)/\*.*?\*/`)
	trailingComma = regexp.MustCompile(`,(\s*[}\]])`)
)

// errNoRules は acls も grants も無いポリシー（haas-control は validation_failed で断る）。
const errNoRules = "no rules"

// checkHuJSON は HuJSON（コメントと末尾のカンマを許す JSON）として読めるかを確かめ、だめなら Headscale に似た文を返す。
func checkHuJSON(src string) string {
	s := blockComment.ReplaceAllString(src, "")
	s = lineComment.ReplaceAllString(s, "")
	s = trailingComma.ReplaceAllString(s, "$1")
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return "parsing policy from bytes: hujson: " + err.Error()
	}
	_, hasACLs := v["acls"]
	_, hasGrants := v["grants"]
	if !hasACLs && !hasGrants {
		return errNoRules
	}
	if acls, ok := v["acls"]; ok {
		list, ok := acls.([]any)
		if !ok {
			return `parsing policy from bytes: "acls" must be a list`
		}
		for i, a := range list {
			m, _ := a.(map[string]any)
			if act, _ := m["action"].(string); act != "accept" {
				return fmt.Sprintf(`parsing policy from bytes: acls[%d]: action %q is not supported, only "accept"`, i, m["action"])
			}
		}
	}
	return ""
}

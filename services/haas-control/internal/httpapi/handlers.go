package httpapi

import (
	"context"
	"net/http"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
)

// 各ハンドラーは、パスと本文を確かめてから authorize（haas-tenant）を呼び、Headscale を呼ぶ。

// ---- ユーザー ----

func (a *API) listUsers(c *call) {
	if !c.authorize() {
		return
	}
	var us []headscale.User
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		us, err = a.hs.ListUsers(ctx, t)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	items := make([]userOut, 0, len(us))
	for i := range us {
		items = append(items, toUser(&us[i]))
	}
	c.json(http.StatusOK, map[string]any{"items": items})
}

func (a *API) createUser(c *call) {
	var in struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
	}
	if !c.decode(&in) {
		return
	}
	fields := map[string]string{}
	if m := validUserName(in.Name); m != "" {
		fields["name"] = m
	}
	if m := validDisplayName(in.DisplayName); m != "" {
		fields["display_name"] = m
	}
	if m := validEmail(in.Email); m != "" {
		fields["email"] = m
	}
	if len(fields) > 0 {
		c.invalid(fields)
		return
	}
	if !c.authorize() {
		return
	}
	var u *headscale.User
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		u, err = a.hs.CreateUser(ctx, t, in.Name, in.DisplayName, in.Email)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	if u == nil {
		c.upstreamError(headscale.ErrUnavailable)
		return
	}
	c.json(http.StatusCreated, map[string]any{"user": toUser(u)})
}

func (a *API) renameUser(c *call) {
	uid, ok := c.pathID("uid")
	if !ok {
		return
	}
	name, ok := c.newName()
	if !ok {
		return
	}
	if m := validUserName(name); m != "" {
		c.invalid(map[string]string{"new_name": m})
		return
	}
	if !c.authorize() {
		return
	}
	var u *headscale.User
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		u, err = a.hs.RenameUser(ctx, t, uid, name)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	if u == nil {
		c.upstreamError(headscale.ErrUnavailable)
		return
	}
	c.json(http.StatusOK, map[string]any{"user": toUser(u)})
}

// newName は名前の変更の本文の新しい名前。new_name で受け取り、無ければ name を読む。
func (c *call) newName() (string, bool) {
	var in struct {
		NewName string `json:"new_name"`
		Name    string `json:"name"`
	}
	if !c.decode(&in) {
		return "", false
	}
	if in.NewName != "" {
		return in.NewName, true
	}
	return in.Name, true
}

func (a *API) deleteUser(c *call) {
	uid, ok := c.pathID("uid")
	if !ok || !c.authorize() {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.DeleteUser(ctx, t, uid)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.noContent()
}

// ---- 端末 ----

func (a *API) listNodes(c *call) {
	if !c.authorize() {
		return
	}
	var ns []headscale.Node
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		ns, err = a.hs.ListNodes(ctx, t)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	now := a.now()
	items := make([]nodeOut, 0, len(ns))
	for i := range ns {
		items = append(items, toNode(&ns[i], now))
	}
	c.json(http.StatusOK, map[string]any{"items": items})
}

func (a *API) respondNode(c *call, n *headscale.Node, err error) {
	if err != nil {
		c.upstreamError(err)
		return
	}
	c.json(http.StatusOK, map[string]any{"node": toNode(n, a.now())})
}

func (a *API) getNode(c *call) {
	nid, ok := c.pathID("nid")
	if !ok || !c.authorize() {
		return
	}
	var n *headscale.Node
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		n, err = a.hs.GetNode(ctx, t, nid)
		return err
	})
	a.respondNode(c, n, err)
}

func (a *API) renameNode(c *call) {
	nid, ok := c.pathID("nid")
	if !ok {
		return
	}
	name, ok := c.newName()
	if !ok {
		return
	}
	if m := validNodeName(name); m != "" {
		c.invalid(map[string]string{"new_name": m})
		return
	}
	if !c.authorize() {
		return
	}
	var n *headscale.Node
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		n, err = a.hs.RenameNode(ctx, t, nid, name)
		return err
	})
	a.respondNode(c, n, err)
}

func (a *API) setNodeTags(c *call) {
	nid, ok := c.pathID("nid")
	if !ok {
		return
	}
	var in struct {
		Tags *[]string `json:"tags"`
	}
	if !c.decode(&in) {
		return
	}
	if in.Tags == nil {
		c.invalid(map[string]string{"tags": "必須です"})
		return
	}
	tags, m := validTags(*in.Tags)
	if m == "" && len(tags) == 0 {
		// Headscale はタグの付いた端末からタグをすべて外すことを断る（ユーザーの端末に戻せない）
		m = "1 つ以上指定してください（タグをすべて外すことはできません）"
	}
	if m != "" {
		c.invalid(map[string]string{"tags": m})
		return
	}
	if !c.authorize() {
		return
	}
	var n *headscale.Node
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		n, err = a.hs.SetTags(ctx, t, nid, tags)
		return err
	})
	a.respondNode(c, n, err)
}

func (a *API) setNodeRoutes(c *call) {
	nid, ok := c.pathID("nid")
	if !ok {
		return
	}
	var in struct {
		Routes *[]string `json:"routes"`
	}
	if !c.decode(&in) {
		return
	}
	if in.Routes == nil {
		c.invalid(map[string]string{"routes": "必須です（すべて取り消すなら空の配列）"})
		return
	}
	routes, m := validRoutes(*in.Routes)
	if m != "" {
		c.invalid(map[string]string{"routes": m})
		return
	}
	if !c.authorize() {
		return
	}
	var n *headscale.Node
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		n, err = a.hs.SetApprovedRoutes(ctx, t, nid, routes)
		return err
	})
	a.respondNode(c, n, err)
}

func (a *API) expireNode(c *call) {
	nid, ok := c.pathID("nid")
	if !ok || !c.authorize() {
		return
	}
	var n *headscale.Node
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		n, err = a.hs.ExpireNode(ctx, t, nid)
		return err
	})
	a.respondNode(c, n, err)
}

func (a *API) deleteNode(c *call) {
	nid, ok := c.pathID("nid")
	if !ok || !c.authorize() {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.DeleteNode(ctx, t, nid)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.noContent()
}

// registerNode は、クライアントに表示された登録の ID を、指定したユーザーの端末として承認する。
// Headscale の /auth/register はユーザーを名前で受け取るので、ID から名前を引いてから渡す。
func (a *API) registerNode(c *call) {
	var in struct {
		UserID flexID `json:"user_id"`
		AuthID string `json:"auth_id"`
	}
	if !c.decode(&in) {
		return
	}
	fields := map[string]string{}
	uid, ok := parseID(string(in.UserID))
	if !ok {
		fields["user_id"] = "ユーザーの ID（1 以上の整数）を指定してください"
	}
	if !authIDRe.MatchString(in.AuthID) {
		fields["auth_id"] = "クライアントに表示された hskey-authreq- で始まる ID を指定してください"
	}
	if len(fields) > 0 {
		c.invalid(fields)
		return
	}
	if !c.authorize() {
		return
	}
	var u *headscale.User
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		u, err = a.hs.GetUser(ctx, t, uid)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	if u == nil {
		c.notFound("ユーザーが見つかりません")
		return
	}
	var n *headscale.Node
	err = c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		n, err = a.hs.AuthRegister(ctx, t, u.Name, in.AuthID)
		return err
	})
	a.respondNode(c, n, err)
}

// ---- 事前認証キー ----

func (a *API) listPreAuthKeys(c *call) {
	if !c.authorize() {
		return
	}
	var ks []headscale.PreAuthKey
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		ks, err = a.hs.ListPreAuthKeys(ctx, t)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	now := a.now()
	items := make([]preAuthKeyOut, 0, len(ks))
	for i := range ks {
		items = append(items, toPreAuthKey(&ks[i], now))
	}
	c.json(http.StatusOK, map[string]any{"items": items})
}

func (a *API) createPreAuthKey(c *call) {
	var in struct {
		UserID     flexID   `json:"user_id"`
		Reusable   bool     `json:"reusable"`
		Ephemeral  bool     `json:"ephemeral"`
		Expiration string   `json:"expiration"`
		Tags       []string `json:"tags"`
	}
	if !c.decode(&in) {
		return
	}
	fields := map[string]string{}
	var uid uint64
	if in.UserID != "" {
		var ok bool
		if uid, ok = parseID(string(in.UserID)); !ok {
			fields["user_id"] = "ユーザーの ID（1 以上の整数）を指定してください"
		}
	}
	exp, m := validExpiration(in.Expiration, a.now())
	if m != "" {
		fields["expiration"] = m
	}
	tags, m := validTags(in.Tags)
	if m != "" {
		fields["tags"] = m
	}
	if in.UserID == "" && len(in.Tags) == 0 {
		// Headscale は持ち主もタグも無いキーを断る
		fields["user_id"] = "ユーザーかタグのどちらかを指定してください"
	}
	if len(fields) > 0 {
		c.invalid(fields)
		return
	}
	if !c.authorize() {
		return
	}
	var k *headscale.PreAuthKey
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		k, err = a.hs.CreatePreAuthKey(ctx, t, headscale.CreatePreAuthKeyInput{
			UserID: uid, Reusable: in.Reusable, Ephemeral: in.Ephemeral, Expiration: exp, Tags: tags,
		})
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	out := toPreAuthKey(k, a.now())
	// キーの本体は作成の応答でだけ返す
	out.Key = k.Key
	out.KeyPrefix = maskedAuthKey(k.Key)
	c.json(http.StatusCreated, map[string]any{"pre_auth_key": out})
}

// maskedAuthKey は事前認証キーの本体（hskey-auth-<12 文字>-<秘密>）を一覧と同じ伏せた形にする。
func maskedAuthKey(key string) string {
	const p = "hskey-auth-"
	if len(key) > len(p)+13 && key[:len(p)] == p && key[len(p)+12] == '-' {
		return key[:len(p)+12] + "-***"
	}
	return ""
}

func (a *API) expirePreAuthKey(c *call) {
	kid, ok := c.pathID("kid")
	if !ok || !c.authorize() {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.ExpirePreAuthKey(ctx, t, kid)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.noContent()
}

func (a *API) deletePreAuthKey(c *call) {
	kid, ok := c.pathID("kid")
	if !ok || !c.authorize() {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.DeletePreAuthKey(ctx, t, kid)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.noContent()
}

// ---- API キー ----

// operatorPrefix は運営用の API キーの接頭辞。分からなければ 500 を返して false（運営用のキーを見分けられないまま操作させない）。
func (c *call) operatorPrefix() (string, bool) {
	if c.ctl.APIKeyPrefix == "" {
		c.internal("運営用の API キーの接頭辞が分かりません")
		return "", false
	}
	return c.ctl.APIKeyPrefix, true
}

func (a *API) listAPIKeys(c *call) {
	if !c.authorize() {
		return
	}
	op, ok := c.operatorPrefix()
	if !ok {
		return
	}
	var ks []headscale.APIKey
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		ks, err = a.hs.ListAPIKeys(ctx, t)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	now := a.now()
	items := make([]apiKeyOut, 0, len(ks))
	for i := range ks {
		o := toAPIKey(&ks[i], now)
		// 運営用のキーは一覧に出さない。接頭辞を読めないキーも、運営用でないと言い切れないので出さない
		if o.Prefix == "" || o.Prefix == op {
			continue
		}
		items = append(items, o)
	}
	c.json(http.StatusOK, map[string]any{"items": items})
}

func (a *API) createAPIKey(c *call) {
	var in struct {
		Expiration string `json:"expiration"`
	}
	if !c.decode(&in) {
		return
	}
	exp, m := validExpiration(in.Expiration, a.now())
	if m != "" {
		c.invalid(map[string]string{"expiration": m})
		return
	}
	if !c.authorize() {
		return
	}
	var key string
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		key, err = a.hs.CreateAPIKey(ctx, t, exp)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	p := headscale.APIKeyPrefix(key)
	out := apiKeyOut{Prefix: p, DisplayPrefix: displayAPIKeyPrefix(p), Expiration: ts(&exp)}
	// 一覧から ID と作成の時刻を埋める（取れなくても作成は済んでいるので、キーの本体は返す）
	if p != "" {
		var ks []headscale.APIKey
		if err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
			ks, err = a.hs.ListAPIKeys(ctx, t)
			return err
		}); err == nil {
			for i := range ks {
				if headscale.NormalizeAPIKeyPrefix(ks[i].Prefix) == p {
					out = toAPIKey(&ks[i], a.now())
					break
				}
			}
		}
	}
	// キーの本体は作成の応答でだけ返す
	out.Key = key
	c.json(http.StatusCreated, map[string]any{"api_key": out})
}

// apiKeyTarget はパスの接頭辞を読み、運営用のキーなら 404 を返して false（一覧に出さないキーは無いものとして扱う）。
func (c *call) apiKeyTarget() (string, bool) {
	p := headscale.NormalizeAPIKeyPrefix(c.r.PathValue("prefix"))
	if p == "" {
		c.notFound("パスが見つかりません")
		return "", false
	}
	if !c.authorize() {
		return "", false
	}
	op, ok := c.operatorPrefix()
	if !ok {
		return "", false
	}
	if p == op {
		c.notFound("API キーが見つかりません")
		return "", false
	}
	return p, true
}

func (a *API) expireAPIKey(c *call) {
	p, ok := c.apiKeyTarget()
	if !ok {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.ExpireAPIKey(ctx, t, p)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.noContent()
}

func (a *API) deleteAPIKey(c *call) {
	p, ok := c.apiKeyTarget()
	if !ok {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.DeleteAPIKey(ctx, t, p)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.noContent()
}

// ---- ポリシー ----

func (a *API) getPolicy(c *call) {
	if !c.authorize() {
		return
	}
	var p *headscale.Policy
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		p, err = a.hs.GetPolicy(ctx, t)
		return err
	})
	if headscale.IsPolicyNotFound(err) {
		// まだ一度も保存していない（Headscale は全許可で動いている）
		c.json(http.StatusOK, policyOut{})
		return
	}
	if err != nil {
		c.upstreamError(err)
		return
	}
	c.json(http.StatusOK, toPolicy(p))
}

func (c *call) policyInput() (string, bool) {
	var in struct {
		Policy *string `json:"policy"`
	}
	if !c.decode(&in) {
		return "", false
	}
	if m := validPolicy(in.Policy); m != "" {
		c.invalid(map[string]string{"policy": m})
		return "", false
	}
	return *in.Policy, true
}

func (a *API) checkPolicy(c *call) {
	p, ok := c.policyInput()
	if !ok || !c.authorize() {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.CheckPolicy(ctx, t, p)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	c.json(http.StatusOK, map[string]bool{"valid": true})
}

// putPolicy は、先に policy/check で確かめてから保存する。
func (a *API) putPolicy(c *call) {
	p, ok := c.policyInput()
	if !ok || !c.authorize() {
		return
	}
	if err := c.upstream(func(ctx context.Context, t headscale.Target) error {
		return a.hs.CheckPolicy(ctx, t, p)
	}); err != nil {
		c.upstreamError(err)
		return
	}
	var saved *headscale.Policy
	err := c.upstream(func(ctx context.Context, t headscale.Target) (err error) {
		saved, err = a.hs.SetPolicy(ctx, t, p)
		return err
	})
	if err != nil {
		c.upstreamError(err)
		return
	}
	c.json(http.StatusOK, toPolicy(saved))
}

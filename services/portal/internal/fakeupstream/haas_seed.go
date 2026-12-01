package fakeupstream

import (
	"fmt"
	"time"
)

// HaaSUserClientID は HaaS の利用者ポータルの OIDC のクライアント（auth の clients.yaml の haas-user-portal）。
const HaaSUserClientID = "haas-user-portal"

// SeedHaaSClient は HaaS の利用者ポータルを OIDC のクライアントとして登録する。
func (f *Fake) SeedHaaSClient(portalURL, secret string) {
	f.AddClient(HaaSUserClientID, OIDCClient{
		Secret:         secret,
		RedirectURIs:   []string{portalURL + "/auth/callback"},
		PostLogoutURIs: []string{portalURL + "/"},
	})
}

// 見本の HaaS のインスタンス（devmock、試験、撮影で使う）。
const (
	HOffice  = "01JHINST000000000OFFICEVPN" // 稼働中。ユーザー、端末、キー、ポリシー、設定あり
	HHome    = "01JHINST0000000000HOMELABX" // 稼働中。まだ空（ユーザーなし、ポリシーなし）。期限まで 8 日
	HDev     = "01JHINST00000000000DEVNETX" // 稼働中。設定の変更を巻き戻した
	HEdge    = "01JHINST000000000EDGEMESHX" // 構築中
	HTest    = "01JHINST000000000TESTMESHX" // 変更中（設定の変更）
	HQueue   = "01JHINST00000000QUEUEMESHX" // 構築の順番待ち
	HBranch  = "01JHINST0000000BRANCHVPNXX" // 承認待ち
	HOld     = "01JHINST0000000000OLDMESHX" // 構築に失敗
	HGone    = "01JHINST000000000GONEMESHX" // 期限切れで削除
	HOthers  = "01JHINST00000000NOCTAILNET" // 田中さんのもの
	HPending = "01JHINST000000000LABTAILXX" // 鈴木さんの申請（承認待ち）
)

// Reset は状態をすべて消して、見本のデータに戻す（devmock の撮影用）。
func (h *HaaS) Reset() {
	h.Mu(func() {
		h.Instances, h.Events, h.HS = map[string]*HInstance{}, map[string][]Event{}, map[string]*Headscale{}
		h.Unreachable, h.OperatorKeyRejected, h.lastChange = map[string]bool{}, map[string]bool{}, map[string]time.Time{}
		h.FailNext, h.Calls, h.Jobs = map[string]FakeError{}, nil, JobBook{}
	})
	h.Seed()
}

// Seed は見本のデータを入れる。
func (h *HaaS) Seed() {
	now := time.Now().UTC().Truncate(time.Minute)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	in := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	day := 24 * time.Hour

	sato := struct{ id, email, name string }{SatoID, DemoUserEmail, "佐藤 健"}
	add := func(id, hid, status string, owner struct{ id, email, name string }, created time.Duration, mod func(*HInstance)) {
		it := HInstance{ID: id, HeadscaleID: hid, Status: status, OwnerID: owner.id, OwnerEmail: owner.email, OwnerName: owner.name,
			CreatedAt: ago(created), UpdatedAt: ago(created / 2)}
		if mod != nil {
			mod(&it)
		}
		h.AddInstance(it)
		h.AddEvent(Event{InstanceID: id, ActorID: owner.id, ActorRole: "user", Type: "requested", Detail: map[string]any{"headscale_id": hid}, CreatedAt: ago(created)})
	}
	built := func(expires time.Duration) func(*HInstance) {
		return func(i *HInstance) {
			i.HeadscaleVersion, i.HeadscaleImage, i.ExpiresAt = HeadscaleVersion, HeadscaleImage, in(expires)
		}
	}

	add(HOffice, "office-vpn", "running", sato, 20*day, func(i *HInstance) {
		built(40 * day)(i)
		i.Note = "事務所と自宅の端末をつなぐのに使います。"
		s := defaultHSettings("office-vpn")
		dns := s["dns"].(map[string]any)
		dns["base_domain"] = "office.tailnet.internal"
		dns["nameservers"] = map[string]any{"global": []any{"1.1.1.1", "9.9.9.9"}, "split": map[string]any{"corp.example.com": []any{"10.20.0.53"}}}
		dns["search_domains"] = []any{"corp.example.com"}
		dns["extra_records"] = []any{map[string]any{"name": "nas.office.tailnet.internal", "type": "A", "value": "100.64.0.5"}}
		i.Settings = s
	})
	h.AddEvent(Event{InstanceID: HOffice, ActorID: AdminID, ActorRole: "admin", Type: "approved", CreatedAt: ago(20*day - 2*time.Hour)})
	h.AddEvent(Event{InstanceID: HOffice, ActorRole: "system", Type: "job_succeeded", Detail: map[string]any{"job_type": "provision", "attempts": 1, "headscale_version": HeadscaleVersion}, CreatedAt: ago(20*day - 2*time.Hour - 3*time.Minute)})
	h.Headscale(HOffice, func(hs *Headscale) {
		sk := hs.AddUser(HSUser{Name: "sato", DisplayName: "佐藤 健", Email: DemoUserEmail, CreatedAt: ago(19 * day)})
		lab := hs.AddUser(HSUser{Name: "lab", DisplayName: "検証用", CreatedAt: ago(18 * day)})
		hs.AddUser(HSUser{Name: "guest", CreatedAt: ago(2 * day)})
		ref := func(u *HSUser) *HSUserRef { return &HSUserRef{ID: u.ID, Name: u.Name} }
		seen := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
		hs.AddNode(HSNode{Name: "sato-macbook", Hostname: "Sato-MacBook-Pro", User: ref(sk), IPAddresses: []string{"100.64.0.1", "fd7a:115c:a1e0::1"},
			Online: true, LastSeen: seen(0), Expiry: in(160 * day), CreatedAt: ago(19 * day), RegisterMethod: "auth_key"})
		hs.AddNode(HSNode{Name: "sato-iphone", Hostname: "iPhone", User: ref(sk), IPAddresses: []string{"100.64.0.2", "fd7a:115c:a1e0::2"},
			Online: false, LastSeen: seen(3 * time.Hour), Expiry: in(160 * day), CreatedAt: ago(19 * day)})
		hs.AddNode(HSNode{Name: "office-router", Hostname: "office-router", User: ref(lab), IPAddresses: []string{"100.64.0.3", "fd7a:115c:a1e0::3"},
			Online: true, LastSeen: seen(0), Tags: []string{"tag:router"}, AvailableRoutes: []string{"10.20.0.0/24", "10.30.0.0/24"},
			ApprovedRoutes: []string{"10.20.0.0/24"}, CreatedAt: ago(18 * day)})
		hs.AddNode(HSNode{Name: "nas", Hostname: "synology-ds220", IPAddresses: []string{"100.64.0.5", "fd7a:115c:a1e0::5"},
			Online: false, LastSeen: seen(9 * day), Tags: []string{"tag:server"}, CreatedAt: ago(15 * day)})
		hs.AddPreAuthKey(HSPreAuthKey{User: &HSUserRef{ID: lab.ID, Name: lab.Name}, Reusable: true, Expiration: in(6 * day), CreatedAt: ago(1 * day), Tags: []string{"tag:server"}})
		hs.AddPreAuthKey(HSPreAuthKey{User: &HSUserRef{ID: sk.ID, Name: sk.Name}, Used: true, Expiration: in(-18 * day), CreatedAt: ago(19 * day)})
		hs.AddPreAuthKey(HSPreAuthKey{User: &HSUserRef{ID: sk.ID, Name: sk.Name}, Ephemeral: true, Expiration: in(20 * time.Hour), CreatedAt: ago(4 * time.Hour)})
		hs.AddAPIKey(HSAPIKey{Prefix: hs.OperatorPrefix, Expiration: in(3650 * day), CreatedAt: ago(20 * day)})
		hs.AddAPIKey(HSAPIKey{Prefix: "k3x9q2mzt7", Expiration: in(70 * day), CreatedAt: ago(20 * day), LastSeen: seen(2 * time.Hour)})
		hs.AddAPIKey(HSAPIKey{Prefix: "a81fh2kw0c", Expiration: in(-5 * day), CreatedAt: ago(95 * day)})
		// 経路の見本（ID がずれないよう、キーのあとに足す）：
		//   office-router（上）  10.20.0.0/24 を中継している（有効）、10.30.0.0/24 は承認待ち
		//   office-router-2       10.20.0.0/24 を承認済みだが、office-router が中継している（待機）
		//   home-gw               出口ノード（承認済み）と 192.168.10.0/24（有効）。192.168.20.0/24 は広告をやめた承認済みの経路
		//   lab-exit              出口ノードとして広告している（承認待ち）
		//   old-gw                オフライン。10.40.0.0/24 を承認済み（ほかに中継する端末が無い）
		tagged := func(name, host string, ip int, online bool, last time.Duration, avail, approved []string, tags ...string) {
			hs.AddNode(HSNode{Name: name, Hostname: host, IPAddresses: []string{fmt.Sprintf("100.64.0.%d", ip), fmt.Sprintf("fd7a:115c:a1e0::%d", ip)},
				Online: online, LastSeen: seen(last), Expiry: in(150 * day), Tags: tags, AvailableRoutes: avail, ApprovedRoutes: approved,
				CreatedAt: ago(10 * day), RegisterMethod: "auth_key"})
		}
		tagged("office-router-2", "office-router-2", 6, true, 0, []string{"10.20.0.0/24"}, []string{"10.20.0.0/24"}, "tag:router")
		hs.AddNode(HSNode{Name: "home-gw", Hostname: "raspberrypi", User: ref(sk), IPAddresses: []string{"100.64.0.7", "fd7a:115c:a1e0::7"},
			Online: true, LastSeen: seen(0), Expiry: in(150 * day), CreatedAt: ago(12 * day), RegisterMethod: "auth_key",
			AvailableRoutes: []string{"0.0.0.0/0", "::/0", "192.168.10.0/24"},
			ApprovedRoutes:  []string{"0.0.0.0/0", "::/0", "192.168.10.0/24", "192.168.20.0/24"}})
		hs.AddNode(HSNode{Name: "lab-exit", Hostname: "lab-exit", User: ref(lab), IPAddresses: []string{"100.64.0.8", "fd7a:115c:a1e0::8"},
			Online: true, LastSeen: seen(0), Expiry: in(150 * day), CreatedAt: ago(1 * day), RegisterMethod: "cli",
			AvailableRoutes: []string{"0.0.0.0/0", "::/0"}})
		tagged("old-gw", "old-gw", 9, false, 2*day, []string{"10.40.0.0/24"}, []string{"10.40.0.0/24"}, "tag:router")
		hs.Policy = `{
  // 事務所の端末どうしと、ルーター経由の社内網だけを許可する
  "groups": {
    "group:staff": ["sato@"]
  },
  "tagOwners": {
    "tag:router": ["group:staff"],
    "tag:server": ["group:staff"]
  },
  "acls": [
    {"action": "accept", "src": ["group:staff"], "dst": ["*:*"]},
    {"action": "accept", "src": ["tag:router"], "dst": ["tag:server:445"]},
  ],
}
`
		hs.PolicyAt = in(-3 * day)
	})

	add(HHome, "home-lab", "running", sato, 52*day, built(8*day+6*time.Hour))
	add(HDev, "dev-net", "running", sato, 30*day, func(i *HInstance) {
		built(30 * day)(i)
		i.LastRollbackAt = in(-(time.Hour + 20*time.Minute))
		i.LastError = "reconfigure: headscale did not become healthy within 3m0s\nFATAL: oidc: failed to get provider: Get \"https://login.example.invalid/.well-known/openid-configuration\": dial tcp: lookup login.example.invalid: no such host\nrolled back to the previous config.yaml"
	})
	h.AddEvent(Event{InstanceID: HDev, ActorID: SatoID, ActorRole: "user", Type: "settings_changed", CreatedAt: ago(2 * time.Hour)})
	h.AddEvent(Event{InstanceID: HDev, ActorRole: "system", Type: "reconfigure_rolled_back", Detail: map[string]any{"job_type": "reconfigure"}, CreatedAt: ago(time.Hour + 20*time.Minute)})
	add(HEdge, "edge-mesh", "provisioning", sato, 25*time.Minute, nil)
	h.AddEvent(Event{InstanceID: HEdge, ActorID: AdminID, ActorRole: "admin", Type: "approved", CreatedAt: ago(4 * time.Minute)})
	add(HTest, "test-mesh", "updating", sato, 9*day, built(51*day))
	add(HQueue, "queue-mesh", "approved", sato, 50*time.Minute, func(i *HInstance) { i.QueuePosition = 1 })
	add(HBranch, "branch-vpn", "pending", sato, 2*time.Hour, func(i *HInstance) { i.Note = "支店の機器を遠隔で保守するのに使います。" })
	add(HOld, "old-mesh", "failed", sato, 3*day, func(i *HInstance) {
		i.FailedJobType = "provision"
		i.LastError = "headscale did not become healthy within 3m0s\ncontainer haas-t-old-mesh-headscale-1: exited (1)\nlast log: FATAL: fetching DERP map: Get \"https://controlplane.tailscale.com/derpmap/default\": context deadline exceeded"
	})
	h.AddEvent(Event{InstanceID: HOld, ActorRole: "system", Type: "job_failed", Detail: map[string]any{"job_type": "provision", "attempts": 3}, CreatedAt: ago(3*day - 2*time.Hour)})
	add(HGone, "gone-mesh", "deleted", sato, 70*day, func(i *HInstance) {
		i.HeadscaleVersion, i.HeadscaleImage = HeadscaleVersion, HeadscaleImage
		i.ExpiresAt = in(-3 * day)
		t := ago(3*day - 20*time.Minute)
		i.UpdatedAt, i.DeletedAt, i.DeleteReason = t, &t, "expired"
	})
	add(HOthers, "noc-tailnet", "running", struct{ id, email, name string }{TanakaID, "tanaka@example.org", "田中 美咲"}, 28*day, built(32*day))
	h.Headscale(HOthers, func(hs *Headscale) {
		hs.AddUser(HSUser{Name: "tanaka", CreatedAt: ago(27 * day)})
	})
	add(HPending, "lab-tail", "pending", struct{ id, email, name string }{"01JUSER00000000000000SUZUKI", "suzuki.r@example.jp", "鈴木 亮"}, 5*time.Hour, func(i *HInstance) {
		i.Note = "研究室の検証用の tailnet として使います。"
	})
	h.Mu(func() { h.seedJobs(now) })
}

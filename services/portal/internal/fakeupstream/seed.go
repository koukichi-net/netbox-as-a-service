package fakeupstream

import "time"

// 見本のアカウントと OIDC のクライアント（devmock とテストで使う）。
const (
	DemoUserEmail = "sato@example.net"
	DemoAdmin     = "admin@naas.example"

	SatoID   = "01JUSER0000000000000000SATO"
	TanakaID = "01JUSER00000000000000TANAKA"
	AdminID  = "01JUSER00000000000000ADMIN1"
	Admin2ID = "01JUSER00000000000000ADMIN2"

	UserClientID  = "naas-user-portal"
	AdminClientID = "naas-admin-portal"
)

// SeedClients は 2 つのポータルを OIDC のクライアントとして登録する（auth の clients.yaml と同じ形）。
func (f *Fake) SeedClients(userPortalURL, adminPortalURL, userSecret, adminSecret string) {
	f.AddClient(UserClientID, OIDCClient{
		Secret:         userSecret,
		RedirectURIs:   []string{userPortalURL + "/auth/callback"},
		PostLogoutURIs: []string{userPortalURL + "/"},
	})
	f.AddClient(AdminClientID, OIDCClient{
		Secret:         adminSecret,
		RedirectURIs:   []string{adminPortalURL + "/auth/callback"},
		PostLogoutURIs: []string{adminPortalURL + "/login"},
		RequiredGroup:  adminGroup,
	})
}

// Seed は全状態のインスタンスを含む見本のデータを入れる。
func (f *Fake) Seed() {
	now := time.Now().UTC().Truncate(time.Minute)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	in := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	// onJSTDay は、日本時間で今日から days 日後の hour 時（portal は残りの日数を日本時間の日付の差で数えるので、
	// 残りの日数を時刻によらず決めたいときに使う）。
	onJSTDay := func(days, hour int) *time.Time {
		j := now.In(time.FixedZone("JST", 9*60*60))
		t := time.Date(j.Year(), j.Month(), j.Day()+days, hour, 0, 0, 0, j.Location()).UTC()
		return &t
	}
	day := 24 * time.Hour
	const image = "naas-netbox:4.3.2-0123456789ab"

	f.Plugins = []Plugin{
		{Key: "netbox_topology_views", Name: "Topology Views", Version: "4.2.1", Homepage: "https://github.com/netbox-community/netbox-topology-views",
			Summary: "機器とケーブルの接続をトポロジー図で表示します"},
		{Key: "netbox_bgp", Name: "BGP", Version: "0.15.0", Homepage: "https://github.com/netbox-community/netbox-bgp",
			Summary: "BGP のセッション、ピアグループ、ルーティングポリシーを管理します"},
		{Key: "netbox_floorplan", Name: "Floorplan", Version: "0.6.0", Homepage: "https://github.com/netbox-community/netbox-floorplan-plugin",
			Summary: "サイトの平面図にラックや機器を配置します"},
		{Key: "netbox_inventory", Name: "Inventory", Version: "2.3.0", Homepage: "https://github.com/ArnesSI/netbox-inventory",
			Summary: "予備品や購入品など、設置前の資産を管理します"},
		{Key: "netbox_qrcode", Name: "QR Code", Version: "0.0.17", Homepage: "https://github.com/netbox-community/netbox-qrcode",
			Summary: "機器やケーブルに貼るラベル用の QR コードを作ります"},
		{Key: "netbox_lifecycle", Name: "Lifecycle", Version: "1.1.4", Homepage: "https://github.com/DanSheps/netbox-lifecycle",
			Summary: "保守契約とサポート終了日を記録します"},
	}

	sato := f.AddUser(User{ID: SatoID, Email: DemoUserEmail, DisplayName: "佐藤 健", EmailVerified: true, PasskeyCount: 2, CreatedAt: ago(40 * day)})
	tanaka := f.AddUser(User{ID: TanakaID, Email: "tanaka@example.org", DisplayName: "田中 美咲", EmailVerified: true, PasskeyCount: 1, CreatedAt: ago(31 * day)})
	suzuki := f.AddUser(User{ID: "01JUSER00000000000000SUZUKI", Email: "suzuki.r@example.jp", DisplayName: "鈴木 亮", EmailVerified: true, CreatedAt: ago(3 * day)})
	yamamoto := f.AddUser(User{ID: "01JUSER000000000000YAMAMOTO", Email: "yamamoto@lab.example.com", DisplayName: "山本 直樹", EmailVerified: true, Groups: []string{"lab-staff"}, CreatedAt: ago(2 * day)})
	f.AddUser(User{ID: "01JUSER0000000000000UNVERIF", Email: "unverified@example.net", DisplayName: "伊藤 彩", CreatedAt: ago(1 * day)})
	f.AddUser(User{ID: "01JUSER0000000000000DISABLD", Email: "disabled@example.net", DisplayName: "高橋 誠", EmailVerified: true, Disabled: true, CreatedAt: ago(20 * day)})
	admin := f.AddUser(User{ID: AdminID, Email: DemoAdmin, DisplayName: "NaaS 運営", Groups: []string{adminGroup}, EmailVerified: true, PasskeyCount: 1, CreatedAt: ago(60 * day)})
	f.AddUser(User{ID: Admin2ID, Email: "ops@naas.example", DisplayName: "運用 当番", Groups: []string{adminGroup}, EmailVerified: true, CreatedAt: ago(50 * day)})

	add := func(id, nbid, status string, owner *User, created time.Duration, plugins []string, mod func(*Instance)) {
		in := Instance{ID: id, NetboxID: nbid, Status: status, OwnerID: owner.ID, Plugins: plugins, CreatedAt: ago(created), UpdatedAt: ago(created / 2)}
		if mod != nil {
			mod(&in)
		}
		f.AddInstance(in)
		f.AddEvent(Event{InstanceID: id, ActorID: owner.ID, ActorRole: "user", Type: "requested", Detail: map[string]any{"netbox_id": nbid, "plugins": plugins}, CreatedAt: ago(created)})
	}
	built := func(version string, expires time.Duration) func(*Instance) {
		return func(i *Instance) {
			i.NetboxVersion, i.NetboxImage, i.ExpiresAt = version, image, in(expires)
		}
	}

	add("01JINST00000000000LABTOKYO", "lab-tokyo", "running", sato, 15*day, []string{"netbox_topology_views", "netbox_bgp"}, func(i *Instance) {
		built("4.3.2", 45*day)(i)
		i.Note = "検証ラボの IPAM とラック管理に使います。"
		i.MCPEnabled = true
	})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABTOKYO", ActorID: admin.ID, ActorRole: "admin", Type: "approved", CreatedAt: ago(15*day - 3*time.Hour)})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABTOKYO", ActorRole: "system", Type: "job_started", Detail: map[string]any{"job_type": "provision", "attempts": 1}, CreatedAt: ago(15*day - 3*time.Hour - time.Minute)})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABTOKYO", ActorRole: "system", Type: "job_succeeded", Detail: map[string]any{"job_type": "provision", "attempts": 1, "netbox_version": "4.3.2", "netbox_image": image}, CreatedAt: ago(15*day - 3*time.Hour - 5*time.Minute)})

	// 有効期限が近いもの（延長できる・残りわずか）
	add("01JINST000000000000LABKOBE", "lab-kobe", "running", sato, 52*day, []string{"netbox_inventory"}, built("4.3.2", 8*day+6*time.Hour))
	// lab-nara は「あと 2 日」（日本時間の明後日の 15 時。今から 2 日 3 時間後にすると、日本時間の 21 時以降は「あと 3 日」になる）
	add("01JINST000000000000LABNARA", "lab-nara", "running", sato, 58*day, nil, func(i *Instance) {
		built("4.3.1", 0)(i)
		i.ExpiresAt = onJSTDay(2, 15)
	})
	// プラグインの変更に失敗して元に戻したもの
	add("01JINST00000000000LABSENDA", "lab-sendai", "running", sato, 30*day, []string{"netbox_topology_views"}, func(i *Instance) {
		built("4.3.2", 30*day)(i)
		i.LastRollbackAt = in(-(time.Hour + 30*time.Minute))
		i.LastError = "reconfigure: netbox did not become healthy within 15m0s\nplugin netbox_floorplan: django.core.exceptions.ImproperlyConfigured: netbox_floorplan requires NetBox >= 4.4\nrolled back to: netbox_topology_views"
	})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABSENDA", ActorID: sato.ID, ActorRole: "user", Type: "plugins_changed", Detail: map[string]any{"old": []string{"netbox_topology_views"}, "new": []string{"netbox_topology_views", "netbox_floorplan"}}, CreatedAt: ago(2 * time.Hour)})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABSENDA", ActorRole: "system", Type: "reconfigure_rolled_back", Detail: map[string]any{"job_type": "reconfigure", "restored_plugins": []string{"netbox_topology_views"}, "failed_plugins": []string{"netbox_topology_views", "netbox_floorplan"}}, CreatedAt: ago(time.Hour + 30*time.Minute)})

	// 処理中のもの
	add("01JINST000000000000DCOSAKA", "dc-osaka", "provisioning", sato, 25*time.Minute, []string{"netbox_floorplan"}, nil)
	f.AddEvent(Event{InstanceID: "01JINST000000000000DCOSAKA", ActorID: admin.ID, ActorRole: "admin", Type: "approved", CreatedAt: ago(4 * time.Minute)})
	f.AddEvent(Event{InstanceID: "01JINST000000000000DCOSAKA", ActorRole: "system", Type: "job_started", Detail: map[string]any{"job_type": "provision", "attempts": 1}, CreatedAt: ago(3 * time.Minute)})
	add("01JINST00000000000COREWNET", "core-nw", "updating", sato, 9*day, []string{"netbox_bgp", "netbox_lifecycle"}, built("4.3.2", 51*day))
	add("01JINST0000000000000OLDLAB", "old-lab", "deleting", sato, 34*day, nil, func(i *Instance) {
		built("4.2.9", 26*day)(i)
		i.DeleteReason = "user"
	})

	// 順番待ちのもの（構築・変更・削除）
	add("01JINST0000000000BRANCH01A", "branch-01", "approved", sato, 50*time.Minute, []string{"netbox_inventory"}, func(i *Instance) { i.QueuePosition = 2 })
	add("01JINST000000000000LABKYOT", "lab-kyoto", "updating", sato, 12*day, []string{"netbox_bgp"}, func(i *Instance) {
		built("4.3.2", 48*day)(i)
		i.QueuePosition = 1
	})
	add("01JINST0000000000000TMPLAB", "tmp-lab", "deleting", sato, 20*day, nil, func(i *Instance) {
		built("4.3.2", 40*day)(i)
		i.QueuePosition = 3
		i.DeleteReason = "user"
	})

	add("01JINST000000000000HOMENET", "home-net", "pending", sato, 2*time.Hour, nil, func(i *Instance) {
		i.Note = "自宅の検証環境を管理したいです。"
		i.MCPEnabled = true
	})
	add("01JINST00000000000EDGELABX", "edge-lab", "failed", sato, 3*day, []string{"netbox_qrcode"}, func(i *Instance) {
		i.FailedJobType = "provision"
		i.LastError = "netbox did not become healthy within 15m0s\ncontainer naas-t-edge-lab-netbox-1: exited (1)\nlast log: django.db.utils.OperationalError: connection to server at \"postgres\" (172.30.4.3), port 5432 failed: FATAL: password authentication failed for user \"netbox\""
	})
	f.AddEvent(Event{InstanceID: "01JINST00000000000EDGELABX", ActorID: admin.ID, ActorRole: "admin", Type: "approved", CreatedAt: ago(3*day - time.Hour)})
	f.AddEvent(Event{InstanceID: "01JINST00000000000EDGELABX", ActorRole: "system", Type: "job_failed", Detail: map[string]any{"job_type": "provision", "attempts": 3, "retryable": true, "will_retry": false}, CreatedAt: ago(3*day - 2*time.Hour)})
	// プラグインの変更に失敗し、元に戻せなかったもの
	add("01JINST00000000000LABFUKUO", "lab-fukuoka", "failed", sato, 20*day, []string{"netbox_bgp", "netbox_floorplan"}, func(i *Instance) {
		built("4.3.2", 40*day)(i)
		i.FailedJobType = "reconfigure"
		i.LastError = "reconfigure: netbox did not become healthy within 15m0s\nrollback: netbox did not become healthy within 15m0s"
	})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABFUKUO", ActorID: sato.ID, ActorRole: "user", Type: "plugins_changed", Detail: map[string]any{"old": []string{"netbox_bgp"}, "new": []string{"netbox_bgp", "netbox_floorplan"}}, CreatedAt: ago(5 * time.Hour)})
	f.AddEvent(Event{InstanceID: "01JINST00000000000LABFUKUO", ActorRole: "system", Type: "job_failed", Detail: map[string]any{"job_type": "reconfigure", "attempts": 1, "retryable": false, "will_retry": false}, CreatedAt: ago(4 * time.Hour)})
	add("01JINST000000000000SCRATCH", "scratch", "rejected", sato, 6*day, nil, func(i *Instance) {
		i.RejectReason = "用途の記載がなかったため、いったん却下しました。どのような管理に使うかを書いて、もう一度申請してください。"
	})
	// 有効期限が切れて削除されたもの
	add("01JINST00000000000EXPIREDX", "old-test", "deleted", sato, 70*day, nil, func(i *Instance) {
		i.NetboxVersion, i.NetboxImage = "4.2.9", image
		i.ExpiresAt = in(-3 * day)
		i.UpdatedAt = ago(3*day - 20*time.Minute)
		t := i.UpdatedAt
		i.DeletedAt = &t
		i.DeleteReason = "expired"
	})
	f.AddEvent(Event{InstanceID: "01JINST00000000000EXPIREDX", ActorRole: "system", Type: "expired", CreatedAt: ago(3 * day)})

	add("01JINST0000000000000NOCHQX", "noc-hq", "running", tanaka, 28*day, []string{"netbox_topology_views", "netbox_floorplan", "netbox_inventory"}, built("4.3.2", 32*day))
	f.AddEvent(Event{InstanceID: "01JINST0000000000000NOCHQX", ActorID: tanaka.ID, ActorRole: "user", Type: "extended", Detail: map[string]any{"old_expires_at": now.Add(2 * day).Format(time.RFC3339), "new_expires_at": now.Add(32 * day).Format(time.RFC3339)}, CreatedAt: ago(5 * day)})
	add("01JINST000000000CAMPUSNETX", "campus-net", "pending", suzuki, 5*time.Hour, []string{"netbox_topology_views", "netbox_qrcode"}, func(i *Instance) {
		i.Note = "大学の研究室ネットワーク（約 40 台のスイッチ）の構成管理に使います。"
		i.MCPEnabled = true
	})
	add("01JINST00000000000IXLABXYZ", "ix-lab", "pending", yamamoto, 40*time.Minute, []string{"netbox_bgp"}, nil)

	f.Mu(func() { f.seedJobs(now) })

	sent := func(d time.Duration) *time.Time { t := ago(d); return &t }
	next := now.Add(7 * time.Minute)
	f.Messages = []Message{
		{ID: "01JMSG01", IdempotencyKey: "seed:01JMSG01", Template: "admin_new_request", To: "naas-admin@iikanzi.com", Subject: "新しい申請: ix-lab", Status: "sent", Attempts: 1, CreatedAt: ago(40 * time.Minute), SentAt: sent(40 * time.Minute)},
		{ID: "01JMSG02", IdempotencyKey: "seed:01JMSG02", Template: "request_received", To: yamamoto.Email, Subject: "申請を受け付けました（ix-lab）", Status: "sent", Attempts: 1, CreatedAt: ago(40 * time.Minute), SentAt: sent(40 * time.Minute)},
		{ID: "01JMSG03", IdempotencyKey: "seed:01JMSG03", Template: "instance_ready", To: tanaka.Email, Subject: "NetBox の準備ができました（noc-hq）", Status: "queued", Attempts: 2, LastError: "451 4.7.1 Greylisted, please try again later", NextAttemptAt: &next, CreatedAt: ago(12 * time.Minute)},
		{ID: "01JMSG04", IdempotencyKey: "seed:01JMSG04", Template: "verify_email", To: "unverified@example.net", Subject: "メールアドレスの確認", Status: "failed", Attempts: 6, LastError: "550 5.1.1 <unverified@example.net>: Recipient address rejected: User unknown", CreatedAt: ago(26 * time.Hour)},
		{ID: "01JMSG05", IdempotencyKey: "seed:01JMSG05", Template: "request_received", To: suzuki.Email, Subject: "申請を受け付けました（campus-net）", Status: "sent", Attempts: 1, CreatedAt: ago(5 * time.Hour), SentAt: sent(5 * time.Hour)},
		{ID: "01JMSG06", IdempotencyKey: "seed:01JMSG06", Template: "request_rejected", To: sato.Email, Subject: "申請を承認できませんでした（scratch）", Status: "sent", Attempts: 1, CreatedAt: ago(5 * day), SentAt: sent(5 * day)},
		{ID: "01JMSG07", IdempotencyKey: "seed:01JMSG07", Template: "passkey_changed", To: tanaka.Email, Subject: "パスキーが追加されました", Status: "sent", Attempts: 1, CreatedAt: ago(8 * day), SentAt: sent(8 * day)},
		{ID: "01JMSG08", IdempotencyKey: "seed:01JMSG08", Template: "instance_expiring", To: sato.Email, Subject: "NetBox の有効期限が近づいています（lab-nara）", Status: "sent", Attempts: 1, CreatedAt: ago(1 * day), SentAt: sent(1 * day)},
		{ID: "01JMSG09", IdempotencyKey: "seed:01JMSG09", Template: "instance_ready", To: sato.Email, Subject: "NetBox の準備ができました（lab-tokyo）", Status: "sent", Attempts: 1, CreatedAt: ago(15 * day), SentAt: sent(15 * day)},
	}
}

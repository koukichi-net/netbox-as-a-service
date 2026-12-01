package fakeupstream

import (
	"fmt"
	"time"
)

// 見本のジョブ（devmock、試験、撮影で使う）。
const (
	JobOsaka  = "01JJOB000000000000OSAKARUN" // dc-osaka の構築。動いていて、行が増え続ける
	JobBranch = "01JJOB0000000000BRANCHWAIT" // branch-01 の構築。順番待ちで、まだ行がない
	JobTokyo  = "01JJOB00000000000TOKYOPROV" // lab-tokyo の構築。成功
	JobEdge   = "01JJOB000000000000EDGEFAIL" // edge-lab の構築。失敗（HTML を含む行と長い行がある）
	JobKobe   = "01JJOB00000000000KOBEBIGXX" // lab-kobe の構築。5000 行の上限に達した

	HJobEdge   = "01JHJOB00000000000EDGERUNX" // edge-mesh の構築。動いていて、行が増え続ける
	HJobQueue  = "01JHJOB0000000000QUEUEWAIT" // queue-mesh の構築。順番待ち
	HJobOffice = "01JHJOB000000000OFFICEPROV" // office-vpn の構築。成功
	HJobOffRe  = "01JHJOB00000000OFFICERECON" // office-vpn の設定の変更。成功
	HJobOld    = "01JHJOB0000000000OLDFAILXX" // old-mesh の構築。失敗（HTML を含む行と長い行がある）
	HJobHome   = "01JHJOB000000000HOMEBIGXXX" // home-lab の構築。5000 行の上限に達した
)

// LiveEvery は、見本の動いているジョブに 1 行足す間隔。
var LiveEvery = 700 * time.Millisecond

func tp(t time.Time) *time.Time { return &t }

// failedTry は、失敗して再試行に回った試行（段階の途中で止まった短いもの）を足す。
func failedTry(s *logScript, typ string, n int, src, containerMsg, reason string) {
	s.jobStart(typ, n)
	if n > 1 {
		s.step(10*time.Millisecond, "job", "warn", "前の試行が失敗したか中断されたので、やり直す")
	}
	s.begin(0, "wait_healthy").
		container(5*time.Second, "wait_healthy", src, containerMsg).
		container(time.Minute, "wait_healthy", src, "container exited with code 1").
		step(2*time.Minute, "wait_healthy", "error", fmt.Sprintf("stage wait_healthy が失敗した（185.0 秒）: %s", reason)).
		step(100*time.Millisecond, "job", "error", "ジョブが失敗した（185.3 秒、再試行する）")
	s.t = s.t.Add(time.Minute) // 再試行までの待ち
}

// naasProvision は NetBox の構築の段階（成功したところまで）を足す。
func naasProvision(s *logScript, name string) {
	p := "naas-t-" + name + "-"
	s.begin(0, "image").
		compose(300*time.Millisecond, "image", "netbox Pulling").
		compose(4*time.Second, "image", "netbox Pulled").
		end(100*time.Millisecond, "image", 4.6)
	s.begin(0, "up").
		compose(200*time.Millisecond, "up", "time=\"2026-12-01T00:00:00Z\" level=warning msg=\"the attribute `version` is obsolete, it will be ignored\"").
		compose(300*time.Millisecond, "up", "Network "+p+"default  Created").
		compose(400*time.Millisecond, "up", "Container "+p+"postgres-1  Started").
		compose(300*time.Millisecond, "up", "Container "+p+"redis-1  Started").
		compose(900*time.Millisecond, "up", "Container "+p+"netbox-1  Started").
		compose(200*time.Millisecond, "up", "Container "+p+"netbox-worker-1  Started").
		end(100*time.Millisecond, "up", 2.4)
	s.begin(0, "wait_healthy").
		container(800*time.Millisecond, "wait_healthy", "postgres", "LOG:  database system is ready to accept connections").
		container(100*time.Millisecond, "wait_healthy", "redis", "1:M * Ready to accept connections tcp").
		container(2*time.Second, "wait_healthy", "netbox", "⏳ Waiting on DB... (0s / 30s)").
		container(time.Second, "wait_healthy", "netbox", "⚙️ Applying database migrations").
		container(300*time.Millisecond, "wait_healthy", "netbox", "Operations to perform:").
		container(10*time.Millisecond, "wait_healthy", "netbox", "  Apply all migrations: account, auth, circuits, contenttypes, core, dcim, extras, ipam, sessions, social_django, taggit, tenancy, users, virtualization, vpn, wireless")
}

func (f *Fake) seedJobs(now time.Time) {
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	// 動いているもの：段階の途中まで。以降は LiveEvery ごとに NetBox のマイグレーションの行が増える
	s := newScript(ago(3 * time.Minute))
	s.jobStart("provision", 1)
	naasProvision(s, "dc-osaka")
	f.Jobs.add(Job{ID: JobOsaka, InstanceID: "01JINST000000000000DCOSAKA", Type: "provision", Status: "running", Attempts: 1,
		CreatedAt: ago(4 * time.Minute), StartedAt: tp(ago(3 * time.Minute)), Lines: s.lines,
		LiveEvery: LiveEvery, LiveMax: 3000, LiveGen: netboxLiveLine}, now)

	f.Jobs.add(Job{ID: JobBranch, InstanceID: "01JINST0000000000BRANCH01A", Type: "provision", Status: "queued", CreatedAt: ago(50 * time.Minute)}, now)

	// 成功したもの
	start := ago(15*24*time.Hour - 3*time.Hour - time.Minute)
	s = newScript(start)
	s.jobStart("provision", 1)
	naasProvision(s, "lab-tokyo")
	for i := 1; i <= 24; i++ {
		s.add(150*time.Millisecond, netboxLiveLine(i, time.Time{}))
	}
	s.container(3*time.Second, "wait_healthy", "netbox", "✅ Database migrations complete").
		container(2*time.Second, "wait_healthy", "netbox", "[uWSGI] getting INI configuration from /opt/netbox/uwsgi.ini").
		container(time.Second, "wait_healthy", "netbox", "WSGI app 0 (mountpoint='') ready in 3 seconds on interpreter 0x7f2c").
		end(400*time.Millisecond, "wait_healthy", 186.2).
		begin(0, "superuser").
		step(800*time.Millisecond, "superuser", "info", "管理者のアカウントと API トークンを作った（値は記録しない）").
		end(10*time.Millisecond, "superuser", 0.8).
		jobEnd(10*time.Millisecond, 198.4)
	f.Jobs.add(Job{ID: JobTokyo, InstanceID: "01JINST00000000000LABTOKYO", Type: "provision", Status: "succeeded", Attempts: 1,
		CreatedAt: start.Add(-time.Minute), StartedAt: tp(start), FinishedAt: tp(s.t), Lines: s.lines}, now)

	// 失敗したもの（3 回目）。コンテナが HTML の画面や長い行を出している
	start = ago(3*24*time.Hour - 2*time.Hour + 20*time.Minute)
	s = newScript(start)
	failedTry(s, "provision", 1, "netbox", `FATAL:  password authentication failed for user "netbox"`, "netbox did not become healthy within 15m0s")
	failedTry(s, "provision", 2, "netbox", `FATAL:  password authentication failed for user "netbox"`, "netbox did not become healthy within 15m0s")
	s.jobStart("provision", 3).step(10*time.Millisecond, "job", "warn", "前の試行が失敗したか中断されたので、やり直す")
	naasProvision(s, "edge-lab")
	s.container(5*time.Second, "wait_healthy", "netbox", `django.db.utils.OperationalError: connection to server at "postgres" (172.30.4.3), port 5432 failed: FATAL:  password authentication failed for user "netbox"`).
		container(10*time.Millisecond, "wait_healthy", "postgres", `FATAL:  password authentication failed for user "netbox"`).
		container(10*time.Millisecond, "wait_healthy", "postgres", `DETAIL:  Connection matched pg_hba.conf line 100: "host all all all scram-sha-256"`)
	hostileLines(s, "wait_healthy", "netbox")
	s.container(time.Minute, "wait_healthy", "netbox", "container exited with code 1").
		step(15*time.Minute, "wait_healthy", "error", "stage wait_healthy が失敗した（900.2 秒）: netbox did not become healthy within 15m0s").
		step(100*time.Millisecond, "job", "error", "ジョブが失敗した（912.6 秒、再試行しない）")
	f.Jobs.add(Job{ID: JobEdge, InstanceID: "01JINST00000000000EDGELABX", Type: "provision", Status: "failed", Attempts: 3,
		CreatedAt: ago(3*24*time.Hour - time.Hour), StartedAt: tp(ago(3*24*time.Hour - time.Hour - time.Minute)), FinishedAt: tp(s.t), Lines: s.lines}, now)

	// 上限の 5000 行に達したもの
	start = ago(52 * 24 * time.Hour)
	s = newScript(start)
	bigLines(s, "netbox-worker")
	f.Jobs.add(Job{ID: JobKobe, InstanceID: "01JINST000000000000LABKOBE", Type: "provision", Status: "succeeded", Attempts: 1,
		CreatedAt: start.Add(-2 * time.Minute), StartedAt: tp(start), FinishedAt: tp(s.t.Add(30 * time.Second)), Lines: s.lines}, now)
}

// haasProvision は Headscale の構築の段階（成功したところまで）を足す。
func haasProvision(s *logScript, name string) {
	p := "haas-t-" + name + "-"
	s.begin(0, "config").
		step(200*time.Millisecond, "config", "info", "config.yaml と ACL を書き出した").
		end(10*time.Millisecond, "config", 0.2)
	s.begin(0, "up").
		compose(300*time.Millisecond, "up", "Network "+p+"default  Created").
		compose(700*time.Millisecond, "up", "Container "+p+"headscale-1  Started").
		end(100*time.Millisecond, "up", 1.1)
	s.begin(0, "wait_healthy").
		container(600*time.Millisecond, "wait_healthy", "headscale", "2026-12-01T00:00:01Z INF Opening database database=sqlite3 path=/var/lib/headscale/db.sqlite").
		container(200*time.Millisecond, "wait_healthy", "headscale", "2026-12-01T00:00:01Z INF Using policy manager version: 2")
}

func (h *HaaS) seedJobs(now time.Time) {
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	s := newScript(ago(3 * time.Minute))
	s.jobStart("provision", 1)
	haasProvision(s, "edge-mesh")
	h.Jobs.add(Job{ID: HJobEdge, InstanceID: HEdge, Type: "provision", Status: "running", Attempts: 1,
		CreatedAt: ago(4 * time.Minute), StartedAt: tp(ago(3 * time.Minute)), Lines: s.lines,
		LiveEvery: LiveEvery, LiveMax: 3000, LiveGen: headscaleLiveLine}, now)

	h.Jobs.add(Job{ID: HJobQueue, InstanceID: HQueue, Type: "provision", Status: "queued", CreatedAt: ago(50 * time.Minute)}, now)

	start := ago(20*24*time.Hour - 2*time.Hour - 2*time.Minute)
	s = newScript(start)
	s.jobStart("provision", 1)
	haasProvision(s, "office-vpn")
	s.container(time.Second, "wait_healthy", "headscale", "2026-12-01T00:00:03Z INF listening and serving HTTP on: 0.0.0.0:8080").
		end(100*time.Millisecond, "wait_healthy", 2.1).
		begin(0, "operator_key").
		step(400*time.Millisecond, "operator_key", "info", "運営用の API キーを作った（値は記録しない）").
		end(10*time.Millisecond, "operator_key", 0.4).
		jobEnd(10*time.Millisecond, 4.1)
	h.Jobs.add(Job{ID: HJobOffice, InstanceID: HOffice, Type: "provision", Status: "succeeded", Attempts: 1,
		CreatedAt: start.Add(-time.Minute), StartedAt: tp(start), FinishedAt: tp(s.t), Lines: s.lines}, now)

	start = ago(3*24*time.Hour + 2*time.Hour)
	s = newScript(start)
	s.jobStart("reconfigure", 1)
	s.begin(0, "config").step(200*time.Millisecond, "config", "info", "config.yaml を書き換えた（dns.nameservers、dns.extra_records）").end(10*time.Millisecond, "config", 0.2)
	s.begin(0, "restart").compose(2*time.Second, "restart", "Container haas-t-office-vpn-headscale-1  Restarted").end(100*time.Millisecond, "restart", 2.1)
	s.begin(0, "wait_healthy").container(time.Second, "wait_healthy", "headscale", "2026-12-01T00:00:03Z INF listening and serving HTTP on: 0.0.0.0:8080").end(100*time.Millisecond, "wait_healthy", 1.1)
	s.jobEnd(10*time.Millisecond, 3.5)
	h.Jobs.add(Job{ID: HJobOffRe, InstanceID: HOffice, Type: "reconfigure", Status: "succeeded", Attempts: 1,
		CreatedAt: start.Add(-10 * time.Second), StartedAt: tp(start), FinishedAt: tp(s.t), Lines: s.lines}, now)

	start = ago(3*24*time.Hour - 2*time.Hour + 5*time.Minute)
	s = newScript(start)
	failedTry(s, "provision", 1, "headscale", "FTL fetching DERP map: context deadline exceeded", "headscale did not become healthy within 3m0s")
	failedTry(s, "provision", 2, "headscale", "FTL fetching DERP map: context deadline exceeded", "headscale did not become healthy within 3m0s")
	s.jobStart("provision", 3).step(10*time.Millisecond, "job", "warn", "前の試行が失敗したか中断されたので、やり直す")
	haasProvision(s, "old-mesh")
	s.container(30*time.Second, "wait_healthy", "headscale", `2026-12-01T00:00:31Z WRN fetching DERP map failed error="Get \"https://controlplane.tailscale.com/derpmap/default\": context deadline exceeded"`)
	hostileLines(s, "wait_healthy", "headscale")
	s.container(time.Second, "wait_healthy", "headscale", `2026-12-01T00:01:02Z FTL fetching DERP map: context deadline exceeded`).
		step(2*time.Minute, "wait_healthy", "error", "stage wait_healthy が失敗した（180.4 秒）: headscale did not become healthy within 3m0s").
		step(100*time.Millisecond, "job", "error", "ジョブが失敗した（183.0 秒、再試行しない）")
	h.Jobs.add(Job{ID: HJobOld, InstanceID: HOld, Type: "provision", Status: "failed", Attempts: 3,
		CreatedAt: start.Add(-time.Minute), StartedAt: tp(start), FinishedAt: tp(s.t), Lines: s.lines}, now)

	start = ago(52 * 24 * time.Hour)
	s = newScript(start)
	bigLines(s, "headscale")
	h.Jobs.add(Job{ID: HJobHome, InstanceID: HHome, Type: "provision", Status: "succeeded", Attempts: 1,
		CreatedAt: start.Add(-2 * time.Minute), StartedAt: tp(start), FinishedAt: tp(s.t.Add(30 * time.Second)), Lines: s.lines}, now)
}

package state

import (
	"errors"
	"testing"
)

// 許可する遷移の表。実装の表とは別に書き、全組み合わせ（状態 × イベント）を照合する。
var allowed = map[Status]map[Event]Status{
	Pending: {
		Approve: Approved,
		Reject:  Rejected,
		Delete:  Deleted,
	},
	Approved: {
		ProvisionStart: Provisioning,
	},
	Provisioning: {
		ProvisionStart:     Provisioning,
		ProvisionSucceeded: Running,
		ProvisionFailed:    Failed,
	},
	Running: {
		ChangeSettings: Updating,
		Repair:         Updating,
		Delete:         Deleting,
		Restart:        Updating,
	},
	Updating: {
		ReconfigureStart:      Updating,
		ReconfigureSucceeded:  Running,
		ReconfigureRolledBack: Running,
		ReconfigureFailed:     Failed,
		RestartStart:          Updating,
		RestartSucceeded:      Running,
		RestartFailed:         Failed,
	},
	Failed: {
		RetryProvision:   Provisioning,
		RetryReconfigure: Updating,
		RetryDestroy:     Deleting,
		RetryRestart:     Updating,
		Delete:           Deleting,
	},
	Rejected: {
		Delete: Deleted,
	},
	Deleting: {
		DestroyStart:     Deleting,
		DestroySucceeded: Deleted,
		DestroyFailed:    Failed,
	},
	Deleted: {},
}

func TestAllTransitions(t *testing.T) {
	if len(allowed) != len(All) {
		t.Fatalf("試験の表に全状態がない")
	}
	n := 0
	for _, from := range All {
		for _, ev := range AllEvents {
			want, ok := allowed[from][ev]
			got, err := Next(from, ev)
			if ok {
				n++
				if err != nil || got != want {
					t.Errorf("Next(%s, %s) = %q, %v; want %q", from, ev, got, err, want)
				}
				continue
			}
			var inv *InvalidTransitionError
			if !errors.As(err, &inv) {
				t.Errorf("Next(%s, %s) = %q, %v; want InvalidTransitionError", from, ev, got, err)
				continue
			}
			if inv.From != from || inv.Event != ev {
				t.Errorf("エラーの内容が違う: %+v", inv)
			}
			if !errors.Is(err, ErrInvalidTransition) {
				t.Errorf("errors.Is(ErrInvalidTransition) が偽: %v", err)
			}
		}
	}
	if n != len(transitions) {
		t.Errorf("実装の遷移の数 %d と試験の表の数 %d が合わない", len(transitions), n)
	}
}

func TestDeletedIsTerminal(t *testing.T) {
	for _, ev := range AllEvents {
		if _, err := Next(Deleted, ev); err == nil {
			t.Errorf("deleted から %s で遷移できてしまう", ev)
		}
	}
}

func TestJobFor(t *testing.T) {
	cases := []struct {
		from Status
		ev   Event
		want JobType
	}{
		{Pending, Approve, JobProvision},
		{Pending, Reject, ""},
		{Pending, Delete, ""},
		{Rejected, Delete, ""},
		{Running, Delete, JobDestroy},
		{Failed, Delete, JobDestroy},
		{Running, ChangeSettings, JobReconfigure},
		{Running, Repair, JobReconfigure},
		{Failed, RetryProvision, JobProvision},
		{Failed, RetryReconfigure, JobReconfigure},
		{Failed, RetryDestroy, JobDestroy},
		{Running, Restart, JobRestart},
		{Failed, RetryRestart, JobRestart},
		{Updating, RestartSucceeded, ""},
		{Approved, ProvisionStart, ""},
		{Deleting, DestroySucceeded, ""},
		{Updating, ReconfigureRolledBack, ""},
	}
	for _, c := range cases {
		to, err := Next(c.from, c.ev)
		if err != nil {
			t.Fatalf("Next(%s, %s): %v", c.from, c.ev, err)
		}
		if got := JobFor(c.ev, to); got != c.want {
			t.Errorf("JobFor(%s→%s via %s) = %q, want %q", c.from, to, c.ev, got, c.want)
		}
	}
}

func TestJobEvents(t *testing.T) {
	cases := []struct {
		jt                     JobType
		start, ok, fail, retry Event
	}{
		{JobProvision, ProvisionStart, ProvisionSucceeded, ProvisionFailed, RetryProvision},
		{JobReconfigure, ReconfigureStart, ReconfigureSucceeded, ReconfigureFailed, RetryReconfigure},
		{JobDestroy, DestroyStart, DestroySucceeded, DestroyFailed, RetryDestroy},
		{JobRestart, RestartStart, RestartSucceeded, RestartFailed, RetryRestart},
	}
	for _, c := range cases {
		if StartEvent(c.jt) != c.start || SucceededEvent(c.jt) != c.ok || FailedEvent(c.jt) != c.fail || RetryEvent(c.jt) != c.retry {
			t.Errorf("ジョブ %s のイベント対応が違う", c.jt)
		}
	}
	// 失敗 → 再試行 → claim → 成功 が、ジョブの種類ごとに閉じた経路になっていること
	for _, c := range cases {
		s, err := Next(Failed, c.retry)
		if err != nil {
			t.Fatal(err)
		}
		if s, err = Next(s, c.start); err != nil {
			t.Fatalf("%s: retry 後に claim できない: %v", c.jt, err)
		}
		if s, err = Next(s, c.ok); err != nil {
			t.Fatalf("%s: retry 後に成功できない: %v", c.jt, err)
		}
		if s, err = Next(s, c.fail); err == nil {
			t.Fatalf("%s: 成功後に失敗できてしまう（%s）", c.jt, s)
		}
	}
}

func TestQuota(t *testing.T) {
	for _, s := range All {
		want := s != Deleted && s != Rejected
		if CountsTowardQuota(s) != want {
			t.Errorf("CountsTowardQuota(%s) != %v", s, want)
		}
	}
	for _, s := range All {
		want := s == Approved || s == Provisioning || s == Running || s == Updating || s == Failed || s == Deleting
		if UsesCapacity(s) != want {
			t.Errorf("UsesCapacity(%s) != %v", s, want)
		}
	}
	if q := QuotaStatuses(); len(q) != len(All)-2 {
		t.Errorf("QuotaStatuses = %v", q)
	}
	if c := CapacityStatuses(); len(c) != 6 || c[0] != Approved {
		t.Errorf("CapacityStatuses = %v", c)
	}
	if !Valid(Pending) || Valid("bogus") {
		t.Error("Valid が正しくない")
	}
}

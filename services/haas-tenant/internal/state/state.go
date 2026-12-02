// Package state はインスタンスの状態遷移を 1 か所にまとめる。
// ほかのコードは状態を直接書き換えず、必ず Next を通して遷移先を得る。
package state

import (
	"errors"
	"fmt"
)

type Status string

const (
	Pending      Status = "pending"
	Approved     Status = "approved"
	Provisioning Status = "provisioning"
	Running      Status = "running"
	Updating     Status = "updating"
	Failed       Status = "failed"
	Rejected     Status = "rejected"
	Deleting     Status = "deleting"
	Deleted      Status = "deleted"
)

// All は状態の一覧（表示や集計の順序）。
var All = []Status{Pending, Approved, Provisioning, Running, Updating, Failed, Rejected, Deleting, Deleted}

func Valid(s Status) bool {
	for _, x := range All {
		if x == s {
			return true
		}
	}
	return false
}

// CountsTowardQuota は利用者ごとの上限（MAX_INSTANCES_PER_USER）の数に入るかどうか（deleted と rejected は数えない）。
func CountsTowardQuota(s Status) bool {
	return s != Deleted && s != Rejected
}

// UsesCapacity は全体の上限（MAX_TOTAL_INSTANCES）の数に入るかどうか。
// 承認済みで、まだ消し終わっていないもの（構築のジョブが積まれた以降）を数える。
func UsesCapacity(s Status) bool {
	switch s {
	case Approved, Provisioning, Running, Updating, Failed, Deleting:
		return true
	}
	return false
}

// QuotaStatuses と CapacityStatuses は、上の判定に当てはまる状態の一覧（SQL の IN に使う）。
func QuotaStatuses() []Status    { return filter(CountsTowardQuota) }
func CapacityStatuses() []Status { return filter(UsesCapacity) }

func filter(f func(Status) bool) []Status {
	var out []Status
	for _, s := range All {
		if f(s) {
			out = append(out, s)
		}
	}
	return out
}

type JobType string

const (
	JobProvision   JobType = "provision"
	JobReconfigure JobType = "reconfigure"
	JobDestroy     JobType = "destroy"
	// JobRestart は設定を変えずにテナントのコンテナを再起動する（利用者の「再起動」）。前の構成へ戻す巻き戻しは無い
	JobRestart JobType = "restart"
)

type Event string

const (
	Approve        Event = "approve"
	Reject         Event = "reject"
	ChangeSettings Event = "change_settings"
	// Repair は settings を変えずに reconfigure をやり直す（運営用の API キーが失効・削除されたときの修復など）
	Repair Event = "repair"
	Delete Event = "delete"
	// Restart は設定を変えずに再起動する（running → updating にして restart のジョブを積む）
	Restart Event = "restart"

	// 失敗したジョブの種類ごとの再試行
	RetryProvision   Event = "retry_provision"
	RetryReconfigure Event = "retry_reconfigure"
	RetryDestroy     Event = "retry_destroy"
	RetryRestart     Event = "retry_restart"

	// ジョブの claim（取り出し）。再 claim でも同じ状態に留まる
	ProvisionStart   Event = "provision_start"
	ReconfigureStart Event = "reconfigure_start"
	DestroyStart     Event = "destroy_start"
	RestartStart     Event = "restart_start"

	ProvisionSucceeded   Event = "provision_succeeded"
	ReconfigureSucceeded Event = "reconfigure_succeeded"
	DestroySucceeded     Event = "destroy_succeeded"
	RestartSucceeded     Event = "restart_succeeded"

	// reconfigure が失敗し、provisioner が元の構成に戻せた（rolled_back）
	ReconfigureRolledBack Event = "reconfigure_rolled_back"

	// 再試行しない失敗（retryable が偽、または試行回数の上限）
	ProvisionFailed   Event = "provision_failed"
	ReconfigureFailed Event = "reconfigure_failed"
	DestroyFailed     Event = "destroy_failed"
	RestartFailed     Event = "restart_failed"
)

// AllEvents は試験で全組み合わせを回すための一覧。
var AllEvents = []Event{
	Approve, Reject, ChangeSettings, Repair, Delete, Restart,
	RetryProvision, RetryReconfigure, RetryDestroy, RetryRestart,
	ProvisionStart, ReconfigureStart, DestroyStart, RestartStart,
	ProvisionSucceeded, ReconfigureSucceeded, DestroySucceeded, RestartSucceeded,
	ReconfigureRolledBack,
	ProvisionFailed, ReconfigureFailed, DestroyFailed, RestartFailed,
}

type key struct {
	from Status
	ev   Event
}

var transitions = map[key]Status{
	{Pending, Approve}: Approved,
	{Pending, Reject}:  Rejected,

	{Approved, ProvisionStart}:         Provisioning,
	{Provisioning, ProvisionStart}:     Provisioning,
	{Provisioning, ProvisionSucceeded}: Running,
	{Provisioning, ProvisionFailed}:    Failed,

	{Running, ChangeSettings}:         Updating,
	{Running, Repair}:                 Updating,
	{Updating, ReconfigureStart}:      Updating,
	{Updating, ReconfigureSucceeded}:  Running,
	{Updating, ReconfigureRolledBack}: Running,
	{Updating, ReconfigureFailed}:     Failed,

	// 再起動は reconfigure と同じく updating を通る（その間はほかの操作を 409 にする）。巻き戻しは無い
	{Running, Restart}:           Updating,
	{Updating, RestartStart}:     Updating,
	{Updating, RestartSucceeded}: Running,
	{Updating, RestartFailed}:    Failed,

	{Failed, RetryProvision}:   Provisioning,
	{Failed, RetryReconfigure}: Updating,
	{Failed, RetryDestroy}:     Deleting,
	{Failed, RetryRestart}:     Updating,

	{Pending, Delete}:  Deleted,
	{Rejected, Delete}: Deleted,
	{Running, Delete}:  Deleting,
	{Failed, Delete}:   Deleting,

	{Deleting, DestroyStart}:     Deleting,
	{Deleting, DestroySucceeded}: Deleted,
	{Deleting, DestroyFailed}:    Failed,
}

// ErrInvalidTransition は許されていない遷移を表す番兵。errors.Is で判定する。
var ErrInvalidTransition = errors.New("invalid state transition")

// InvalidTransitionError は許されていない遷移。API では 409 invalid_state にする。
type InvalidTransitionError struct {
	From  Status
	Event Event
}

func (e *InvalidTransitionError) Error() string {
	return fmt.Sprintf("状態 %s では %s を行えません", e.From, e.Event)
}

func (e *InvalidTransitionError) Is(target error) bool { return target == ErrInvalidTransition }

// Next は遷移先を返す。許されていなければ *InvalidTransitionError。
func Next(from Status, ev Event) (Status, error) {
	to, ok := transitions[key{from, ev}]
	if !ok {
		return "", &InvalidTransitionError{From: from, Event: ev}
	}
	return to, nil
}

// JobFor は遷移先に入るときに積むジョブの種類を返す（積まないなら空）。
func JobFor(ev Event, to Status) JobType {
	switch {
	case ev == Approve:
		return JobProvision
	case ev == ChangeSettings, ev == Repair:
		return JobReconfigure
	case ev == Delete && to == Deleting:
		return JobDestroy
	case ev == RetryProvision:
		return JobProvision
	case ev == RetryReconfigure:
		return JobReconfigure
	case ev == RetryDestroy:
		return JobDestroy
	case ev == Restart, ev == RetryRestart:
		return JobRestart
	}
	return ""
}

func StartEvent(t JobType) Event {
	switch t {
	case JobReconfigure:
		return ReconfigureStart
	case JobDestroy:
		return DestroyStart
	case JobRestart:
		return RestartStart
	}
	return ProvisionStart
}

func SucceededEvent(t JobType) Event {
	switch t {
	case JobReconfigure:
		return ReconfigureSucceeded
	case JobDestroy:
		return DestroySucceeded
	case JobRestart:
		return RestartSucceeded
	}
	return ProvisionSucceeded
}

func FailedEvent(t JobType) Event {
	switch t {
	case JobReconfigure:
		return ReconfigureFailed
	case JobDestroy:
		return DestroyFailed
	case JobRestart:
		return RestartFailed
	}
	return ProvisionFailed
}

// RetryEvent は失敗したジョブの種類から再試行の遷移を選ぶ。
func RetryEvent(failed JobType) Event {
	switch failed {
	case JobReconfigure:
		return RetryReconfigure
	case JobDestroy:
		return RetryDestroy
	case JobRestart:
		return RetryRestart
	}
	return RetryProvision
}

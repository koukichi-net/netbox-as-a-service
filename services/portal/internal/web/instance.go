package web

import (
	"encoding/json"
	"net/http"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// CanDelete は削除（承認前なら取り下げ）を受け付ける状態か（design.md 5 章の表）。
func CanDelete(status string) bool {
	switch status {
	case api.StatusPending, api.StatusRejected, api.StatusRunning, api.StatusFailed:
		return true
	}
	return false
}

// RolledBack は、プラグインや MCP サーバーの変更に失敗して元の構成に戻し、稼働に戻ったところか。
func RolledBack(i api.Instance) bool {
	return i.Status == api.StatusRunning && i.LastRollbackAt != nil
}

// InstancePage は詳細の画面に共通の値を p に詰め、Data の map を返す（ポータルごとの値はこの map に足す）。
// f があれば、送られたフォームの値とエラーを出す。
func (s *Server) InstancePage(p *Page, inst *api.Instance, f *Form) map[string]any {
	if f != nil {
		p.Form = f
	}
	canDelete := CanDelete(inst.Status)
	if canDelete {
		p.Form.Show("confirm")
	}
	data := map[string]any{"Instance": inst, "CanDelete": canDelete, "RolledBack": RolledBack(*inst)}
	if IsBusy(inst.Status) {
		p.PollURL = "/instances/" + inst.ID + "/status"
		p.PollSig = PollSig([]api.Instance{*inst})
	}
	p.Data = data
	return data
}

// WritePoll は状態の取り直し用の JSON（{sig, statuses}）を返す。画面の data-poll-sig と同じ sig を使う。
func WritePoll(w http.ResponseWriter, items []api.Instance) {
	st := make(map[string]string, len(items))
	for _, it := range items {
		st[it.ID] = it.Status
	}
	writePollJSON(w, map[string]any{"sig": PollSig(items), "statuses": st})
}

// WritePollRedirect は、画面を別の場所へ移すよう伝える JSON を返す（削除が終わったものなど）。
func WritePollRedirect(w http.ResponseWriter, to string) {
	writePollJSON(w, map[string]any{"sig": "gone", "redirect": to})
}

// WritePollError は取り直しに失敗したことを JSON で返す。
func WritePollError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if api.IsNotFound(err) {
		status = http.StatusNotFound
	}
	WriteJSONError(w, status, api.CodeOf(err), Message(api.CodeOf(err)))
}

func writePollJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

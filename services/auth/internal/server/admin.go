package server

import (
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

const (
	defaultPerPage = 50
	maxPerPage     = 200
	maxGroups      = 50
)

func validationFailed(w http.ResponseWriter, fields validate.Errors) {
	writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力内容に誤りがあります", fields)
}

func userNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "not_found", "ユーザーが見つかりません", nil)
}

// lastAdmin は管理者のグループの有効な最後の 1 人を外そうとしたときの 409。
func (s *Server) lastAdmin(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "last_admin",
		"この利用者は "+s.opts.AdminGroup+" グループの有効な最後の 1 人なので、無効にすることもグループから外すこともできません。先に別の管理者を用意してください。", nil)
}

type listResponse struct {
	Items   []userJSON `json:"items"`
	Total   int        `json:"total"`
	Page    int        `json:"page"`
	PerPage int        `json:"per_page"`
}

// parsePaging は page と per_page を読む。per_page は上限に丸める。
func parsePaging(q url.Values, errs validate.Errors) (page, perPage int) {
	page, perPage = 1, defaultPerPage
	if v := q.Get("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			errs.Add("page", "page は 1 以上の整数にしてください")
		} else {
			page = n
		}
	}
	if v := q.Get("per_page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			errs.Add("per_page", "per_page は 1 以上の整数にしてください")
		} else {
			perPage = min(n, maxPerPage)
		}
	}
	return page, perPage
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	errs := validate.Errors{}
	page, perPage := parsePaging(q, errs)
	group := q.Get("group")
	if group != "" && !config.GroupNameRe.MatchString(group) {
		errs.Add("group", "グループ名の形式が正しくありません")
	}
	query := q.Get("q")
	if len([]rune(query)) > 254 {
		errs.Add("q", "検索語が長すぎます")
	}
	if len(errs) > 0 {
		validationFailed(w, errs)
		return
	}
	users, total, err := s.st.ListUsers(r.Context(), store.ListFilter{
		Query: query, Group: group, Limit: perPage, Offset: (page - 1) * perPage,
	})
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	items := make([]userJSON, 0, len(users))
	for _, u := range users {
		items = append(items, toUserJSON(u))
	}
	writeJSON(w, http.StatusOK, listResponse{Items: items, Total: total, Page: page, PerPage: perPage})
}

func (s *Server) handleGetUser(w http.ResponseWriter, r *http.Request) {
	u, err := s.st.GetUserDetail(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		userNotFound(w)
		return
	}
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, userResponse{User: toUserJSON(u)})
}

func (s *Server) handlePatchUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Disabled *bool `json:"disabled"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Disabled == nil {
		validationFailed(w, validate.Errors{"disabled": "disabled（true か false）を指定してください"})
		return
	}
	u, err := s.st.SetDisabled(r.Context(), r.PathValue("id"), *in.Disabled, s.now(), s.opts.AdminGroup)
	if errors.Is(err, store.ErrNotFound) {
		userNotFound(w)
		return
	}
	if errors.Is(err, store.ErrLastAdmin) {
		s.lastAdmin(w)
		return
	}
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	s.log.Info("ユーザーの無効化を切り替えました", "user_id", u.ID, "disabled", *in.Disabled)
	u, err = s.st.GetUserDetail(r.Context(), u.ID)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, userResponse{User: toUserJSON(u)})
}

func (s *Server) handlePutGroups(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Groups *[]string `json:"groups"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Groups == nil {
		validationFailed(w, validate.Errors{"groups": "groups（グループ名の配列）を指定してください"})
		return
	}
	seen := map[string]bool{}
	names := []string{}
	for _, g := range *in.Groups {
		if !config.GroupNameRe.MatchString(g) {
			validationFailed(w, validate.Errors{"groups": "グループ名は小文字の英数字と . _ - で、64 文字以下にしてください"})
			return
		}
		if !seen[g] {
			seen[g] = true
			names = append(names, g)
		}
	}
	if len(names) > maxGroups {
		validationFailed(w, validate.Errors{"groups": "グループが多すぎます"})
		return
	}
	sort.Strings(names)
	u, err := s.st.SetUserGroups(r.Context(), r.PathValue("id"), names, s.now(), s.opts.NewID, s.opts.AdminGroup)
	if errors.Is(err, store.ErrNotFound) {
		userNotFound(w)
		return
	}
	if errors.Is(err, store.ErrLastAdmin) {
		s.lastAdmin(w)
		return
	}
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	s.log.Info("ユーザーのグループを変更しました", "user_id", u.ID, "groups", names)
	writeJSON(w, http.StatusOK, userResponse{User: toUserJSON(u)})
}

package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
)

// errorBody は JSON のエラーの形（設計書 3 章）。画面から呼ぶ API では、続けて開く画面を redirect で示すことがある。
type errorBody struct {
	Error    apiError `json:"error"`
	Redirect string   `json:"redirect,omitempty"`
}

const internalErrorMessage = "内部エラーが発生しました。しばらくしてから、もう一度お試しください。"

type apiError struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// writeRawJSON はヘッダーを変えずに JSON を書く。
func writeRawJSON(w http.ResponseWriter, v any) {
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string, fields map[string]string) {
	writeJSON(w, status, errorBody{Error: apiError{Code: code, Message: msg, Fields: fields}})
}

// writeErrorRedirect は、続けて開く画面（ログインや本人確認）を添えたエラーを返す。
func writeErrorRedirect(w http.ResponseWriter, status int, code, msg, redirect string) {
	writeJSON(w, status, errorBody{Error: apiError{Code: code, Message: msg}, Redirect: redirect})
}

// jsonInternalError は JSON の API（管理 API、画面から呼ぶ API）の内部エラー。
func (s *Server) jsonInternalError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "内部エラー", "method", r.Method, "pattern", r.Pattern, "err", err)
	writeError(w, http.StatusInternalServerError, "internal_error", internalErrorMessage, nil)
}

// decodeJSON は本文を v に読み込む。失敗したらエラーを書いて false を返す。
// 本文の上限（MaxBytesReader）は呼び出し側のミドルウェア（admin、jsonAPI）で掛けてある。
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "リクエストが大きすぎます", nil)
			return false
		}
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_json", "リクエストの本文が空です", nil)
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "JSON を解釈できません", nil)
		return false
	}
	if dec.More() {
		writeError(w, http.StatusBadRequest, "invalid_json", "JSON の後ろに余分なデータがあります", nil)
		return false
	}
	return true
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type userJSON struct {
	ID            string   `json:"id"`
	Email         string   `json:"email"`
	DisplayName   string   `json:"display_name"`
	Groups        []string `json:"groups"`
	EmailVerified bool     `json:"email_verified"`
	Disabled      bool     `json:"disabled"`
	PasskeyCount  int      `json:"passkey_count"`
	CreatedAt     string   `json:"created_at"`
}

func toUserJSON(u store.User) userJSON {
	g := u.Groups
	if g == nil {
		g = []string{}
	}
	return userJSON{
		ID:            u.ID,
		Email:         u.Email,
		DisplayName:   u.DisplayName,
		Groups:        g,
		EmailVerified: u.EmailVerifiedAt != nil,
		Disabled:      u.DisabledAt != nil,
		PasskeyCount:  u.PasskeyCount,
		CreatedAt:     formatTime(u.CreatedAt),
	}
}

type userResponse struct {
	User userJSON `json:"user"`
}

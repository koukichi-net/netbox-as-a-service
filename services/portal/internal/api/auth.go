package api

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// User は auth の管理 API の利用者（design.md 12 章「管理 API」）。
type User struct {
	ID            string    `json:"id"`
	Email         string    `json:"email"`
	DisplayName   string    `json:"display_name"`
	Groups        []string  `json:"groups"`
	EmailVerified bool      `json:"email_verified"`
	Disabled      bool      `json:"disabled"`
	PasskeyCount  int       `json:"passkey_count"`
	CreatedAt     time.Time `json:"created_at"`
}

// InGroup は利用者がグループに入っているかを返す。
func (u User) InGroup(g string) bool {
	for _, x := range u.Groups {
		if x == g {
			return true
		}
	}
	return false
}

// AuthAdmin は auth の管理 API（admin-portal だけが使う。Bearer は AUTH_ADMIN_TOKEN）。
type AuthAdmin struct{ *client }

func NewAuthAdmin(base, token string, hc *http.Client) *AuthAdmin {
	return &AuthAdmin{newClient(base, token, hc)}
}

type userEnvelope struct {
	User User `json:"user"`
}

func (a *AuthAdmin) GetUser(ctx context.Context, id string) (*User, error) {
	var out userEnvelope
	if err := a.do(ctx, http.MethodGet, "/v1/users/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out.User, nil
}

// ListUsers は利用者の一覧を返す。group を指定すると、そのグループの人だけにする。
func (a *AuthAdmin) ListUsers(ctx context.Context, q, group string, page, perPage int) (*List[User], error) {
	var out List[User]
	path := "/v1/users" + query("q", q, "group", group, "page", itoa(page), "per_page", itoa(perPage))
	if err := a.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *AuthAdmin) SetDisabled(ctx context.Context, id string, disabled bool) (*User, error) {
	var out userEnvelope
	if err := a.do(ctx, http.MethodPatch, "/v1/users/"+url.PathEscape(id), map[string]bool{"disabled": disabled}, &out); err != nil {
		return nil, err
	}
	return &out.User, nil
}

// SetGroups は利用者のグループを groups に置き換える。
func (a *AuthAdmin) SetGroups(ctx context.Context, id string, groups []string) (*User, error) {
	if groups == nil {
		groups = []string{}
	}
	var out userEnvelope
	if err := a.do(ctx, http.MethodPut, "/v1/users/"+url.PathEscape(id)+"/groups", map[string][]string{"groups": groups}, &out); err != nil {
		return nil, err
	}
	return &out.User, nil
}

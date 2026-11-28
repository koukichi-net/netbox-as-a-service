package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/password"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

// BootstrapAdmin は groups[0] のグループに有効な（確認済みで無効化されていない）人が 1 人もいないときに、
// 指定のメールアドレスとパスワードで管理者を作り（確認済みとして）、groups のすべてに入れる。
// 同じメールアドレスの利用者がすでにいるときは、確認済みで有効ならグループに入れるだけにし、パスワードは上書きしない。
// 無効化された利用者は有効に戻さず、メールアドレスの確認が済んでいない利用者（他人が先に登録したかもしれない）は
// 管理者にしない。どちらも警告を出すだけにする。
func BootstrapAdmin(ctx context.Context, st *store.Store, h *password.Hasher, log *slog.Logger,
	email, pass string, groups []string, now time.Time, newID func() string) error {
	if len(groups) == 0 {
		return errors.New("管理者のグループが指定されていません")
	}
	n, err := st.CountActiveGroupMembers(ctx, groups[0])
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if email == "" {
		log.Warn("管理者のグループに有効な人が 1 人もいません。BOOTSTRAP_ADMIN_EMAIL と BOOTSTRAP_ADMIN_PASSWORD を設定して起動し直してください", "group", groups[0])
		return nil
	}
	email = validate.NormalizeEmail(email)
	if m := validate.Email(email); m != "" {
		return fmt.Errorf("BOOTSTRAP_ADMIN_EMAIL: %s", m)
	}
	if m := validate.Password(pass); m != "" {
		return fmt.Errorf("BOOTSTRAP_ADMIN_PASSWORD: %s", m)
	}
	now = now.UTC().Truncate(time.Microsecond)
	existing, err := st.GetUserByEmail(ctx, email)
	switch {
	case err == nil:
		switch {
		case existing.DisabledAt != nil:
			log.Warn("BOOTSTRAP_ADMIN_EMAIL の利用者は無効化されているため、管理者にしませんでした。管理者のグループに有効な人がいません",
				"user_id", existing.ID, "group", groups[0])
			return nil
		case existing.EmailVerifiedAt == nil:
			log.Warn("BOOTSTRAP_ADMIN_EMAIL の利用者はメールアドレスの確認が済んでいないため、管理者にしませんでした。管理者のグループに有効な人がいません",
				"user_id", existing.ID, "group", groups[0])
			return nil
		}
		if err := st.AddUserToGroups(ctx, existing.ID, groups, now, newID); err != nil {
			return err
		}
		log.Warn("既存の利用者を管理者のグループに入れました（BOOTSTRAP_ADMIN_*。パスワードは変えていません）", "user_id", existing.ID, "groups", groups)
		return nil
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	hash, err := h.Hash(ctx, pass)
	if err != nil {
		return err
	}
	u := store.User{
		ID: newID(), Email: email, DisplayName: "Administrator", PasswordHash: hash,
		EmailVerifiedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := st.CreateUser(ctx, u, nil); err != nil {
		// 別のプロセスが同時に作った場合
		if errors.Is(err, store.ErrEmailTaken) {
			return nil
		}
		return err
	}
	if err := st.AddUserToGroups(ctx, u.ID, groups, now, newID); err != nil {
		return err
	}
	log.Info("最初の管理者を作りました", "user_id", u.ID, "groups", groups)
	return nil
}

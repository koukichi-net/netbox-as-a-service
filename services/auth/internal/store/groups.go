package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"time"
)

// ensureGroup は名前のグループを探し、なければ作って ID を返す。
func ensureGroup(ctx context.Context, tx *sql.Tx, name string, now time.Time, newID func() string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM `groups` WHERE name = ?", name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id = newID()
	if _, err := tx.ExecContext(ctx, "INSERT INTO `groups` (id, name, created_at) VALUES (?, ?, ?)", id, name, now.UTC()); err != nil {
		if !isDuplicate(err) {
			return "", err
		}
		// 同時に作られた場合
		if err := tx.QueryRowContext(ctx, "SELECT id FROM `groups` WHERE name = ?", name).Scan(&id); err != nil {
			return "", err
		}
	}
	return id, nil
}

// lockGroup は名前のグループの行を FOR UPDATE で押さえ、ID を返す。name が空かグループがなければ空を返す。
func lockGroup(ctx context.Context, tx *sql.Tx, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM `groups` WHERE name = ? FOR UPDATE", name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// activeMember は「確認済みで無効化されていない」利用者の条件。
const activeMember = "u.disabled_at IS NULL AND u.email_verified_at IS NOT NULL"

// guardLastAdmin は userID がグループ gid の有効な最後の 1 人なら ErrLastAdmin を返す。
// 呼ぶ前に lockGroup でグループの行を押さえておくこと（数えるのは押さえたあとの最新の値）。
func guardLastAdmin(ctx context.Context, tx *sql.Tx, gid, userID string) error {
	if gid == "" {
		return nil
	}
	var self, others int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(ug.user_id = ?), 0), COALESCE(SUM(ug.user_id <> ?), 0)
		FROM user_groups ug JOIN users u ON u.id = ug.user_id WHERE ug.group_id = ? AND `+activeMember+` FOR SHARE`,
		userID, userID, gid).Scan(&self, &others); err != nil {
		return err
	}
	if self > 0 && others == 0 {
		return ErrLastAdmin
	}
	return nil
}

// SetUserGroups はユーザーのグループを names に置き換える。ないグループは作る。
// protectGroup（管理者のグループ）の有効な最後の 1 人をそのグループから外そうとしたら ErrLastAdmin を返す。
func (s *Store) SetUserGroups(ctx context.Context, userID string, names []string, now time.Time, newID func() string, protectGroup string) (User, error) {
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		gid, err := lockGroup(ctx, tx, protectGroup)
		if err != nil {
			return err
		}
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id = ? FOR UPDATE", userID).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if !slices.Contains(names, protectGroup) {
			if err := guardLastAdmin(ctx, tx, gid, userID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM user_groups WHERE user_id = ?", userID); err != nil {
			return err
		}
		for _, n := range names {
			gid, err := ensureGroup(ctx, tx, n, now, newID)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO user_groups (user_id, group_id, created_at) VALUES (?, ?, ?)",
				userID, gid, now.UTC()); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE users SET updated_at = ? WHERE id = ?", now.UTC(), userID)
		return err
	})
	if err != nil {
		return User{}, err
	}
	return s.GetUserDetail(ctx, userID)
}

// AddUserToGroups はユーザーをグループに加える（すでに入っていれば何もしない）。
func (s *Store) AddUserToGroups(ctx context.Context, userID string, names []string, now time.Time, newID func() string) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, n := range names {
			gid, err := ensureGroup(ctx, tx, n, now, newID)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO user_groups (user_id, group_id, created_at) VALUES (?, ?, ?)",
				userID, gid, now.UTC()); err != nil {
				return err
			}
		}
		return nil
	})
}

// CountActiveGroupMembers はグループに属する有効な（確認済みで無効化されていない）人数を返す。グループがなければ 0。
func (s *Store) CountActiveGroupMembers(ctx context.Context, name string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_groups ug JOIN `groups` g ON g.id = ug.group_id JOIN users u ON u.id = ug.user_id WHERE g.name = ? AND "+activeMember, name).Scan(&n)
	return n, err
}

// UserGroups はユーザーのグループ名を名前順に返す。
func (s *Store) UserGroups(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT g.name FROM user_groups ug JOIN `groups` g ON g.id = ug.group_id WHERE ug.user_id = ?", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out, rows.Err()
}

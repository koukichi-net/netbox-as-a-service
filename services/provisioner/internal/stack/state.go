package stack

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Store は STATE_DIR/<netbox_id>/ の読み書きを受け持つ。
//
//	compose.yaml   描画した compose ファイル
//	*.env          サービスごとの秘密（compose の env_file）
//	secrets.json   秘密の正本
//	admin.json     管理者の初期パスワードと、作成・通知の記録
//	image.json     使う NetBox イメージ（ID と変わらないタグ）
//	network.json   テナントの網に割り当てたアドレス
type Store struct {
	Root string

	subnetMu sync.Mutex // 網のアドレスの割り当て全体を守る（netbox_id ごとのロックとは別）
}

const (
	ComposeFile = "compose.yaml"
	secretsFile = "secrets.json"
	adminFile   = "admin.json"
	imageFile   = "image.json"
	networkFile = "network.json"
)

func (s *Store) Dir(netboxID string) (string, error) {
	if err := ValidateNetboxID(netboxID); err != nil {
		return "", err
	}
	return filepath.Join(s.Root, netboxID), nil
}

func (s *Store) ensureDir(netboxID string) (string, error) {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Exists は netbox_id の状態ディレクトリに秘密が保存されているかを返す。
func (s *Store) Exists(netboxID string) (bool, error) {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join(dir, secretsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// EnsureSecrets は保存済みの秘密を返す。なければ作って保存する（冪等）。
func (s *Store) EnsureSecrets(netboxID string) (*Secrets, bool, error) {
	sec, err := s.LoadSecrets(netboxID)
	if err == nil {
		return sec, false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	dir, err := s.ensureDir(netboxID)
	if err != nil {
		return nil, false, err
	}
	sec, err = NewSecrets()
	if err != nil {
		return nil, false, err
	}
	b, _ := json.MarshalIndent(sec, "", "  ")
	if err := WriteFileAtomic(filepath.Join(dir, secretsFile), b, 0o600); err != nil {
		return nil, false, err
	}
	return sec, true, nil
}

func (s *Store) LoadSecrets(netboxID string) (*Secrets, error) {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, secretsFile))
	if err != nil {
		return nil, err
	}
	var sec Secrets
	if err := json.Unmarshal(b, &sec); err != nil {
		return nil, fmt.Errorf("%s: %w", secretsFile, err)
	}
	if !sec.valid() {
		return nil, fmt.Errorf("%s: incomplete secrets", secretsFile)
	}
	return &sec, nil
}

// AdminState は管理者アカウントの作成と通知の記録。
// Password は通知が済んだら消す（初期パスワードを残し続けない）。
type AdminState struct {
	Password   string     `json:"password,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	NotifiedAt *time.Time `json:"notified_at,omitempty"`
}

// EnsureAdmin は管理者の状態を返す。なければ初期パスワードを作って保存する。
func (s *Store) EnsureAdmin(netboxID string) (*AdminState, error) {
	a, err := s.LoadAdmin(netboxID)
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	pw, err := NewAdminPassword()
	if err != nil {
		return nil, err
	}
	a = &AdminState{Password: pw}
	return a, s.SaveAdmin(netboxID, a)
}

func (s *Store) LoadAdmin(netboxID string) (*AdminState, error) {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, adminFile))
	if err != nil {
		return nil, err
	}
	var a AdminState
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("%s: %w", adminFile, err)
	}
	return &a, nil
}

func (s *Store) SaveAdmin(netboxID string, a *AdminState) error {
	dir, err := s.ensureDir(netboxID)
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(a, "", "  ")
	return WriteFileAtomic(filepath.Join(dir, adminFile), b, 0o600)
}

// ImageRecord はテナントで使う NetBox イメージ。一度記録したら、版上げの操作をするまで変えない。
type ImageRecord struct {
	ID         string    `json:"id"`            // sha256:…
	Tag        string    `json:"tag,omitempty"` // 変わらないタグ（例 naas-netbox:4.7.6-0123456789ab）
	RecordedAt time.Time `json:"recorded_at"`
}

// Ref は compose に書くイメージの参照（ID で固定する。タグが付け替えられても変わらない）。
func (r *ImageRecord) Ref() string { return r.ID }

// Display は complete で tenant に返す名前（タグが無ければ ID）。
func (r *ImageRecord) Display() string {
	if r.Tag != "" {
		return r.Tag
	}
	return r.ID
}

// LoadImage は記録を読む。無ければ fs.ErrNotExist を包んだエラー。
func (s *Store) LoadImage(netboxID string) (*ImageRecord, error) {
	var r ImageRecord
	if err := s.readJSON(netboxID, imageFile, &r); err != nil {
		return nil, err
	}
	if r.ID == "" {
		return nil, fmt.Errorf("%s: no image id", imageFile)
	}
	return &r, nil
}

func (s *Store) SaveImage(netboxID string, r *ImageRecord) error {
	return s.writeJSON(netboxID, imageFile, r)
}

// NetworkRecord はテナントの網に割り当てたアドレス。
type NetworkRecord struct {
	Subnet string `json:"subnet"`
}

func (s *Store) LoadNetwork(netboxID string) (*NetworkRecord, error) {
	var r NetworkRecord
	if err := s.readJSON(netboxID, networkFile, &r); err != nil {
		return nil, err
	}
	if _, err := netip.ParsePrefix(r.Subnet); err != nil {
		return nil, fmt.Errorf("%s: %w", networkFile, err)
	}
	return &r, nil
}

// ErrPoolExhausted は網のアドレスに空きが無いこと。
var ErrPoolExhausted = errors.New("tenant subnet pool exhausted")

// AllocateSubnet は netbox_id に /28 を 1 つ割り当てて記録する。記録済みならそれを返す。
// STATE_DIR にある全テナントの記録を見て、空きの先頭を取る。
func (s *Store) AllocateSubnet(netboxID string, pool netip.Prefix) (string, error) {
	if err := ValidateNetboxID(netboxID); err != nil {
		return "", err
	}
	s.subnetMu.Lock()
	defer s.subnetMu.Unlock()
	if r, err := s.LoadNetwork(netboxID); err == nil {
		return r.Subnet, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	used := map[netip.Prefix]bool{}
	entries, err := os.ReadDir(s.Root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() || ValidateNetboxID(e.Name()) != nil {
			continue
		}
		r, err := s.LoadNetwork(e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			// 読めない記録があるときは、重複を避けるため割り当てない
			return "", fmt.Errorf("%s: %w", e.Name(), err)
		}
		p, _ := netip.ParsePrefix(r.Subnet)
		used[p.Masked()] = true
	}
	subnet, ok := firstFree(pool, 28, used)
	if !ok {
		return "", ErrPoolExhausted
	}
	if err := s.writeJSON(netboxID, networkFile, &NetworkRecord{Subnet: subnet.String()}); err != nil {
		return "", err
	}
	return subnet.String(), nil
}

// firstFree は pool を /bits に区切り、used に無い先頭を返す。
func firstFree(pool netip.Prefix, bits int, used map[netip.Prefix]bool) (netip.Prefix, bool) {
	if !pool.Addr().Is4() || pool.Bits() > bits {
		return netip.Prefix{}, false
	}
	base := pool.Masked().Addr().As4()
	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	step := uint32(1) << (32 - bits)
	count := uint32(1) << (bits - pool.Bits())
	for i := range count {
		v := start + i*step
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), bits)
		if !used[p] {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

func (s *Store) readJSON(netboxID, name string, v any) error {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (s *Store) writeJSON(netboxID, name string, v any) error {
	dir, err := s.ensureDir(netboxID)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dir, name), b, 0o600)
}

// ConfigInCompose は保存済みの compose から NAAS_PLUGINS の値と MCP サーバーの有無を読む（reconfigure の巻き戻し用）。
func (s *Store) ConfigInCompose(netboxID string) (*StackConfig, error) {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, ComposeFile))
	if err != nil {
		return nil, err
	}
	return parseComposeConfig(b)
}

// WriteStack は compose ファイルと env ファイルを書き、compose ファイルのパスを返す。
func (s *Store) WriteStack(netboxID string, compose []byte, envFiles map[string][]byte) (string, error) {
	dir, err := s.ensureDir(netboxID)
	if err != nil {
		return "", err
	}
	for name, body := range envFiles {
		if err := WriteFileAtomic(filepath.Join(dir, name), body, 0o600); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, ComposeFile)
	if err := WriteFileAtomic(path, compose, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// ComposePath は保存済みの compose ファイルのパスを返す（なければ空文字）。
func (s *Store) ComposePath(netboxID string) (string, error) {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, ComposeFile)
	if _, err := os.Stat(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return p, nil
}

// Remove は状態ディレクトリを消す。なくても成功とする。
func (s *Store) Remove(netboxID string) error {
	dir, err := s.Dir(netboxID)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// WriteFileAtomic は同じディレクトリの一時ファイルに書いてから rename で置き換える。
// 一時ファイルの名前は "." で始め、拡張子を .tmp にする（Traefik の file provider に拾わせない）。
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	// rename をディスクに確定させる（失敗しても内容は正しいので無視する）
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// WriteTraefik は Traefik の動的設定を原子的に置く。
func WriteTraefik(dynamicDir, netboxID string, body []byte) error {
	if err := ValidateNetboxID(netboxID); err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dynamicDir, TraefikFileName(netboxID)), body, 0o644)
}

// RemoveTraefik は Traefik の動的設定を消す。なくても成功とする。
func RemoveTraefik(dynamicDir, netboxID string) error {
	if err := ValidateNetboxID(netboxID); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(dynamicDir, TraefikFileName(netboxID)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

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

// Store は STATE_DIR/<headscale_id>/ の読み書きを受け持つ。STATE_DIR は STATE_VOLUME の根をマウントしたもの。
//
//	compose.yaml        描画した compose ファイル（0600）
//	config/config.yaml  Headscale の設定。テナントのコンテナが config/ だけを読み取り専用でマウントする
//	image.json          使う Headscale イメージ（ID と参照）
//	network.json        テナントの網に割り当てたアドレス
//	api_key.json        運営用の API キー（0600。やり直しのときに使い回す）
//	notify.json         haas_instance_ready を依頼した記録
type Store struct {
	Root string

	subnetMu sync.Mutex // 網のアドレスの割り当て全体を守る（headscale_id ごとのロックとは別）
}

const (
	ComposeFile = "compose.yaml"
	configDir   = "config"
	ConfigFile  = "config.yaml"
	imageFile   = "image.json"
	networkFile = "network.json"
	apiKeyFile  = "api_key.json"
	notifyFile  = "notify.json"
)

func (s *Store) Dir(id string) (string, error) {
	if err := ValidateHeadscaleID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.Root, id), nil
}

func (s *Store) ensureDir(id string) (string, error) {
	dir, err := s.Dir(id)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Exists は headscale_id の compose ファイルが保存されているか（構築したことがあるか）を返す。
func (s *Store) Exists(id string) (bool, error) {
	p, err := s.ComposePath(id)
	return p != "", err
}

// ImageRecord はテナントで使う Headscale イメージ。一度記録したら変えない（版の更新は 1.0 では扱わない）。
type ImageRecord struct {
	ID         string    `json:"id"`            // sha256:…（compose に書く）
	Ref        string    `json:"ref,omitempty"` // 記録したときの HEADSCALE_IMAGE（タグと digest）
	RecordedAt time.Time `json:"recorded_at"`
}

// Display は complete で haas-tenant に返す名前（headscale_image。参照が無ければ ID）。
func (r *ImageRecord) Display() string {
	if r.Ref != "" {
		return r.Ref
	}
	return r.ID
}

// LoadImage は記録を読む。無ければ fs.ErrNotExist を包んだエラー。
func (s *Store) LoadImage(id string) (*ImageRecord, error) {
	var r ImageRecord
	if err := s.readJSON(id, imageFile, &r); err != nil {
		return nil, err
	}
	if r.ID == "" {
		return nil, fmt.Errorf("%s: no image id", imageFile)
	}
	return &r, nil
}

func (s *Store) SaveImage(id string, r *ImageRecord) error {
	return s.writeJSON(id, imageFile, r)
}

// NetworkRecord はテナントの網に割り当てたアドレス。
type NetworkRecord struct {
	Subnet string `json:"subnet"`
}

func (s *Store) LoadNetwork(id string) (*NetworkRecord, error) {
	var r NetworkRecord
	if err := s.readJSON(id, networkFile, &r); err != nil {
		return nil, err
	}
	if _, err := netip.ParsePrefix(r.Subnet); err != nil {
		return nil, fmt.Errorf("%s: %w", networkFile, err)
	}
	return &r, nil
}

// ErrPoolExhausted は網のアドレスに空きが無いこと。
var ErrPoolExhausted = errors.New("tenant subnet pool exhausted")

// AllocateSubnet は headscale_id に /28 を 1 つ割り当てて記録する。記録済みならそれを返す。
// STATE_DIR にある全テナントの記録を見て、空きの先頭を取る。
func (s *Store) AllocateSubnet(id string, pool netip.Prefix) (string, error) {
	if err := ValidateHeadscaleID(id); err != nil {
		return "", err
	}
	s.subnetMu.Lock()
	defer s.subnetMu.Unlock()
	if r, err := s.LoadNetwork(id); err == nil {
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
		if !e.IsDir() || ValidateHeadscaleID(e.Name()) != nil {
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
	if err := s.writeJSON(id, networkFile, &NetworkRecord{Subnet: subnet.String()}); err != nil {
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

// APIKeyRecord は運営用の Headscale の API キー。キーは秘密なのでログに出さない。
type APIKeyRecord struct {
	Key       string    `json:"key"`
	Prefix    string    `json:"prefix"` // hskey-api-<12 文字>（apikeys list の prefix と照らす）
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// StalePrefixes は作り直す前の運営用のキーの接頭辞のうち、Headscale からまだ消せていないもの（次の回に消し直す）。
	// 消すのはここに記録した接頭辞だけ（利用者が作ったキーには触れない）
	StalePrefixes []string `json:"stale_prefixes,omitempty"`
}

// LoadAPIKey は記録を読む。無ければ fs.ErrNotExist を包んだエラー。
func (s *Store) LoadAPIKey(id string) (*APIKeyRecord, error) {
	var r APIKeyRecord
	if err := s.readJSON(id, apiKeyFile, &r); err != nil {
		return nil, err
	}
	if r.Key == "" || r.Prefix == "" {
		return nil, fmt.Errorf("%s: incomplete record", apiKeyFile)
	}
	return &r, nil
}

func (s *Store) SaveAPIKey(id string, r *APIKeyRecord) error {
	return s.writeJSON(id, apiKeyFile, r)
}

// NotifyRecord は haas_instance_ready を依頼した記録（二度目の依頼をしない）。
type NotifyRecord struct {
	NotifiedAt time.Time `json:"notified_at"`
}

// Notified は haas_instance_ready を依頼済みかを返す。
func (s *Store) Notified(id string) (bool, error) {
	var r NotifyRecord
	err := s.readJSON(id, notifyFile, &r)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && !r.NotifiedAt.IsZero(), err
}

func (s *Store) SaveNotified(id string, at time.Time) error {
	return s.writeJSON(id, notifyFile, &NotifyRecord{NotifiedAt: at})
}

// WriteConfig は Headscale の config.yaml を置く。テナントのコンテナ（uid 65532、cap なし）が読めるよう、
// ディレクトリは 0711、ファイルは 0644 にする（provisioner は cap を持たないので所有者を変えられない）。
// 読めるのは、0700 の STATE_DIR/<headscale_id>/ をたどれる provisioner と、config/ だけをマウントした
// このテナントのコンテナだけ（docs/haas-design.md 3.1 の「0600 相当」）。
func (s *Store) WriteConfig(id string, body []byte) error {
	dir, err := s.ensureDir(id)
	if err != nil {
		return err
	}
	cdir := filepath.Join(dir, configDir)
	if err := os.MkdirAll(cdir, 0o711); err != nil {
		return err
	}
	if err := os.Chmod(cdir, 0o711); err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(cdir, ConfigFile), body, 0o644)
}

// ReadConfig は保存済みの config.yaml を返す。無ければ fs.ErrNotExist を包んだエラー。
func (s *Store) ReadConfig(id string) ([]byte, error) {
	dir, err := s.Dir(id)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, configDir, ConfigFile))
}

// WriteCompose は compose ファイルを書き、そのパスを返す。
func (s *Store) WriteCompose(id string, compose []byte) (string, error) {
	dir, err := s.ensureDir(id)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, ComposeFile)
	if err := WriteFileAtomic(path, compose, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// ComposePath は保存済みの compose ファイルのパスを返す（なければ空文字）。
func (s *Store) ComposePath(id string) (string, error) {
	dir, err := s.Dir(id)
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
func (s *Store) Remove(id string) error {
	dir, err := s.Dir(id)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func (s *Store) readJSON(id, name string, v any) error {
	dir, err := s.Dir(id)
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

func (s *Store) writeJSON(id, name string, v any) error {
	dir, err := s.ensureDir(id)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dir, name), b, 0o600)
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

// WriteTraefik は Traefik の動的設定（haas-tenant-<headscale_id>.yml）を原子的に置く。
func WriteTraefik(dynamicDir, id string, body []byte) error {
	if err := ValidateHeadscaleID(id); err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dynamicDir, TraefikFileName(id)), body, 0o644)
}

// RemoveTraefik は Traefik の動的設定を消す。なくても成功とする（NaaS の tenant-<id>.yml には触れない）。
func RemoveTraefik(dynamicDir, id string) error {
	if err := ValidateHeadscaleID(id); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(dynamicDir, TraefikFileName(id)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

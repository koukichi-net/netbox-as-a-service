package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// startPasskeyVerify は、ブラウザーから届いたパスキーの応答の検証（署名の検証、登録の内容の確かめ）を
// span（passkey.verify）にする。ceremony は login、register、reauth のどれか。
// 返す要求は、その span を ctx に持つ（検証の中で読む DB の問い合わせを、この span の子にする）。
func startPasskeyVerify(r *http.Request, ceremony string) (*http.Request, trace.Span) {
	ctx, span := telemetry.StartSpan(r.Context(), "passkey.verify", attribute.String("passkey.ceremony", ceremony))
	return withContext(r, ctx), span
}

// endPasskeyVerify は passkey.verify を閉じ、結果を passkey.outcome にする。
//   - ok：検証できた
//   - rejected：検証の失敗（キャンセル、別の認証器、署名や challenge の不一致、登録の無いパスキーなど）。
//     利用者側の結果なので span のエラーにしない
//   - error：サーバー側の障害（DB を読めない、保存したパスキーの記録を読めないなど）。serverErr を span のエラーにする
func endPasskeyVerify(span trace.Span, verifyErr, serverErr error) {
	outcome := "ok"
	switch {
	case serverErr != nil:
		outcome = "error"
	case verifyErr != nil:
		outcome = "rejected"
	}
	span.SetAttributes(attribute.String("passkey.outcome", outcome))
	telemetry.End(span, serverErr)
}

// withContext は r の ctx を差し替える。同じ ctx（計装が無効で span を作らなかったとき）なら写さない。
func withContext(r *http.Request, ctx context.Context) *http.Request {
	if ctx == r.Context() {
		return r
	}
	return r.WithContext(ctx)
}

// waUser は store.User を webauthn.User に合わせる。user handle は利用者の ID（ULID、個人情報を含まない）。
type waUser struct {
	u     store.User
	creds []webauthn.Credential
	rows  []store.Passkey
}

func (w *waUser) WebAuthnID() []byte                         { return []byte(w.u.ID) }
func (w *waUser) WebAuthnName() string                       { return w.u.Email }
func (w *waUser) WebAuthnDisplayName() string                { return w.u.DisplayName }
func (w *waUser) WebAuthnCredentials() []webauthn.Credential { return w.creds }

// row は credential ID に対応する行を返す。
func (w *waUser) row(credID []byte) (store.Passkey, bool) {
	for _, p := range w.rows {
		if bytes.Equal(p.CredentialID, credID) {
			return p, true
		}
	}
	return store.Passkey{}, false
}

func (s *Server) loadWAUser(r *http.Request, u store.User) (*waUser, error) {
	rows, err := s.st.ListPasskeys(r.Context(), u.ID)
	if err != nil {
		return nil, err
	}
	wu := &waUser{u: u, rows: rows}
	for _, p := range rows {
		var c webauthn.Credential
		if err := json.Unmarshal(p.Record, &c); err != nil {
			return nil, fmt.Errorf("パスキー %s の記録を読めません: %w", p.ID, err)
		}
		wu.creds = append(wu.creds, c)
	}
	return wu, nil
}

type ceremonyResponse struct {
	Ceremony string `json:"ceremony"`
	Options  any    `json:"options"`
}

// saveCeremony は手続きの状態を DB に置き、ブラウザーに渡す ID を返す。
func (s *Server) saveCeremony(r *http.Request, kind, userID, sessionID string, sd *webauthn.SessionData) (string, error) {
	data, err := json.Marshal(sd)
	if err != nil {
		return "", err
	}
	id := randomString(32)
	err = s.st.SaveCeremony(r.Context(), sha256.Sum256([]byte(id)), store.Ceremony{
		Kind: kind, UserID: userID, SessionID: sessionID, Data: data, ExpiresAt: s.now().Add(ceremonyTTL),
	})
	return id, err
}

// takeCeremony はクエリの c で手続きの状態を取り出す（一度しか使えない）。
func (s *Server) takeCeremony(r *http.Request, kind string) (store.Ceremony, webauthn.SessionData, error) {
	var sd webauthn.SessionData
	id := r.URL.Query().Get("c")
	if id == "" || len(id) > 128 {
		return store.Ceremony{}, sd, store.ErrNotFound
	}
	c, err := s.st.ConsumeCeremony(r.Context(), sha256.Sum256([]byte(id)), kind, s.now())
	if err != nil {
		return c, sd, err
	}
	if err := json.Unmarshal(c.Data, &sd); err != nil {
		return c, sd, err
	}
	return c, sd, nil
}

func ceremonyExpired(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "ceremony_expired", "時間切れになりました。もう一度お試しください。", nil)
}

type redirectResponse struct {
	Redirect string `json:"redirect"`
}

// webauthnDetail はライブラリのエラーの説明をログ用に取り出す。
func webauthnDetail(err error) string {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Type + ": " + pe.Details + " " + pe.DevInfo
	}
	return err.Error()
}

// ---- ログイン ----

func (s *Server) handlePasskeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mediation string `json:"mediation"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	mediation := protocol.MediationDefault
	if in.Mediation == "conditional" {
		mediation = protocol.MediationConditional
	}
	assertion, sd, err := s.wa.BeginDiscoverableMediatedLogin(mediation, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	id, err := s.saveCeremony(r, "login", "", "", sd)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ceremonyResponse{Ceremony: id, Options: assertion})
}

func (s *Server) handlePasskeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	arID := r.URL.Query().Get("ar")
	if arID != "" {
		if _, err := s.st.GetAuthRequest(r.Context(), arID, s.now()); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusBadRequest, "auth_request_expired",
					"ログインの手続きの期限が切れました。利用していたサービスの画面から、もう一度ログインしてください。", nil)
				return
			}
			s.jsonInternalError(w, r, err)
			return
		}
	}
	_, sd, err := s.takeCeremony(r, "login")
	if errors.Is(err, store.ErrNotFound) {
		ceremonyExpired(w)
		return
	}
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	var found *waUser
	// lookupErr はパスキーと利用者を読むときのサーバー側の障害（登録の無いパスキー＝ErrNotFound は利用者側の結果なので含めない）
	var lookupErr error
	vr, span := startPasskeyVerify(r, "login")
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		p, err := s.st.GetPasskeyByCredentialID(vr.Context(), rawID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				lookupErr = err
			}
			return nil, err
		}
		if p.UserID != string(userHandle) {
			return nil, errors.New("user handle does not match the credential")
		}
		u, err := s.st.GetUserByID(vr.Context(), p.UserID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				lookupErr = err
			}
			return nil, err
		}
		wu, err := s.loadWAUser(vr, u)
		if err != nil {
			lookupErr = err
			return nil, err
		}
		found = wu
		return wu, nil
	}
	_, cred, err := s.wa.FinishPasskeyLogin(handler, sd, vr)
	endPasskeyVerify(span, err, lookupErr)
	if err != nil {
		countLogin(r.Context(), "passkey", "failure")
		s.log.InfoContext(r.Context(), "パスキーでのログインに失敗しました", "detail", webauthnDetail(err))
		writeError(w, http.StatusUnauthorized, "passkey_invalid",
			"このパスキーではログインできませんでした。パスキーが削除されている場合は、パスワードでログインしてください。", nil)
		return
	}
	u := found.u
	if u.DisabledAt != nil {
		countLogin(r.Context(), "passkey", "disabled")
		writeError(w, http.StatusForbidden, "account_disabled", "このアカウントは無効にされています。管理者にお問い合わせください。", nil)
		return
	}
	if u.EmailVerifiedAt == nil {
		countLogin(r.Context(), "passkey", "email_unverified")
		writeError(w, http.StatusForbidden, "email_unverified", "メールアドレスの確認が済んでいません。届いたメールのリンクを開いてください。", nil)
		return
	}
	if !s.recordPasskeyUse(w, r, found, cred) {
		return
	}
	if _, err := s.startSession(w, r, u, "hwk"); err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	countLogin(r.Context(), "passkey", "success")
	s.log.InfoContext(r.Context(), "ログインしました", "user_id", u.ID, "method", "passkey")
	writeJSON(w, http.StatusOK, redirectResponse{Redirect: s.continueAfterLogin(arID)})
}

// recordPasskeyUse は認証に使ったパスキーの sign_count などを書き戻す。複製の疑いがあれば拒む。
func (s *Server) recordPasskeyUse(w http.ResponseWriter, r *http.Request, wu *waUser, cred *webauthn.Credential) bool {
	row, ok := wu.row(cred.ID)
	if !ok {
		writeError(w, http.StatusUnauthorized, "passkey_invalid", "このパスキーは登録されていません。", nil)
		return false
	}
	if cred.Authenticator.CloneWarning {
		s.log.WarnContext(r.Context(), "パスキーの sign_count が戻りました。複製の疑いがあるため拒否します", "user_id", wu.u.ID, "passkey_id", row.ID)
		writeError(w, http.StatusUnauthorized, "passkey_invalid",
			"このパスキーは安全のため使えなくなっています。パスワードでログインし、パスキーを登録し直してください。", nil)
		return false
	}
	rec, err := json.Marshal(cred)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return false
	}
	if err := s.st.UpdatePasskeyUse(r.Context(), row.ID, cred.Authenticator.SignCount, cred.Flags.BackupState, rec, s.now()); err != nil {
		s.jsonInternalError(w, r, err)
		return false
	}
	return true
}

// ---- 登録 ----

func (s *Server) jsonSession(w http.ResponseWriter, r *http.Request) (store.Session, store.User, bool) {
	se, u, ok, err := s.currentSession(r)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return se, u, false
	}
	if !ok {
		writeErrorRedirect(w, http.StatusUnauthorized, "login_required", "ログインが切れました。もう一度ログインしてください。", "/login")
		return se, u, false
	}
	return se, u, true
}

func reauthRequired(w http.ResponseWriter, next string) {
	writeErrorRedirect(w, http.StatusForbidden, "reauth_required", "続けるには、もう一度本人確認をしてください。", reauthURL(next))
}

func (s *Server) handlePasskeyRegisterBegin(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.jsonSession(w, r)
	if !ok {
		return
	}
	if !s.recentlyVerified(se) {
		reauthRequired(w, accountPasskeys)
		return
	}
	wu, err := s.loadWAUser(r, u)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	if len(wu.rows) >= s.opts.PasskeyLimit {
		writeError(w, http.StatusConflict, "passkey_limit", fmt.Sprintf("パスキーは %d 個まで登録できます。使っていないものを削除してから追加してください。", s.opts.PasskeyLimit), nil)
		return
	}
	creation, sd, err := s.wa.BeginRegistration(wu,
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		}),
		webauthn.WithExclusions(webauthn.Credentials(wu.creds).CredentialDescriptors()),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
	)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	id, err := s.saveCeremony(r, "register", u.ID, se.ID, sd)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ceremonyResponse{Ceremony: id, Options: creation})
}

func (s *Server) handlePasskeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.jsonSession(w, r)
	if !ok {
		return
	}
	c, sd, err := s.takeCeremony(r, "register")
	if errors.Is(err, store.ErrNotFound) || (err == nil && (c.SessionID != se.ID || c.UserID != u.ID)) {
		ceremonyExpired(w)
		return
	}
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	// 始めたときだけでなく、登録を終えるときにも本人確認が新しいことを確かめる（begin のあと長く置いた場合）
	if !s.recentlyVerified(se) {
		reauthRequired(w, accountPasskeys)
		return
	}
	wu, err := s.loadWAUser(r, u)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	vr, span := startPasskeyVerify(r, "register")
	cred, err := s.wa.FinishRegistration(wu, sd, vr)
	endPasskeyVerify(span, err, nil) // 検証の中で DB は読まない（失敗は利用者側の結果）
	if err != nil {
		s.log.Info("パスキーの登録に失敗しました", "user_id", u.ID, "detail", webauthnDetail(err))
		writeError(w, http.StatusBadRequest, "passkey_rejected", "パスキーを登録できませんでした。もう一度お試しください。", nil)
		return
	}
	rec, err := json.Marshal(cred)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	transports := make([]string, 0, len(cred.Transport))
	for _, t := range cred.Transport {
		transports = append(transports, string(t))
	}
	aaguid := make([]byte, 16)
	copy(aaguid, cred.Authenticator.AAGUID)
	name := uniqueName(defaultPasskeyName(aaguid, r.UserAgent()), wu.rows)
	p := store.Passkey{
		ID: s.opts.NewID(), UserID: u.ID, CredentialID: cred.ID, PublicKey: cred.PublicKey,
		SignCount: cred.Authenticator.SignCount, Transports: truncate(strings.Join(transports, ","), 255), AAGUID: aaguid,
		Name: name, BackupEligible: cred.Flags.BackupEligible, BackupState: cred.Flags.BackupState, Record: rec,
		CreatedAt: s.now(),
	}
	switch err := s.st.InsertPasskey(r.Context(), p, s.opts.PasskeyLimit); {
	case errors.Is(err, store.ErrLimit):
		writeError(w, http.StatusConflict, "passkey_limit", fmt.Sprintf("パスキーは %d 個まで登録できます。", s.opts.PasskeyLimit), nil)
		return
	case errors.Is(err, store.ErrDuplicate):
		writeError(w, http.StatusConflict, "passkey_exists", "このパスキーはすでに登録されています。", nil)
		return
	case err != nil:
		s.jsonInternalError(w, r, err)
		return
	}
	s.log.Info("パスキーを追加しました", "user_id", u.ID, "passkey_id", p.ID)
	s.notifyPasskeyChanged(u, "added", p.Name)
	s.setFlash(w, "passkey_added")
	writeJSON(w, http.StatusOK, redirectResponse{Redirect: accountPasskeys})
}

// ---- 本人確認 ----

func (s *Server) handlePasskeyReauthBegin(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.jsonSession(w, r)
	if !ok {
		return
	}
	wu, err := s.loadWAUser(r, u)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	if len(wu.creds) == 0 {
		writeError(w, http.StatusConflict, "no_passkeys", "登録されたパスキーがありません。パスワードで確認してください。", nil)
		return
	}
	assertion, sd, err := s.wa.BeginLogin(wu, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	id, err := s.saveCeremony(r, "reauth", u.ID, se.ID, sd)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ceremonyResponse{Ceremony: id, Options: assertion})
}

func (s *Server) handlePasskeyReauthFinish(w http.ResponseWriter, r *http.Request) {
	se, u, ok := s.jsonSession(w, r)
	if !ok {
		return
	}
	c, sd, err := s.takeCeremony(r, "reauth")
	if errors.Is(err, store.ErrNotFound) || (err == nil && (c.SessionID != se.ID || c.UserID != u.ID)) {
		ceremonyExpired(w)
		return
	}
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	wu, err := s.loadWAUser(r, u)
	if err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	vr, span := startPasskeyVerify(r, "reauth")
	cred, err := s.wa.FinishLogin(wu, sd, vr)
	endPasskeyVerify(span, err, nil) // 検証の中で DB は読まない（失敗は利用者側の結果）
	if err != nil {
		s.log.Info("パスキーでの本人確認に失敗しました", "user_id", u.ID, "detail", webauthnDetail(err))
		writeError(w, http.StatusUnauthorized, "passkey_invalid", "このパスキーでは確認できませんでした。", nil)
		return
	}
	if !s.recordPasskeyUse(w, r, wu, cred) {
		return
	}
	if err := s.st.MarkVerified(r.Context(), se.ID, s.now()); err != nil {
		s.jsonInternalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, redirectResponse{Redirect: safeNext(r.URL.Query().Get("next"), "/account")})
}

// ---- パスキーの名前 ----

// knownAuthenticators はよく使われるパスキーの保存先（AAGUID）と名前。
var knownAuthenticators = map[string]string{
	"fbfc3007154e4ecc8c0b6e020557d7bd": "iCloud キーチェーン",
	"dd4ec289e01d41c9bb8970fa845d4bf2": "iCloud キーチェーン",
	"ea9b8d664d011d213ce4b6b48cb575d4": "Google パスワード マネージャー",
	"adce000235bcc60a648b0b25f1f05503": "Chrome（Mac）",
	"08987058cadc4b81b6e130de50dcbe96": "Windows Hello",
	"9ddd1817af5a4672a2b93e3dd95000a9": "Windows Hello",
	"6028b017b1d44c02b4b3afcdafc96bb2": "Windows Hello",
	"bada5566a7aa401fbd9645619a55120d": "1Password",
	"d548826e79b4db40a3d811116f7e8349": "Bitwarden",
	"531126d6e717415c93203d9aa6981239": "Dashlane",
	"b84e404815dc4dd08640f4f60813c8af": "NordPass",
	"53414d53554e47000000000000000000": "Samsung Pass",
}

// defaultPasskeyName は登録したパスキーの最初の名前を決める。保存先が分からなければ、ブラウザーと OS から作る。
func defaultPasskeyName(aaguid []byte, ua string) string {
	if n, ok := knownAuthenticators[hex.EncodeToString(aaguid)]; ok {
		return n
	}
	browser, osName := "", ""
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	switch {
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"):
		osName = "iOS"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "Mac OS X"):
		osName = "Mac"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "Linux"):
		osName = "Linux"
	}
	switch {
	case browser != "" && osName != "":
		return browser + "（" + osName + "）"
	case browser != "":
		return browser
	}
	return "パスキー"
}

// uniqueName は同じ名前のパスキーがあれば番号を付ける。
func uniqueName(name string, rows []store.Passkey) string {
	taken := map[string]bool{}
	for _, p := range rows {
		taken[p.Name] = true
	}
	if !taken[name] {
		return name
	}
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s %d", name, i)
		if !taken[n] {
			return n
		}
	}
}

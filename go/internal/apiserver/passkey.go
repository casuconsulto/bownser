package apiserver

// passkey login (dec 17 2026, passkey everywhere): a webauthn
// alternative to the passcode that mints the SAME hmac session
// (issueSession) — passcode stays as fallback and as the
// enrollment bootstrap gate. contract, under the public
// /bownser prefix (stripped before this handler):
//
//	POST /auth/passkey/options        -> {challenge, rp_id,
//	                                     allow_credentials, timeout,
//	                                     count, legacy_count}
//	POST /auth/passkey                -> same session response as
//	                                     POST /auth
//	POST /auth/passkey/enroll/options -> creation options
//	POST /auth/passkey/enroll         -> {ok, credential_id, user}
//	GET  /auth/passkey/status         -> {ok, count, user, rp_id}
//	                                     (session-gated; settings ui)
//
// enroll endpoints are gated by a live passcode session or by
// the passcode itself in the body (bootstrap before any session
// exists on a new device). machine/mcp/user tokens cannot enroll:
// operator tooling is not a person with a finger.
//
// the credential registry is one json file beside the users file
// (account state), 0600, atomic rename + fsync. it holds public
// keys only, but 0600 anyway — same rule as users.json, and a
// looser file there is a smell worth refusing over (load refuses
// group/world-readable, like LoadUsersFile).
//
// challenges are server-issued, 32 random bytes, single-use
// (burned on any verify attempt, success or failure), 5 minute
// ttl, bound to ceremony purpose and, for enrollment, to the
// gated user. in-memory only: a brain restart drops outstanding
// challenges, which just means retrying the ceremony.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	passkeyChallengeTTL = 5 * time.Minute
	passkeyTimeoutMS    = 60000
	passkeyMaxChall     = 256
	passkeyMaxCreds     = 64
)

type passkeyCredential struct {
	CredentialID string   `json:"credential_id"` // base64url
	User         string   `json:"user"`
	Key          *coseKey `json:"key"`
	SignCount    uint32   `json:"sign_count"`
	CreatedAt    string   `json:"created_at"`
	LastUsedAt   string   `json:"last_used_at,omitempty"`
	// RPID is the rp the credential was enrolled under (apex
	// casuconsulto.click since dec 20 2026). absent = enrolled
	// before the apex migration, under legacyPasskeyRPID; a
	// credential can only answer ceremonies for its own rp.
	RPID string `json:"rp_id,omitempty"`
	// Transports as reported at enrollment, unioned with
	// [internal, hybrid]; absent on legacy entries, where the
	// pair is assumed so cross-device is still offered.
	Transports []string `json:"transports,omitempty"`
}

// credRPID is the rp a stored credential answers for.
func credRPID(c *passkeyCredential) string {
	if c.RPID != "" {
		return c.RPID
	}
	return legacyPasskeyRPID
}

type passkeyRegistry struct {
	Version     int                  `json:"version"`
	Credentials []*passkeyCredential `json:"credentials"`
}

type passkeyChallenge struct {
	raw     []byte
	purpose string // "get" | "create"
	user    string // create only: the gated user
	expires time.Time
}

// passkeyStore owns the registry file + outstanding challenges.
// zero value unusable; build via newPasskeyStore.
type passkeyStore struct {
	path string
	now  func() time.Time
	logf func(format string, args ...any)

	mu         sync.Mutex
	loaded     bool
	creds      []*passkeyCredential
	challenges map[string]*passkeyChallenge // b64url(challenge) -> entry
}

func newPasskeyStore(path string, now func() time.Time, logf func(string, ...any)) *passkeyStore {
	return &passkeyStore{
		path: path, now: now, logf: logf,
		challenges: map[string]*passkeyChallenge{},
	}
}

// loadLocked reads the registry once. a missing file is an empty
// registry (nobody enrolled yet); a corrupt or loose-perms file
// is an error, never a silent reset — resetting would lock oz
// out of passkey login and hide tampering.
func (p *passkeyStore) loadLocked() error {
	if p.loaded {
		return nil
	}
	info, err := os.Stat(p.path)
	if errors.Is(err, fs.ErrNotExist) {
		p.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("passkey registry %s has perms %o; must be 0600",
			p.path, info.Mode().Perm())
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		return err
	}
	var reg passkeyRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		return fmt.Errorf("passkey registry %s: %w", p.path, err)
	}
	if reg.Version != 1 {
		return fmt.Errorf("passkey registry %s: version %d, want 1", p.path, reg.Version)
	}
	for _, c := range reg.Credentials {
		if c == nil || c.CredentialID == "" || c.User == "" || c.Key == nil {
			return fmt.Errorf("passkey registry %s: malformed credential entry", p.path)
		}
		if _, err := c.Key.publicKey(); err != nil {
			return fmt.Errorf("passkey registry %s: credential for %s: %w", p.path, c.User, err)
		}
	}
	p.creds = reg.Credentials
	p.loaded = true
	return nil
}

// saveLocked writes the whole registry atomically at 0600
// (temp + fsync + rename + dir fsync, the users-file pattern).
func (p *passkeyStore) saveLocked() error {
	data, err := json.MarshalIndent(passkeyRegistry{
		Version: 1, Credentials: p.creds,
	}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(p.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".passkeys-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, p.path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func (p *passkeyStore) issueChallenge(purpose, user string) ([]byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, c := range p.challenges {
		if now.After(c.expires) {
			delete(p.challenges, k)
		}
	}
	if len(p.challenges) >= passkeyMaxChall {
		return nil, errors.New("too many outstanding passkey challenges")
	}
	p.challenges[b64urlEncode(raw)] = &passkeyChallenge{
		raw: raw, purpose: purpose, user: user,
		expires: now.Add(passkeyChallengeTTL),
	}
	return raw, nil
}

// burnChallenge consumes a challenge: present, unexpired, right
// purpose (and user, when wantUser != ""). burned either way —
// a failed ceremony never gets a second try on the same bytes.
func (p *passkeyStore) burnChallenge(raw []byte, purpose, wantUser string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := b64urlEncode(raw)
	c, ok := p.challenges[key]
	if !ok {
		return false
	}
	delete(p.challenges, key)
	if p.now().After(c.expires) || c.purpose != purpose {
		return false
	}
	if wantUser != "" && c.user != wantUser {
		return false
	}
	return subtle.ConstantTimeCompare(c.raw, raw) == 1
}

// challengeFromClientData pulls the claimed challenge out of
// clientDataJSON so the store can look it up; full verification
// (type/origin/exact bytes) still happens in verifyClientData.
func challengeFromClientData(clientDataB64 string) ([]byte, error) {
	raw, err := b64urlDecode(clientDataB64)
	if err != nil {
		return nil, err
	}
	var cd clientData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return nil, err
	}
	return b64urlDecode(cd.Challenge)
}

func (s *Server) passkeyRPID() string {
	if s.opts.PasskeyRPID != "" {
		return s.opts.PasskeyRPID
	}
	return defaultPasskeyRPID
}

// passkeyOrigins is the accepted page-origin set: the env
// override alone when set (dev), else prod + preview hardchats.
func (s *Server) passkeyOrigins() []string {
	if s.opts.PasskeyOrigin != "" {
		return []string{s.opts.PasskeyOrigin}
	}
	return defaultPasskeyOrigins
}

// loginRPID picks the rp login options advertise. new
// enrollments bind to the apex (passkeyRPID), but a credential
// enrolled under the legacy hardchats rp cannot answer an apex
// ceremony — flipping rp_id while only legacy credentials exist
// would break the one working passkey and force re-enroll. so:
// apex as soon as any apex credential is enrolled, legacy until
// then. the flip is automatic on the first apex enrollment
// (the one synced phone enrollment the ui copy asks for), and
// legacy assertions keep verifying either way (handlePasskeyLogin
// checks the credential's own rp), so a cached old client still
// logs in after the flip.
func (s *Server) loginRPID(creds []*passkeyCredential) string {
	apex := s.passkeyRPID()
	legacy := false
	for _, c := range creds {
		if credRPID(c) == apex {
			return apex
		}
		legacy = true
	}
	if legacy && apex != legacyPasskeyRPID {
		return legacyPasskeyRPID
	}
	return apex
}

// passkeyReady reports whether passkey login can run at all:
// registry configured + a session secret to mint with.
func (s *Server) passkeyReady(w http.ResponseWriter) bool {
	if s.passkeys == nil || s.secret == "" {
		writeJSON(w, 503, map[string]any{"ok": false,
			"error": "passkey auth not configured"})
		return false
	}
	return true
}

// credentialDescriptors renders webauthn descriptors for creds
// matching onlyUser ("" = all) and rpID ("" = all). transports
// always carry [internal, hybrid] (normalizeTransports), stored
// extras preserved — dropping hybrid is what hid the phone-qr
// path from desktop ceremonies.
func credentialDescriptors(creds []*passkeyCredential, onlyUser, rpID string) []map[string]any {
	out := []map[string]any{}
	for _, c := range creds {
		if onlyUser != "" && c.User != onlyUser {
			continue
		}
		if rpID != "" && credRPID(c) != rpID {
			continue
		}
		out = append(out, map[string]any{
			"id": c.CredentialID, "type": "public-key",
			"transports": normalizeTransports(c.Transports),
		})
	}
	return out
}

func (s *Server) handlePasskeyOptions(w http.ResponseWriter, r *http.Request) {
	if !s.passkeyReady(w) {
		return
	}
	p := s.passkeys
	p.mu.Lock()
	err := p.loadLocked()
	creds := append([]*passkeyCredential{}, p.creds...)
	p.mu.Unlock()
	if err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	challenge, err := p.issueChallenge("get", "")
	if err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	rpID := s.loginRPID(creds)
	legacy := 0
	for _, c := range creds {
		if credRPID(c) != s.passkeyRPID() {
			legacy++
		}
	}
	writeJSON(w, 200, map[string]any{
		"ok":                true,
		"challenge":         b64urlEncode(challenge),
		"rp_id":             rpID,
		"allow_credentials": credentialDescriptors(creds, "", rpID),
		"timeout":           passkeyTimeoutMS,
		"user_verification": "required",
		// count/legacy_count let the ui say honestly whether the
		// enrolled passkey is the synced apex shape or the old
		// platform-bound one (ids are already listed above, so
		// the counts disclose nothing new).
		"count":        len(creds),
		"legacy_count": legacy,
	})
}

func (s *Server) handlePasskeyLogin(w http.ResponseWriter, r *http.Request) {
	if !s.passkeyReady(w) {
		return
	}
	var body assertion
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if dec.Decode(&body) != nil || body.CredentialID == "" {
		unauthorized(w)
		return
	}
	challenge, err := challengeFromClientData(body.ClientDataJSON)
	if err != nil || !s.passkeys.burnChallenge(challenge, "get", "") {
		unauthorized(w)
		return
	}
	p := s.passkeys
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.loadLocked(); err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	var cred *passkeyCredential
	for _, c := range p.creds {
		if subtle.ConstantTimeCompare([]byte(c.CredentialID),
			[]byte(body.CredentialID)) == 1 {
			cred = c
			break
		}
	}
	if cred == nil {
		unauthorized(w)
		return
	}
	// verify against the credential's own rp: apex for new
	// enrollments, legacy for pre-migration ones (compat).
	signCount, err := verifyAssertion(cred.Key, body, challenge,
		credRPID(cred), s.passkeyOrigins())
	if err != nil {
		if s.opts.Logf != nil {
			s.opts.Logf("api: passkey assertion refused for %s: %v", cred.User, err)
		}
		unauthorized(w)
		return
	}
	// clone detection: a counter that fails to advance (both
	// nonzero — some authenticators always report 0) means the
	// private key exists in two places. refuse, loudly.
	if signCount != 0 && cred.SignCount != 0 && signCount <= cred.SignCount {
		if s.opts.Logf != nil {
			s.opts.Logf("api: passkey signCount regression for %s: %d <= %d, refused (possible cloned authenticator)",
				cred.User, signCount, cred.SignCount)
		}
		unauthorized(w)
		return
	}
	if signCount > cred.SignCount {
		cred.SignCount = signCount
	}
	cred.LastUsedAt = s.opts.Now().UTC().Format(time.RFC3339)
	if err := p.saveLocked(); err != nil {
		// the assertion verified; a registry write failure must
		// not lock oz out, but it must be loud — signCount
		// persistence is the clone detector.
		if s.opts.Logf != nil {
			s.opts.Logf("api: passkey registry save after login failed: %v", err)
		}
	}
	s.issueSession(w, r, cred.User)
}

// enrollGate resolves who may enroll: a live passcode-session
// token (that user), or the passcode in the body (the session
// user — bootstrap). anything else 401s. bodyPasscode may be "".
func (s *Server) enrollGate(r *http.Request, bodyPasscode string) (string, bool) {
	if user, kind := s.authedIdentity(r); kind == authSession && user != "" {
		return user, true
	}
	if bodyPasscode != "" && s.passcodeMatches(bodyPasscode) {
		return s.sessionUser(), true
	}
	return "", false
}

func (s *Server) handlePasskeyEnrollOptions(w http.ResponseWriter, r *http.Request) {
	if !s.passkeyReady(w) {
		return
	}
	var body struct {
		Passcode string `json:"passcode"`
	}
	// body is optional (session-gated callers send none / {})
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	user, ok := s.enrollGate(r, body.Passcode)
	if !ok {
		unauthorized(w)
		return
	}
	p := s.passkeys
	p.mu.Lock()
	err := p.loadLocked()
	creds := append([]*passkeyCredential{}, p.creds...)
	p.mu.Unlock()
	if err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	challenge, err := p.issueChallenge("create", user)
	if err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":        true,
		"challenge": b64urlEncode(challenge),
		"rp_id":     s.passkeyRPID(),
		"rp":        map[string]any{"id": s.passkeyRPID(), "name": "casuconsulto.click"},
		"user": map[string]any{
			"id":           base64.RawURLEncoding.EncodeToString([]byte(user)),
			"name":         user,
			"display_name": user,
		},
		"pub_key_cred_params": []map[string]any{
			{"type": "public-key", "alg": coseAlgES256},
			{"type": "public-key", "alg": coseAlgEdDSA},
			{"type": "public-key", "alg": coseAlgRS256},
		},
		"timeout":     passkeyTimeoutMS,
		"attestation": "none",
		// exclude only apex-rp credentials: a legacy credential
		// must not block creating its apex replacement on the
		// same authenticator.
		"exclude_credentials": credentialDescriptors(creds, user, s.passkeyRPID()),
		"authenticator_selection": map[string]any{
			// required, not preferred (oz dec 20 2026):
			// discoverable/synced is the whole point; a
			// non-discoverable credential cannot sync or be
			// found cross-device.
			"resident_key":         "required",
			"require_resident_key": true,
			"user_verification":    "required",
		},
	})
}

func (s *Server) handlePasskeyEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.passkeyReady(w) {
		return
	}
	var body struct {
		attestation
		Passcode string `json:"passcode"`
		// Transports from cred.response.getTransports(), preserved
		// into the registry and back out in descriptors.
		Transports []string `json:"transports"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	if dec.Decode(&body) != nil || body.CredentialID == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "bad enrollment body"})
		return
	}
	user, ok := s.enrollGate(r, body.Passcode)
	if !ok {
		unauthorized(w)
		return
	}
	challenge, err := challengeFromClientData(body.ClientDataJSON)
	if err != nil || !s.passkeys.burnChallenge(challenge, "create", user) {
		unauthorized(w)
		return
	}
	credID, key, signCount, err := verifyAttestation(body.attestation,
		challenge, s.passkeyRPID(), s.passkeyOrigins())
	if err != nil {
		if s.opts.Logf != nil {
			s.opts.Logf("api: passkey attestation refused for %s: %v", user, err)
		}
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	credIDB64 := b64urlEncode(credID)
	p := s.passkeys
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.loadLocked(); err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	now := s.opts.Now().UTC().Format(time.RFC3339)
	for _, c := range p.creds {
		if c.CredentialID == credIDB64 {
			if c.User != user {
				writeJSON(w, 409, map[string]any{"ok": false,
					"error": "credential already enrolled to another user"})
				return
			}
			// same user re-enrolling the same credential:
			// refresh key + counter + rp/transports in place.
			c.Key, c.SignCount = key, signCount
			c.RPID = s.passkeyRPID()
			c.Transports = normalizeTransports(body.Transports)
			if err := p.saveLocked(); err != nil {
				s.passkeyStoreError(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true,
				"credential_id": credIDB64, "user": user})
			return
		}
	}
	if len(p.creds) >= passkeyMaxCreds {
		writeJSON(w, 409, map[string]any{"ok": false,
			"error": "passkey registry full"})
		return
	}
	p.creds = append(p.creds, &passkeyCredential{
		CredentialID: credIDB64, User: user, Key: key,
		SignCount: signCount, CreatedAt: now,
		RPID: s.passkeyRPID(), Transports: normalizeTransports(body.Transports),
	})
	if err := p.saveLocked(); err != nil {
		p.creds = p.creds[:len(p.creds)-1]
		s.passkeyStoreError(w, err)
		return
	}
	if s.opts.Logf != nil {
		s.opts.Logf("api: passkey enrolled for %s (alg %d)", user, key.Alg)
	}
	writeJSON(w, 200, map[string]any{"ok": true,
		"credential_id": credIDB64, "user": user})
}

func (s *Server) passkeyStoreError(w http.ResponseWriter, err error) {
	if s.opts.Logf != nil {
		s.opts.Logf("api: passkey store: %v", err)
	}
	writeJSON(w, 500, map[string]any{"ok": false,
		"error": "passkey registry unavailable"})
}

// handlePasskeyStatus reports the session user's enrolled count
// for the settings ui. session-gated like enrollment (machine/mcp/
// user tokens are not a person checking their keys); count is the
// caller's own credentials only.
func (s *Server) handlePasskeyStatus(w http.ResponseWriter, r *http.Request) {
	if !s.passkeyReady(w) {
		return
	}
	user, kind := s.authedIdentity(r)
	if kind != authSession || user == "" {
		unauthorized(w)
		return
	}
	p := s.passkeys
	p.mu.Lock()
	err := p.loadLocked()
	count, legacy := 0, 0
	if err == nil {
		for _, c := range p.creds {
			if c.User == user {
				count++
				if credRPID(c) != s.passkeyRPID() {
					legacy++
				}
			}
		}
	}
	p.mu.Unlock()
	if err != nil {
		s.passkeyStoreError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "count": count, "legacy_count": legacy,
		"user": user, "rp_id": s.passkeyRPID(),
	})
}

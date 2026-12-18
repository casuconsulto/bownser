package apiserver

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// software authenticator: generated keys signing real
// webauthn-shaped assertions/attestations (adapted from
// local-agent/webauthn_test.go), driven through the real http
// handlers so the whole ceremony — options, challenge burn,
// enroll gate, registry persistence, session minting — is what
// gets tested, not the verifier's assumptions.

func cborEncode(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	var writeHead func(major byte, n uint64)
	writeHead = func(major byte, n uint64) {
		switch {
		case n < 24:
			buf.WriteByte(major<<5 | byte(n))
		case n < 256:
			buf.WriteByte(major<<5 | 24)
			buf.WriteByte(byte(n))
		case n < 65536:
			buf.WriteByte(major<<5 | 25)
			var b [2]byte
			binary.BigEndian.PutUint16(b[:], uint16(n))
			buf.Write(b[:])
		default:
			buf.WriteByte(major<<5 | 26)
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], uint32(n))
			buf.Write(b[:])
		}
	}
	var enc func(v any)
	enc = func(v any) {
		switch x := v.(type) {
		case int:
			enc(int64(x))
		case int64:
			if x >= 0 {
				writeHead(0, uint64(x))
			} else {
				writeHead(1, uint64(-1-x))
			}
		case []byte:
			writeHead(2, uint64(len(x)))
			buf.Write(x)
		case string:
			writeHead(3, uint64(len(x)))
			buf.WriteString(x)
		case []any:
			writeHead(4, uint64(len(x)))
			for _, e := range x {
				enc(e)
			}
		case map[any]any:
			writeHead(5, uint64(len(x)))
			keys := make([]any, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				return string(cborEncode(t, keys[i])) < string(cborEncode(t, keys[j]))
			})
			for _, k := range keys {
				enc(k)
				enc(x[k])
			}
		case bool:
			if x {
				buf.WriteByte(0xf5)
			} else {
				buf.WriteByte(0xf4)
			}
		default:
			t.Fatalf("cborEncode: unsupported %T", v)
		}
	}
	enc(v)
	return buf.Bytes()
}

type testAuthenticator struct {
	credID    []byte
	alg       int64
	signer    crypto.Signer
	coseCBOR  map[any]any
	signCount uint32
}

func newTestAuthenticator(t *testing.T, alg int64) *testAuthenticator {
	t.Helper()
	a := &testAuthenticator{alg: alg, signCount: 1}
	a.credID = make([]byte, 32)
	if _, err := rand.Read(a.credID); err != nil {
		t.Fatal(err)
	}
	switch alg {
	case coseAlgES256:
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		a.signer = priv
		x := make([]byte, 32)
		y := make([]byte, 32)
		priv.PublicKey.X.FillBytes(x)
		priv.PublicKey.Y.FillBytes(y)
		a.coseCBOR = map[any]any{int64(1): int64(2), int64(3): alg, int64(-1): int64(1), int64(-2): x, int64(-3): y}
	case coseAlgEdDSA:
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		a.signer = priv
		a.coseCBOR = map[any]any{int64(1): int64(1), int64(3): alg, int64(-1): int64(6), int64(-2): []byte(pub)}
	case coseAlgRS256:
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		a.signer = priv
		a.coseCBOR = map[any]any{int64(1): int64(3), int64(3): alg, int64(-1): priv.PublicKey.N.Bytes(), int64(-2): []byte{0x01, 0x00, 0x01}}
	default:
		t.Fatalf("test authenticator alg %d", alg)
	}
	return a
}

func (a *testAuthenticator) sign(t *testing.T, msg []byte) []byte {
	t.Helper()
	switch a.alg {
	case coseAlgES256:
		digest := sha256.Sum256(msg)
		sig, err := ecdsa.SignASN1(rand.Reader, a.signer.(*ecdsa.PrivateKey), digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	case coseAlgEdDSA:
		return ed25519.Sign(a.signer.(ed25519.PrivateKey), msg)
	case coseAlgRS256:
		digest := sha256.Sum256(msg)
		sig, err := rsa.SignPKCS1v15(rand.Reader, a.signer.(*rsa.PrivateKey), crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	t.Fatal("unreachable")
	return nil
}

func clientDataJSON(t *testing.T, typ string, challenge []byte, origin string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"type": typ, "challenge": b64urlEncode(challenge),
		"origin": origin, "crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (a *testAuthenticator) authData(t *testing.T, flags byte, attested bool, rpID string) []byte {
	t.Helper()
	rpHash := sha256.Sum256([]byte(rpID))
	out := append([]byte{}, rpHash[:]...)
	out = append(out, flags)
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], a.signCount)
	out = append(out, count[:]...)
	if attested {
		out = append(out, make([]byte, 16)...) // aaguid
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(a.credID)))
		out = append(out, l[:]...)
		out = append(out, a.credID...)
		out = append(out, cborEncode(t, a.coseCBOR)...)
	}
	return out
}

func (a *testAuthenticator) assertionCustom(t *testing.T, challenge []byte, origin string, flags byte, rpID string) assertion {
	t.Helper()
	a.signCount++
	authData := a.authData(t, flags, false, rpID)
	cd := clientDataJSON(t, "webauthn.get", challenge, origin)
	cdHash := sha256.Sum256(cd)
	sig := a.sign(t, append(append([]byte{}, authData...), cdHash[:]...))
	return assertion{
		CredentialID:      b64urlEncode(a.credID),
		AuthenticatorData: b64urlEncode(authData),
		ClientDataJSON:    b64urlEncode(cd),
		Signature:         b64urlEncode(sig),
	}
}

func (a *testAuthenticator) assertion(t *testing.T, challenge []byte) assertion {
	t.Helper()
	return a.assertionCustom(t, challenge, defaultPasskeyOrigin, flagUP|flagUV, defaultPasskeyRPID)
}

func (a *testAuthenticator) attestation(t *testing.T, challenge []byte, format string) attestation {
	t.Helper()
	authData := a.authData(t, flagUP|flagUV|flagAT, true, defaultPasskeyRPID)
	cd := clientDataJSON(t, "webauthn.create", challenge, defaultPasskeyOrigin)
	cdHash := sha256.Sum256(cd)
	attStmt := map[any]any{}
	switch format {
	case "none":
	case "packed":
		sig := a.sign(t, append(append([]byte{}, authData...), cdHash[:]...))
		attStmt = map[any]any{"alg": a.alg, "sig": sig}
	case "packed-x5c":
		sig := a.sign(t, append(append([]byte{}, authData...), cdHash[:]...))
		attStmt = map[any]any{"alg": a.alg, "sig": sig, "x5c": []any{[]byte{1, 2, 3}}}
		format = "packed"
	default:
		attStmt = map[any]any{"sig": []byte{1}}
	}
	obj := cborEncode(t, map[any]any{"fmt": format, "attStmt": attStmt, "authData": authData})
	return attestation{
		CredentialID:      b64urlEncode(a.credID),
		AttestationObject: b64urlEncode(obj),
		ClientDataJSON:    b64urlEncode(cd),
	}
}

// --- http helpers -------------------------------------------------

func passkeyServer(t *testing.T) (base, registry string) {
	t.Helper()
	registry = filepath.Join(t.TempDir(), "passkeys.json")
	srv := testServer(t, func(o *Options) {
		o.PasskeyFile = registry
		o.AuthLimitPerMinute = 1000 // ceremony tests make many auth calls
	})
	return srv.URL, registry
}

func postPasskeyJSON(t *testing.T, url string, bearer string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", url, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var data map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&data)
	return resp.StatusCode, data
}

func enroll(t *testing.T, base string, a *testAuthenticator, format string) {
	t.Helper()
	code, opts := postPasskeyJSON(t, base+"/auth/passkey/enroll/options", "",
		map[string]any{"passcode": "correct horse"})
	if code != 200 {
		t.Fatalf("enroll options: %d %v", code, opts)
	}
	if opts["rp_id"] != defaultPasskeyRPID {
		t.Fatalf("enroll rp_id %v", opts["rp_id"])
	}
	challenge, err := b64urlDecode(opts["challenge"].(string))
	if err != nil {
		t.Fatal(err)
	}
	att := a.attestation(t, challenge, format)
	code, body := postPasskeyJSON(t, base+"/auth/passkey/enroll", "", map[string]any{
		"credential_id":      att.CredentialID,
		"attestation_object": att.AttestationObject,
		"client_data_json":   att.ClientDataJSON,
		"passcode":           "correct horse",
	})
	if code != 200 || body["ok"] != true || body["user"] != "oz" {
		t.Fatalf("enroll: %d %v", code, body)
	}
}

func loginOptions(t *testing.T, base string) (challenge []byte, body map[string]any) {
	t.Helper()
	code, body := postPasskeyJSON(t, base+"/auth/passkey/options", "", map[string]any{})
	if code != 200 {
		t.Fatalf("login options: %d %v", code, body)
	}
	if body["rp_id"] != defaultPasskeyRPID {
		t.Fatalf("rp_id %v, want %s", body["rp_id"], defaultPasskeyRPID)
	}
	challenge, err := b64urlDecode(body["challenge"].(string))
	if err != nil || len(challenge) != 32 {
		t.Fatalf("challenge %v err %v", body["challenge"], err)
	}
	return challenge, body
}

func TestPasskeyEnrollAndLoginAllAlgs(t *testing.T) {
	for _, alg := range []int64{coseAlgES256, coseAlgEdDSA, coseAlgRS256} {
		base, registry := passkeyServer(t)
		a := newTestAuthenticator(t, alg)
		format := "none"
		if alg == coseAlgEdDSA {
			format = "packed" // packed self-attestation path
		}
		enroll(t, base, a, format)

		// registry persisted at 0600
		info, err := os.Stat(registry)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("registry perms %o, want 600", info.Mode().Perm())
		}

		challenge, opts := loginOptions(t, base)
		allow, _ := opts["allow_credentials"].([]any)
		if len(allow) != 1 {
			t.Fatalf("allow_credentials %v", opts["allow_credentials"])
		}
		assert := a.assertion(t, challenge)
		code, body := postPasskeyJSON(t, base+"/auth/passkey", "", assert)
		if code != 200 || body["ok"] != true {
			t.Fatalf("alg %d login: %d %v", alg, code, body)
		}
		token, _ := body["token"].(string)
		if token == "" || body["exp"] == nil {
			t.Fatalf("login body missing token/exp: %v", body)
		}
		// the minted session is the passcode session: same token
		// shape, authed endpoints accept it as oz.
		if r := get(t, base+"/status", token); r.StatusCode != 200 {
			t.Fatalf("alg %d status with passkey session: %d", alg, r.StatusCode)
		}
		// challenge is single-use: replaying the same assertion
		// (same challenge) refuses.
		if code, _ := postPasskeyJSON(t, base+"/auth/passkey", "", assert); code != 401 {
			t.Fatalf("alg %d replay: %d, want 401", alg, code)
		}
	}
}

func TestPasskeyLoginRefusals(t *testing.T) {
	base, _ := passkeyServer(t)
	a := newTestAuthenticator(t, coseAlgES256)
	enroll(t, base, a, "none")

	cases := []struct {
		name string
		make func(challenge []byte) assertion
	}{
		{"wrong origin", func(c []byte) assertion {
			return a.assertionCustom(t, c, "https://evil.casuconsulto.click", flagUP|flagUV, defaultPasskeyRPID)
		}},
		{"api host origin", func(c []byte) assertion {
			return a.assertionCustom(t, c, "https://api.casuconsulto.click", flagUP|flagUV, defaultPasskeyRPID)
		}},
		{"no UV", func(c []byte) assertion {
			return a.assertionCustom(t, c, defaultPasskeyOrigin, flagUP, defaultPasskeyRPID)
		}},
		{"no UP", func(c []byte) assertion {
			return a.assertionCustom(t, c, defaultPasskeyOrigin, flagUV, defaultPasskeyRPID)
		}},
		{"wrong rp id hash", func(c []byte) assertion {
			return a.assertionCustom(t, c, defaultPasskeyOrigin, flagUP|flagUV, "casuconsulto.click")
		}},
		{"unknown credential", func(c []byte) assertion {
			other := newTestAuthenticator(t, coseAlgES256)
			return other.assertion(t, c)
		}},
		{"tampered signature", func(c []byte) assertion {
			assert := a.assertion(t, c)
			sig, _ := b64urlDecode(assert.Signature)
			sig[0] ^= 0xff
			assert.Signature = b64urlEncode(sig)
			return assert
		}},
	}
	for _, tc := range cases {
		challenge, _ := loginOptions(t, base)
		if code, _ := postPasskeyJSON(t, base+"/auth/passkey", "", tc.make(challenge)); code != 401 {
			t.Fatalf("%s: %d, want 401", tc.name, code)
		}
	}
	// assertion over a challenge the server never issued
	never := make([]byte, 32)
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey", "", a.assertion(t, never)); code != 401 {
		t.Fatalf("unissued challenge: %d, want 401", code)
	}
}

func TestPasskeySignCountCloneRefusal(t *testing.T) {
	base, _ := passkeyServer(t)
	a := newTestAuthenticator(t, coseAlgES256)
	enroll(t, base, a, "none")
	challenge, _ := loginOptions(t, base)
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey", "", a.assertion(t, challenge)); code != 200 {
		t.Fatalf("first login: %d", code)
	}
	// a clone replaying with a stale counter refuses even with a
	// fresh challenge and a valid signature.
	a.signCount = 1
	challenge, _ = loginOptions(t, base)
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey", "", a.assertion(t, challenge)); code != 401 {
		t.Fatalf("stale signCount: %d, want 401", code)
	}
}

func TestPasskeyEnrollGate(t *testing.T) {
	base, _ := passkeyServer(t)
	a := newTestAuthenticator(t, coseAlgES256)

	// no gate material at all
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey/enroll/options", "", map[string]any{}); code != 401 {
		t.Fatalf("ungated enroll options: %d, want 401", code)
	}
	// wrong passcode
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey/enroll/options", "",
		map[string]any{"passcode": "wrong"}); code != 401 {
		t.Fatalf("wrong-passcode enroll options: %d, want 401", code)
	}
	// machine token cannot enroll
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey/enroll/options", "machine-token-123",
		map[string]any{}); code != 401 {
		t.Fatalf("machine-token enroll options: %d, want 401", code)
	}
	// live passcode session can
	token := authToken(t, base)
	code, opts := postPasskeyJSON(t, base+"/auth/passkey/enroll/options", token, map[string]any{})
	if code != 200 {
		t.Fatalf("session enroll options: %d %v", code, opts)
	}
	challenge, _ := b64urlDecode(opts["challenge"].(string))
	att := a.attestation(t, challenge, "none")
	code, body := postPasskeyJSON(t, base+"/auth/passkey/enroll", token, map[string]any{
		"credential_id":      att.CredentialID,
		"attestation_object": att.AttestationObject,
		"client_data_json":   att.ClientDataJSON,
	})
	if code != 200 || body["ok"] != true {
		t.Fatalf("session enroll: %d %v", code, body)
	}
	// packed with x5c refuses by name
	b := newTestAuthenticator(t, coseAlgES256)
	code, opts = postPasskeyJSON(t, base+"/auth/passkey/enroll/options", token, map[string]any{})
	if code != 200 {
		t.Fatalf("enroll options 2: %d", code)
	}
	challenge, _ = b64urlDecode(opts["challenge"].(string))
	att = b.attestation(t, challenge, "packed-x5c")
	code, body = postPasskeyJSON(t, base+"/auth/passkey/enroll", token, map[string]any{
		"credential_id":      att.CredentialID,
		"attestation_object": att.AttestationObject,
		"client_data_json":   att.ClientDataJSON,
	})
	if code != 400 {
		t.Fatalf("packed-x5c enroll: %d %v, want 400", code, body)
	}
}

func TestPasskeyNotConfigured(t *testing.T) {
	srv := testServer(t, nil) // no PasskeyFile
	if code, _ := postPasskeyJSON(t, srv.URL+"/auth/passkey/options", "", map[string]any{}); code != 503 {
		t.Fatalf("options unconfigured: %d, want 503", code)
	}
	// passcode path untouched
	_ = authToken(t, srv.URL)
}

func TestPasskeyRegistryLoosePermsRefused(t *testing.T) {
	base, registry := passkeyServer(t)
	if err := os.WriteFile(registry, []byte(`{"version":1,"credentials":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := postPasskeyJSON(t, base+"/auth/passkey/options", "", map[string]any{}); code != 500 {
		t.Fatalf("loose-perms registry: %d, want 500", code)
	}
}

func TestPasskeyStatus(t *testing.T) {
	base, _ := passkeyServer(t)
	get := func(bearer string) (int, map[string]any) {
		req, _ := http.NewRequest("GET", base+"/auth/passkey/status", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var data map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&data)
		return resp.StatusCode, data
	}
	if code, _ := get(""); code != 401 {
		t.Fatalf("unauthed status: %d, want 401", code)
	}
	if code, _ := get("machine-token-123"); code != 401 {
		t.Fatalf("machine status: %d, want 401", code)
	}
	token := authToken(t, base)
	code, body := get(token)
	if code != 200 || body["count"] != float64(0) || body["rp_id"] != defaultPasskeyRPID {
		t.Fatalf("status empty: %d %v", code, body)
	}
	enroll(t, base, newTestAuthenticator(t, coseAlgES256), "none")
	code, body = get(token)
	if code != 200 || body["count"] != float64(1) || body["user"] != "oz" {
		t.Fatalf("status enrolled: %d %v", code, body)
	}
}

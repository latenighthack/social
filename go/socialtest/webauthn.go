package socialtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
)

// Authenticator is a software WebAuthn platform authenticator (P-256 / ES256) for driving
// passkey flows end to end. It answers the options JSON a relying party sends (the inner
// `publicKey` object) with RegistrationResponseJSON / AuthenticationResponseJSON as a browser or
// native credential manager would serialize them. Every knob a negative test needs (origin, RP ID,
// UV, counter, backup flags, PRF output, attestation format) is an explicit option.
type Authenticator struct {
	// RPID is the RP ID hashed into authenticator data; Origin goes into clientDataJSON.
	RPID, Origin string
	// BackupEligible / BackupState are the BE and BS flags for new credentials (a synced passkey
	// has both set). Each credential keeps its own copy afterwards.
	BackupEligible, BackupState bool
	// ZeroCounter makes new credentials always report sign count 0 (typical of synced passkeys).
	ZeroCounter bool

	mu    sync.Mutex
	creds []*SoftCredential
}

// SoftCredential is one credential held by an Authenticator.
type SoftCredential struct {
	ID, UserHandle              []byte
	Key                         *ecdsa.PrivateKey
	SignCount                   uint32
	ZeroCounter                 bool
	BackupEligible, BackupState bool
}

// NewAuthenticator returns an authenticator for rpID answering from origin.
func NewAuthenticator(rpID, origin string) *Authenticator {
	return &Authenticator{RPID: rpID, Origin: origin}
}

// CreateOptions adjusts one registration.
type CreateOptions struct {
	// Origin / RPID override the authenticator's values for this ceremony only.
	Origin, RPID string
	// NoUV clears the user-verified flag; NoUP clears user-present.
	NoUV, NoUP bool
	// Attestation is "none" (default) or "packed" (self attestation).
	Attestation string
	// PRFEnabled adds clientExtensionResults.prf.enabled = true (allowed).
	PRFEnabled bool
	// PRFResults adds clientExtensionResults.prf.results.first (a leaked PRF output).
	PRFResults bool
	// Challenge replaces the RP's challenge (replay/forgery tests).
	Challenge []byte
	// Reuse re-registers an existing credential (same id and key) instead of creating one.
	Reuse *SoftCredential
}

// GetOptions adjusts one assertion.
type GetOptions struct {
	Origin, RPID string
	NoUV, NoUP   bool
	PRFResults   bool
	// SignCount, when non-nil, is reported instead of the credential's next counter.
	SignCount *uint32
	// FlipBackupEligible inverts the BE flag in this assertion.
	FlipBackupEligible bool
	// UserHandle, when non-nil, replaces the credential's user handle.
	UserHandle []byte
	// OmitUserHandle sends no userHandle.
	OmitUserHandle bool
}

type creationOptions struct {
	Challenge string `json:"challenge"`
	RP        struct {
		ID string `json:"id"`
	} `json:"rp"`
	User struct {
		ID string `json:"id"`
	} `json:"user"`
}

type requestOptions struct {
	Challenge        string `json:"challenge"`
	RPID             string `json:"rpId"`
	AllowCredentials []struct {
		ID string `json:"id"`
	} `json:"allowCredentials"`
}

func decodeB64(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// Credentials returns the credentials created so far.
func (a *Authenticator) Credentials() []*SoftCredential {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*SoftCredential(nil), a.creds...)
}

// Create answers a PublicKeyCredentialCreationOptionsJSON and stores the new credential.
func (a *Authenticator) Create(optionsJSON string, o CreateOptions) (string, *SoftCredential, error) {
	var opts creationOptions
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		return "", nil, err
	}
	challenge, err := decodeB64(opts.Challenge)
	if err != nil {
		return "", nil, fmt.Errorf("challenge: %w", err)
	}
	if o.Challenge != nil {
		challenge = o.Challenge
	}
	userHandle, err := decodeB64(opts.User.ID)
	if err != nil {
		return "", nil, fmt.Errorf("user id: %w", err)
	}
	cred := o.Reuse
	if cred == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return "", nil, err
		}
		cred = &SoftCredential{ID: randBytes(32), UserHandle: userHandle, Key: key, ZeroCounter: a.ZeroCounter,
			BackupEligible: a.BackupEligible, BackupState: a.BackupState}
		if !cred.ZeroCounter {
			cred.SignCount = 1
		}
	}
	key := cred.Key
	clientData := clientDataJSON("webauthn.create", challenge, pick(o.Origin, a.Origin))
	cose, err := webauthncbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: pad32(key.X.Bytes()), -3: pad32(key.Y.Bytes())})
	if err != nil {
		return "", nil, err
	}
	att := make([]byte, 0, 16+2+len(cred.ID)+len(cose))
	att = append(att, make([]byte, 16)...) // zero AAGUID
	att = binary.BigEndian.AppendUint16(att, uint16(len(cred.ID)))
	att = append(att, cred.ID...)
	att = append(att, cose...)
	flags := flagsFor(!o.NoUP, !o.NoUV, cred.BackupEligible, cred.BackupState) | 0x40
	authData := authenticatorData(pick(o.RPID, pick(opts.RP.ID, a.RPID)), flags, cred.SignCount, att)
	attStmt := map[string]any{}
	format := "none"
	if o.Attestation == "packed" {
		format = "packed"
		cdh := sha256.Sum256(clientData)
		sig, err := signES256(key, append(append([]byte{}, authData...), cdh[:]...))
		if err != nil {
			return "", nil, err
		}
		attStmt = map[string]any{"alg": -7, "sig": sig}
	}
	attObj, err := webauthncbor.Marshal(map[string]any{"fmt": format, "attStmt": attStmt, "authData": authData})
	if err != nil {
		return "", nil, err
	}
	resp := map[string]any{
		"id": b64(cred.ID), "rawId": b64(cred.ID), "type": "public-key", "authenticatorAttachment": "platform",
		"response": map[string]any{
			"clientDataJSON": b64(clientData), "attestationObject": b64(attObj), "transports": []string{"internal", "hybrid"},
		},
		"clientExtensionResults": extensionResults(o.PRFEnabled, o.PRFResults),
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return "", nil, err
	}
	if o.Reuse == nil {
		a.mu.Lock()
		a.creds = append(a.creds, cred)
		a.mu.Unlock()
	}
	return string(out), cred, nil
}

// Get answers a PublicKeyCredentialRequestOptionsJSON with cred. If the options carry
// allowCredentials that exclude cred, Get fails like a real authenticator would.
func (a *Authenticator) Get(optionsJSON string, cred *SoftCredential, o GetOptions) (string, error) {
	var opts requestOptions
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		return "", err
	}
	challenge, err := decodeB64(opts.Challenge)
	if err != nil {
		return "", fmt.Errorf("challenge: %w", err)
	}
	if len(opts.AllowCredentials) > 0 && cred != nil {
		allowed := false
		for _, c := range opts.AllowCredentials {
			if id, err := decodeB64(c.ID); err == nil && string(id) == string(cred.ID) {
				allowed = true
			}
		}
		if !allowed {
			return "", errors.New("socialtest: credential not in allowCredentials")
		}
	}
	return a.sign(challenge, pick(opts.RPID, a.RPID), cred, o)
}

// GetIgnoringAllowList answers without honouring allowCredentials (a misbehaving client).
func (a *Authenticator) GetIgnoringAllowList(optionsJSON string, cred *SoftCredential, o GetOptions) (string, error) {
	var opts requestOptions
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		return "", err
	}
	challenge, err := decodeB64(opts.Challenge)
	if err != nil {
		return "", err
	}
	return a.sign(challenge, pick(opts.RPID, a.RPID), cred, o)
}

func (a *Authenticator) sign(challenge []byte, rpID string, cred *SoftCredential, o GetOptions) (string, error) {
	if cred == nil {
		return "", errors.New("socialtest: no credential")
	}
	a.mu.Lock()
	if !cred.ZeroCounter {
		cred.SignCount++
	}
	count := cred.SignCount
	a.mu.Unlock()
	if o.SignCount != nil {
		count = *o.SignCount
	}
	be := cred.BackupEligible != o.FlipBackupEligible
	clientData := clientDataJSON("webauthn.get", challenge, pick(o.Origin, a.Origin))
	authData := authenticatorData(pick(o.RPID, rpID), flagsFor(!o.NoUP, !o.NoUV, be, cred.BackupState && be), count, nil)
	cdh := sha256.Sum256(clientData)
	sig, err := signES256(cred.Key, append(append([]byte{}, authData...), cdh[:]...))
	if err != nil {
		return "", err
	}
	r := map[string]any{"clientDataJSON": b64(clientData), "authenticatorData": b64(authData), "signature": b64(sig)}
	switch {
	case o.OmitUserHandle:
	case o.UserHandle != nil:
		r["userHandle"] = b64(o.UserHandle)
	default:
		r["userHandle"] = b64(cred.UserHandle)
	}
	out, err := json.Marshal(map[string]any{
		"id": b64(cred.ID), "rawId": b64(cred.ID), "type": "public-key", "authenticatorAttachment": "platform",
		"response": r, "clientExtensionResults": extensionResults(false, o.PRFResults),
	})
	return string(out), err
}

func extensionResults(enabled, results bool) map[string]any {
	ext := map[string]any{}
	switch {
	case results:
		ext["prf"] = map[string]any{"enabled": true, "results": map[string]any{"first": b64(randBytes(32))}}
	case enabled:
		ext["prf"] = map[string]any{"enabled": true}
	}
	return ext
}

func clientDataJSON(typ string, challenge []byte, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": b64(challenge), "origin": origin, "crossOrigin": false})
	return b
}

func flagsFor(up, uv, be, bs bool) byte {
	var f byte
	if up {
		f |= 0x01
	}
	if uv {
		f |= 0x04
	}
	if be {
		f |= 0x08
	}
	if bs {
		f |= 0x10
	}
	return f
}

func authenticatorData(rpID string, flags byte, count uint32, attested []byte) []byte {
	h := sha256.Sum256([]byte(rpID))
	out := append([]byte{}, h[:]...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, count)
	return append(out, attested...)
}

func signES256(key *ecdsa.PrivateKey, msg []byte) ([]byte, error) {
	d := sha256.Sum256(msg)
	return ecdsa.SignASN1(rand.Reader, key, d[:])
}

func pad32(b []byte) []byte {
	out := make([]byte, 32)
	copy(out[32-len(b):], b)
	return out
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

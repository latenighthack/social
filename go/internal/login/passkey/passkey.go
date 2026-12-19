// Package passkey wraps github.com/go-webauthn/webauthn for login.v2 (docs/go/login-v2.md §5.5):
// registration and assertion ceremonies with user verification required, the PRF-secrecy
// pre-check, and the counter and backup-flag rules.
//
// Ceremony expiry is enforced by the caller on the host clock, so go-webauthn's own wall-clock
// session expiry is disabled. Errors from go-webauthn may embed client data; callers must log only
// the error type, never the message.
package passkey

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

var (
	// ErrPRFPresent means credential_json carried PRF output (or any PRF member but `enabled`).
	ErrPRFPresent = errors.New("passkey: PRF output present")
	// ErrMalformed means credential_json is not a JSON object.
	ErrMalformed = errors.New("passkey: malformed credential json")
	// ErrUnauthorized means WebAuthn verification failed.
	ErrUnauthorized = errors.New("passkey: verification failed")
)

// Config is the relying party.
type Config struct {
	RPID          string
	RPDisplayName string
	// Origins allowed in clientDataJSON: https web origins, https://<rp id> for iOS associated
	// domains, and android:apk-key-hash:<b64url sha256> for Android.
	Origins []string
}

// PRFInputDomain names the fixed WebAuthn PRF input. Every credential is evaluated on PRFInput
// (prf.eval.first), so a discoverable assertion can unlock in one prompt; the wrapper AAD and KDF
// info still bind the account, credential and method.
const PRFInputDomain = "social/login/v2/passkey-prf/v1"

// PRFInput is SHA-256(PRFInputDomain), the PRF input for every credential. Not secret.
var PRFInput = func() []byte { s := sha256.Sum256([]byte(PRFInputDomain)); return s[:] }()

// RP runs ceremonies for one relying party.
type RP struct{ wa *webauthn.WebAuthn }

// New validates cfg.
func New(cfg Config) (*RP, error) {
	if cfg.RPID == "" {
		return nil, errors.New("passkey: RP ID is required")
	}
	if err := protocol.ValidateRPID(cfg.RPID); err != nil {
		return nil, fmt.Errorf("passkey: invalid RP ID: %w", err)
	}
	if len(cfg.Origins) == 0 {
		return nil, errors.New("passkey: at least one allowed origin is required")
	}
	name := cfg.RPDisplayName
	if name == "" {
		name = cfg.RPID
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPID:                  cfg.RPID,
		RPDisplayName:         name,
		RPOrigins:             slices.Clone(cfg.Origins),
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
		// The client adds prf.eval itself (the server never asks for PRF), so the `prf.enabled`
		// output is unsolicited from go-webauthn's point of view. PRF results are rejected earlier
		// by CheckNoPRF.
		ExtensionsUnsolicitedOutputPolicy: protocol.UnsolicitedOutputPolicyIgnore,
	})
	if err != nil {
		return nil, fmt.Errorf("passkey: %w", err)
	}
	return &RP{wa: wa}, nil
}

// CheckNoPRF parses credential_json generically and rejects any PRF output before go-webauthn
// sees it: clientExtensionResults.prf may hold only `enabled`. hmacGetSecret (the CTAP2 secret
// behind PRF) is rejected too. Key matching is case-insensitive because encoding/json, which
// go-webauthn uses, matches struct fields case-insensitively.
func CheckNoPRF(credJSON []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(credJSON, &top); err != nil || top == nil {
		return ErrMalformed
	}
	for k, v := range top {
		if !strings.EqualFold(k, "clientExtensionResults") {
			continue
		}
		if isNull(v) {
			continue
		}
		var ext map[string]json.RawMessage
		if err := json.Unmarshal(v, &ext); err != nil {
			return ErrMalformed
		}
		for name, out := range ext {
			if strings.EqualFold(name, "hmacGetSecret") {
				return ErrPRFPresent
			}
			if !strings.EqualFold(name, "prf") || isNull(out) {
				continue
			}
			var prf map[string]json.RawMessage
			if err := json.Unmarshal(out, &prf); err != nil {
				return ErrPRFPresent
			}
			for member := range prf {
				if !strings.EqualFold(member, "enabled") {
					return ErrPRFPresent
				}
			}
		}
	}
	return nil
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

type user struct {
	id    []byte
	name  string
	creds []webauthn.Credential
}

func (u *user) WebAuthnID() []byte                         { return u.id }
func (u *user) WebAuthnName() string                       { return u.name }
func (u *user) WebAuthnDisplayName() string                { return u.name }
func (u *user) WebAuthnCredentials() []webauthn.Credential { return u.creds }

// BeginRegistration starts a registration for a fresh user handle. It returns the inner
// `publicKey` options as JSON and the session to store.
func (rp *RP) BeginRegistration(userHandle []byte, displayName string) (options, session []byte, err error) {
	creation, sd, err := rp.wa.BeginRegistration(&user{id: userHandle, name: displayName},
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		}),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
	)
	if err != nil {
		return nil, nil, err
	}
	if options, err = json.Marshal(creation.Response); err != nil {
		return nil, nil, err
	}
	if session, err = json.Marshal(sd); err != nil {
		return nil, nil, err
	}
	return options, session, nil
}

// Registered is the public data of a verified new credential.
type Registered struct {
	CredentialID, PublicKey, AAGUID []byte
	AttestationType                 string
	SignCount                       uint32
	BackupEligible, BackupState     bool
	Transports                      []string
}

// FinishRegistration verifies an attestation (challenge, origin, RP ID hash, UP, UV, attestation
// statement). Any failure is ErrUnauthorized.
func (rp *RP) FinishRegistration(session, userHandle, credJSON []byte) (*Registered, error) {
	var sd webauthn.SessionData
	if err := json.Unmarshal(session, &sd); err != nil {
		return nil, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(credJSON)
	if err != nil {
		return nil, fmt.Errorf("%w (%T)", ErrUnauthorized, err)
	}
	cred, err := rp.wa.CreateCredential(&user{id: userHandle}, sd, parsed)
	if err != nil {
		return nil, fmt.Errorf("%w (%T)", ErrUnauthorized, err)
	}
	r := &Registered{
		CredentialID:    cred.ID,
		PublicKey:       cred.PublicKey,
		AAGUID:          cred.Authenticator.AAGUID,
		AttestationType: cred.AttestationType,
		SignCount:       cred.Authenticator.SignCount,
		BackupEligible:  cred.Flags.BackupEligible,
		BackupState:     cred.Flags.BackupState,
	}
	for _, t := range cred.Transport {
		r.Transports = append(r.Transports, string(t))
	}
	return r, nil
}

// BeginAssertion starts a discoverable assertion, restricted to allow when non-empty.
func (rp *RP) BeginAssertion(allow [][]byte) (options, session []byte, err error) {
	opts := []webauthn.LoginOption{webauthn.WithUserVerification(protocol.VerificationRequired)}
	if len(allow) > 0 {
		descs := make([]protocol.CredentialDescriptor, 0, len(allow))
		for _, id := range allow {
			descs = append(descs, protocol.CredentialDescriptor{Type: protocol.PublicKeyCredentialType, CredentialID: id})
		}
		opts = append(opts, webauthn.WithAllowedCredentials(descs))
	}
	assertion, sd, err := rp.wa.BeginDiscoverableLogin(opts...)
	if err != nil {
		return nil, nil, err
	}
	if options, err = json.Marshal(assertion.Response); err != nil {
		return nil, nil, err
	}
	if session, err = json.Marshal(sd); err != nil {
		return nil, nil, err
	}
	return options, session, nil
}

// Assertion is a parsed, not yet verified, assertion response.
type Assertion struct {
	parsed *protocol.ParsedCredentialAssertionData
}

// CredentialID is the asserted credential's raw id.
func (a *Assertion) CredentialID() []byte { return a.parsed.RawID }

// UserHandle is the response's userHandle.
func (a *Assertion) UserHandle() []byte { return a.parsed.Response.UserHandle }

// ParseAssertion parses an AuthenticationResponseJSON. Any failure is ErrUnauthorized.
func ParseAssertion(credJSON []byte) (*Assertion, error) {
	p, err := protocol.ParseCredentialRequestResponseBytes(credJSON)
	if err != nil {
		return nil, fmt.Errorf("%w (%T)", ErrUnauthorized, err)
	}
	return &Assertion{parsed: p}, nil
}

// Stored is the persisted public credential the assertion is checked against.
type Stored struct {
	CredentialID, PublicKey, UserHandle []byte
	AttestationType                     string
	SignCount                           uint32
	BackupEligible, BackupState         bool
}

// Asserted is the state to persist after a verified assertion.
type Asserted struct {
	SignCount   uint32
	BackupState bool
}

// FinishAssertion verifies a parsed assertion against stored: allowCredentials (when the session
// set it), userHandle, challenge, origin, RP ID hash, UP and UV, the signature, the BE flag, and
// the counter rule (if either count is non-zero the new one must be strictly greater).
func (rp *RP) FinishAssertion(session []byte, a *Assertion, stored Stored) (*Asserted, error) {
	var sd webauthn.SessionData
	if err := json.Unmarshal(session, &sd); err != nil {
		return nil, err
	}
	if len(sd.AllowedCredentialIDs) > 0 && !slices.ContainsFunc(sd.AllowedCredentialIDs, func(id []byte) bool { return bytes.Equal(id, a.parsed.RawID) }) {
		return nil, fmt.Errorf("%w (credential not allowed)", ErrUnauthorized)
	}
	// Ownership of the allow-list is checked above against the one asserted credential; go-webauthn
	// would otherwise insist that this single-credential user owns every allowed id.
	sd.AllowedCredentialIDs = nil
	if !bytes.Equal(a.parsed.RawID, stored.CredentialID) || !bytes.Equal(a.parsed.Response.UserHandle, stored.UserHandle) {
		return nil, fmt.Errorf("%w (credential or user handle mismatch)", ErrUnauthorized)
	}
	u := &user{id: stored.UserHandle, creds: []webauthn.Credential{{
		ID:              stored.CredentialID,
		PublicKey:       stored.PublicKey,
		AttestationType: stored.AttestationType,
		Flags:           webauthn.CredentialFlags{UserPresent: true, UserVerified: true, BackupEligible: stored.BackupEligible, BackupState: stored.BackupState},
		Authenticator:   webauthn.Authenticator{SignCount: stored.SignCount},
	}}}
	_, cred, err := rp.wa.ValidatePasskeyLogin(func(rawID, handle []byte) (webauthn.User, error) {
		if !bytes.Equal(rawID, stored.CredentialID) || !bytes.Equal(handle, stored.UserHandle) {
			return nil, errors.New("unknown credential")
		}
		return u, nil
	}, sd, a.parsed)
	if err != nil {
		return nil, fmt.Errorf("%w (%T)", ErrUnauthorized, err)
	}
	if cred.Authenticator.CloneWarning {
		return nil, fmt.Errorf("%w (counter did not advance)", ErrUnauthorized)
	}
	return &Asserted{SignCount: cred.Authenticator.SignCount, BackupState: a.parsed.Response.AuthenticatorData.Flags.HasBackupState()}, nil
}

# login.v2: non-custodial login

Status: contract for the Go login core plus Apple, Google and phone; the Go passkey service; the
user-held recovery code (§5.12); and the KMP v2 client. Wire form: `login/core/api/proto/login/v2/login_service.proto` (RPCs) and
`login/v2/storage.proto` (server records). Go package `github.com/latenighthack/social/go/gen/login/v2`
(`loginv2`). Kotlin package `com.latenighthack.social.login.v2`.

login.v1 stays as it is. It is custodial (Bind uploads the account private key and Authenticate
returns it) and the Kotlin server keeps serving it. The Go server implements only v2. The two share
no records, and a Go deployment never exposes v1.

The words MUST, MUST NOT and SHOULD are requirements. Anything this document leaves open is listed
under [Open questions](#open-questions). Do not decide those cases silently in code.

## 1. Invariants

1. **Login returns ciphertext only.** A proven method yields the account id, the account's one
   encrypted keyring and its root wrappers. The server never receives or stores an account private
   key, the client root, a key-encryption key (KEK), a platform secret, a WebAuthn PRF output or a
   recovery code, and nothing that could be used to derive one. (A recovery code's lookup id is an
   HKDF output under a different label from its KEK's, so it derives nothing; §2.5.)
2. **One root, one keyring per account.** The client generates a random root and a keyring that the
   root encrypts. CreateAccount stores the keyring exactly once. After that it changes only by
   compare-and-swap. No RPC can create a second keyring. Adding a method adds a *wrapper* of the
   same root and never adds an archive.
3. **One subject, one account.** `(kind, subject)` is unique across all accounts and is enforced by
   the database. A binding is never moved, merged or inferred. Email is never a lookup key, and
   Apple and Google bindings that share an email are unrelated.
4. **Fresh authorization to bind.** A method joins an existing account only through a bind ticket
   from a proof made in the last 10 minutes *and* an account-key signature over a transcript that
   includes that ticket. A new account's first method needs the ticket plus proof that the client
   holds the new account key. The recovery code is the one exception: nothing outside the client
   proves it, so the account key alone, over a fresh single-use nonce, sets or replaces it (§5.12).
5. **The account key authorizes management.** Listing, removing, keyring writes and keyring reads
   outside a fresh login all need an account-key signature over a single-use server nonce.
6. **No unrecoverable removal.** Removing the account's last method is refused (`LAST_METHOD`).
   Removing the last current-generation wrapper is refused (`LAST_UNLOCK_ROUTE`).
7. **Login is for enrollment and recovery only.** There are no sessions, bearer tokens or expiry. A
   returning enrolled device holds its keys locally and MUST NOT need a login call to open prepared
   mail or to use Lockers.
8. **Identifiers are never secrets or locators.** Phone numbers, provider subjects, OTPs, OAuth
   tokens and account ids are never key-derivation inputs, mail locators or contact-discovery keys.
   A recovery code is not an identifier: it is a client-generated 128-bit secret the user holds,
   and the server sees only its lookup id (§2.5).
9. **Never logged.** This covers id tokens, OTP codes, full phone numbers, bind tickets, nonces,
   ceremony ids, WebAuthn request and response JSON, `SignedContent` authorizations, keyring and
   wrapper ciphertext, identifier keys and subject HMACs, any PRF output, and recovery codes and
   their lookup ids. The ban applies to
   logs, metrics labels, traces and client telemetry.

## 2. Key hierarchy (client side)

```
account key (secp256r1, client-generated)        account_id = 33-byte compressed public key
root (32 random bytes, root_generation g)
  └─ keyring key = HKDF(root)                    encrypts Keyring { account_private_key, secrets[] }
platform secret (32 random bytes, OS key storage) ─► KEK_platform ─► RootWrapper(kind=PLATFORM_SECRET)
passkey PRF output (authenticator, per credential) ─► KEK_passkey  ─► RootWrapper(kind=PASSKEY_PRF)
recovery code (16 random bytes, held by the user) ─┬► KEK_recovery ─► RootWrapper(kind=RECOVERY_CODE)
                                                    └► lookup_id (sent to the server, stored as HMAC)
```

Login methods and unlock routes are separate concepts:

- A **login method** (Apple, Google, phone, passkey) proves that the user controls something. Its
  only effect is to let the user fetch ciphertext (`WrappedKeyring`) or redeem a bind ticket.
- An **unlock route** (`RootWrapper`) holds the root wrapped under a KEK that only the client can
  produce. After Apple, Google or phone, the client unwraps with a *platform secret* from
  OS-protected storage. A social or OTP proof alone cannot restore keys. A passkey's PRF output can
  unwrap that credential's own wrapper.
- A passkey is both: a login method, and (when PRF works) an unlock route tied to that credential.
  A PRF wrapper's `unlock_id` equals the passkey method's `method_id`, so each credential has at
  most one wrapper and the wrapper is deleted with the method.
- A recovery code is both as well: its lookup id is a login method (`METHOD_KIND_RECOVERY_CODE`)
  that needs no other login, and its secret is the KEK input of a `RECOVERY_CODE` wrapper whose
  `unlock_id` equals that method's `method_id`. An account has at most one (§5.12).

### 2.1 Encoding primitives

`PAE(f1, …, fn)` is the concatenation over the fields of `u64be(len(fi)) ‖ fi`. Strings are UTF-8.
An integer field is its 8-byte big-endian two's-complement encoding, so it carries an 8-byte length
prefix of `00…08`. This is the same encoding as the `SignedContent` transcript in
`common/domain/.../SignedContent.kt`.

`HKDF` is HKDF-SHA256 (RFC 5869) with output length 32. An empty salt means a zero-length salt,
which RFC 5869 treats as 32 zero bytes.

`SEAL(key, aad, pt)` is AES-256-GCM with a fresh 12-byte random nonce and a 16-byte tag. The output
is `nonce ‖ ciphertext ‖ tag`. `OPEN` reverses it, and any failure is a failed unlock (never a
crash, never a retry with other parameters).

### 2.2 Keyring (format_version 1)

```
keyring_key = HKDF(ikm = root, salt = "",
                   info = PAE("social/login/v2/keyring-key", account_id, i64(root_generation)))
aad         = PAE("social/login/v2/keyring", account_id, i64(revision), i64(root_generation), i64(1))
ciphertext  = SEAL(keyring_key, aad, Keyring.serialize())
```

`Keyring` (in `login_service.proto`) is client-only. It holds the account private key and *every*
secret generation the account has used, with retired ones kept so that old ciphertext stays
readable. The maximum envelope ciphertext is 64 KiB.

### 2.3 Root wrappers (format_version 1)

```
aad = PAE("social/login/v2/root-wrapper", account_id, unlock_id, i64(kind), i64(root_generation), i64(1))

PLATFORM_SECRET:
  KEK = HKDF(ikm = platform_secret, salt = "",
             info = PAE("social/login/v2/kek/platform-secret", account_id, unlock_id, i64(root_generation)))
PASSKEY_PRF:   (unlock_id = method_id; prf_output = WebAuthn prf.results.first evaluated on PRF_INPUT)
  PRF_INPUT = SHA-256("social/login/v2/passkey-prf/v1")      // the same public value for every credential
  KEK = HKDF(ikm = prf_output, salt = "",
             info = PAE("social/login/v2/kek/passkey-prf", account_id, credential_id, unlock_id, i64(root_generation)))

RECOVERY_CODE:   (unlock_id = method_id of the account's recovery-code method; secret: §2.5)
  KEK = HKDF(ikm = secret, salt = "",
             info = PAE("social/login/v2/kek/recovery-code", account_id, unlock_id, i64(root_generation)))

ciphertext = SEAL(KEK, aad, root)         // exactly 12 + 32 + 16 = 60 bytes
```

`kind` is the `UnlockKind` enum number. The PRF input is the fixed, domain-separated `PRF_INPUT`
(32 bytes) for every credential and every ceremony, passed as `prf.eval.first`. It is not secret:
the authenticator's per-credential PRF secret makes the output differ per credential, and the KEK's
`info` binds the account, credential and method. The WebAuthn client applies its own
`"WebAuthn PRF\0"` hashing to `PRF_INPUT`, so the client MUST NOT hash it again. Because the input
is fixed, a discoverable assertion (no `allowCredentials`) can evaluate PRF with `eval.first` and
unlock in one prompt. The wrapper is
cryptographically bound to the account, to the unlock route (for a passkey, the credential and
method), to the root generation and to the format version.

### 2.4 Root rotation

Rotate the root on suspected compromise of a platform secret, a PRF output or the root itself.
Increment `root_generation`, re-encrypt the keyring under the new root at `revision + 1`, and write
new-generation wrappers for every route the client can currently re-wrap. This is one
`PutWrappedKeyring` call. The server deletes every older-generation wrapper in the same transaction.
A passkey whose authenticator is not present cannot be re-wrapped. It stays a login method but loses
its unlock until a later targeted assertion re-adds a wrapper. Rotating the root does not recall
secrets that were already copied. Secrets that need forward protection are rotated inside the
keyring as new `KeyringSecret` generations.

### 2.5 Recovery code (format_version 1)

```
secret    = 16 CSPRNG bytes (128 bits), generated on the client
checksum  = SHA-256(PAE("social/login/v2/recovery-code/checksum", secret)), top 10 bits
code      = base32(secret) ‖ base32(checksum)          // 26 + 2 = 28 Crockford symbols
display   = seven groups of four joined by "-"           // e.g. 000G-40R4-0M30-E209-185G-R38E-1W22
lookup_id = HKDF(ikm = secret, salt = "", info = PAE("social/login/v2/recovery-code/lookup-id"))   // 32 bytes
KEK       = §2.3 RECOVERY_CODE (a different `info`, so lookup_id reveals nothing about it)
```

`base32` is Crockford's alphabet `0123456789ABCDEFGHJKMNPQRSTVWXYZ`, most significant bit first.
The secret's 128 bits fill 26 symbols with two zero padding bits; the 10-bit checksum fills the last
two. Parsing ignores case, hyphens and whitespace, reads `O` as `0` and `I`/`L` as `1`, and rejects
any other symbol, a length other than 28 symbols, non-zero padding bits or a wrong checksum *locally*,
before any request (all but 1 in 1024 typos). Vector: the secret `00 01 … 0f` is the display code
above and has lookup id `495215b45f0532cd87f61db1f6c179337e8b9e37ea38e7522bb30e8d731d66c7`.

The secret has 128 bits of entropy, so no slow KDF is needed: guessing a lookup id or a KEK is a
2¹²⁸ search whatever the server's rate limits. The code is shown to the user once, at creation, and
never written to device storage, logs or telemetry. Only `lookup_id` leaves the device.

## 3. Account-key authorization (signed-content label 7)

Every `CreateAccount`, `Bind`, `ListMethods`, `RemoveMethod`, `PutWrappedKeyring`,
`GetWrappedKeyring` and `SetRecoveryCode` request carries `authorization: SignedContent` with:

- `content` = the serialized `AccountAuthorization`, including exactly the bytes that were signed;
- one `Signature` whose `signer_key_hash` is `SHA-256(account_id)[0:16]` (a hint only), and whose
  `signature` is raw `r ‖ s` (64 bytes) ECDSA P-256/SHA-256 over

```
transcript = u64be(8) ‖ i64be(7) ‖ u64be(len(content)) ‖ content ‖ u64be(0)
```

This is `sign(accountKey, 7L, content)` from `common/domain`. Label **7** is reserved for login.v2
account authorization (see `docs/keyspaces.md`). The protocol needs no other signature label. The
AEAD domain strings in §2 are separate from signature labels.

`AccountAuthorization` fields:

| Field | CreateAccount / Bind | Other signed RPCs |
|---|---|---|
| `audience` | server's configured audience | same |
| `account_id` | the signer | the signer |
| `challenge` | empty | `NONCE_PURPOSE_ACCOUNT_PROOF` nonce |
| `bind_ticket_hash` | `SHA-256(raw ticket)` | empty |
| `operation` | `create_account` / `bind` | the RPC's own operation |

Operation parameters are read **only** from the verified payload. Nothing outside the signature
affects the operation, except the raw bind ticket, which must hash to `bind_ticket_hash`.

### 3.1 Server verification order (all signed RPCs)

1. `authorization` is present. `content` is at most 256 KiB. There is exactly one signature, its
   `signer_key_hash` is 16 bytes and its `signature` is 64 bytes. Otherwise `INVALID`.
2. Parse `AccountAuthorization`. The `operation` case must match the RPC. Otherwise `INVALID`.
3. `audience` equals the configured audience. Otherwise `INVALID`.
4. `account_id` is 33 bytes and decodes as a valid compressed P-256 point. Otherwise `INVALID`.
5. `signer_key_hash` equals `SHA-256(account_id)[0:16]` and the ECDSA signature verifies over the
   transcript. Otherwise `UNAUTHORIZED`. Accept both low-S and high-S signatures (ktcrypto does not
   normalize). For that reason, replay protection MUST NOT key on signature bytes.
6. Freshness:
   - CreateAccount and Bind: `challenge` is empty and `SHA-256(request.bind_ticket)` equals
     `bind_ticket_hash`. Otherwise `INVALID`. Ticket handling is in §5.6 and §5.7.
   - Other signed RPCs: `bind_ticket_hash` is empty, and the `challenge` nonce is consumed with
     purpose `ACCOUNT_PROOF`. Consume it in its own committed transaction *before* the operation,
     so that a refused operation cannot be replayed once state changes. An unknown, already-used or
     wrong-purpose nonce returns `INVALID`. An expired nonce returns `EXPIRED`.
7. Except for CreateAccount, the account must exist. Otherwise `UNKNOWN_ACCOUNT`.

Parsing in step 2 comes before verification in step 5 because the key is inside the payload.
Nothing in the payload has any effect until step 5 passes.

## 4. RPC summary

| RPC | Auth | Result codes (besides `RATE_LIMITED`) |
|---|---|---|
| `RequestNonce(purpose)` | none | OK, INVALID |
| `AuthenticateSocial(kind, id_token, nonce)` | OIDC token + OIDC nonce | OK, NEEDS_BINDING, INVALID, EXPIRED, UNAUTHORIZED, PROVIDER_UNAVAILABLE |
| `StartPhoneCode(number, region)` | none | OK, INVALID, PROVIDER_UNAVAILABLE |
| `VerifyPhoneCode(number, region, code)` | OTP | OK, NEEDS_BINDING, INVALID, EXPIRED, EXHAUSTED, PROVIDER_UNAVAILABLE |
| `BeginPasskeyRegistration(display_name)` | none | OK, INVALID, PROVIDER_UNAVAILABLE |
| `FinishPasskeyRegistration(ceremony, json)` | WebAuthn attestation | NEEDS_BINDING, ALREADY_BOUND, INVALID, EXPIRED, UNAUTHORIZED |
| `BeginPasskeyAssertion(credential_ids?)` | none | OK, INVALID, PROVIDER_UNAVAILABLE |
| `FinishPasskeyAssertion(ceremony, json)` | WebAuthn assertion | OK, INVALID, EXPIRED, UNAUTHORIZED |
| `CreateAccount(ticket, auth)` | ticket + new-key signature | OK, INVALID, EXPIRED, UNAUTHORIZED, ACCOUNT_EXISTS, ALREADY_BOUND |
| `Bind(ticket, auth)` | ticket + account signature | OK, INVALID, EXPIRED, UNAUTHORIZED, UNKNOWN_ACCOUNT, ALREADY_BOUND, LIMIT_EXCEEDED, REVISION_CONFLICT |
| `ListMethods(auth)` | account signature + nonce | OK, INVALID, EXPIRED, UNAUTHORIZED, UNKNOWN_ACCOUNT |
| `RemoveMethod(auth)` | account signature + nonce | OK, NOT_FOUND, LAST_METHOD, LAST_UNLOCK_ROUTE, (auth codes) |
| `PutWrappedKeyring(auth)` | account signature + nonce | OK, REVISION_CONFLICT, LAST_UNLOCK_ROUTE, LIMIT_EXCEEDED, INVALID, (auth codes) |
| `GetWrappedKeyring(auth)` | account signature + nonce | OK, (auth codes) |
| `SetRecoveryCode(auth)` | account signature + nonce | OK, INVALID, REVISION_CONFLICT, LIMIT_EXCEEDED, (auth codes) |
| `RecoverWithCode(lookup_id)` | the code's lookup id | OK, INVALID |

`PROVIDER_UNAVAILABLE` means either that the method is not configured on this deployment, or that a
required upstream (JWKS fetch, SMS gateway) failed transiently. The client may retry the second
case later.

## 5. State machines and server rules

All timestamps come from the host `Clock`. Expiry is checked lazily when a record is read, and
expired rows are deleted then or by a one-shot deadline. There are no periodic sweeps. "Txn" means
one database transaction on the host's shared handle. "Lock account" means
`SELECT … FOR UPDATE` on the `AccountRecord` row in PostgreSQL. SQLite's single writer already
serializes this.

### 5.1 Nonces

`RequestNonce`: the purpose must be `OIDC` or `ACCOUNT_PROOF` (otherwise `INVALID`). It is subject
to the global request budget. The nonce is 32 CSPRNG bytes encoded as unpadded base64url. The server
stores `NonceRecord{SHA-256(nonce), purpose, now + 5 min}` and returns `expires_in_seconds = 300`.
Consumption deletes the row inside the consuming transaction. A nonce is valid only once and only
for its purpose.

### 5.2 Ticket issuance (shared by all methods)

After a method is proven as `(kind, subject)`, in one txn:

- **Bound:** a `MethodRecord` for `(kind, subject)` exists. Set `last_used_at`. Return `OK` with
  `method` (that record as `MethodInfo`) and `keyring` (the account's `KeyringEnvelope` plus *all*
  wrappers whose `root_generation` equals the envelope's).
- **Unbound:** generate `ticket` (32 CSPRNG bytes) and `method_id` (16 CSPRNG bytes). Store
  `BindTicketRecord{SHA-256(ticket), kind, subject, subject_key_version, method_id, label, passkey?,
  expiry = now + 10 min}`. Return `NEEDS_BINDING` with `bind_ticket`,
  `bind_ticket_expires_in_seconds = 600`, and `method` (the pending `method_id`, `kind`, `label`, and
  for passkeys `credential_id`). `prefill` is set only for social logins.
- **Bound phone number:** as *Bound*, and the response also carries a `bind_ticket` for the proven
  number (stored as for *Unbound*, with the existing method's label). Redeeming it through
  CreateAccount or Bind for a different account **moves** the number (§5.6, §5.7). This is the only
  way a binding changes accounts.

`subject` here is always the HMAC of §6.1, never the identifier itself. A ticket issued under an
identifier key that is no longer current returns `EXPIRED` from CreateAccount and Bind, so the
client proves the method again.

Labels: phone is `"•••• " + last two digits`; Apple is `"Apple"`; Google is `"Google"`; a passkey
uses the registration display name; a recovery code is `"Recovery code"`.

### 5.3 Apple and Google (`AuthenticateSocial`)

```
RequestNonce(OIDC) ─► native SDK (Apple: nonce = hex(SHA-256(n)); Google: nonce = n)
   ─► AuthenticateSocial(kind, id_token, n) ─► OK(keyring) | NEEDS_BINDING(ticket)
```

Server rules, in order:

1. `kind` is APPLE or GOOGLE with a configured verifier. Otherwise `PROVIDER_UNAVAILABLE`.
   `id_token` must be 1 to 16 384 bytes and `nonce` 1 to 128 bytes. Otherwise `INVALID`. A nonce is
   always required; v2 has no legacy nonce-less path.
2. Verify the JWT. `alg` must be RS256. The key is selected by `kid` from the provider JWKS
   (cached, with refetch on an unknown `kid` at most once per minute). `iss` is exactly
   `https://appleid.apple.com` for Apple, or `https://accounts.google.com` or `accounts.google.com`
   for Google. `aud` must be in the configured client-id list for that provider. `exp` must be
   after now, and `iat` must be no more than 60 s ahead of now and no more than 10 minutes old. Any
   failure returns `UNAUTHORIZED`. If the JWKS is unreachable with no cached key, return
   `PROVIDER_UNAVAILABLE`.
3. Check the `nonce` claim: Apple requires `lowercase_hex(SHA-256(request.nonce))`, and Google
   requires `request.nonce` exactly. Then consume the `OIDC` nonce. A mismatch, an unknown nonce or
   a used nonce returns `UNAUTHORIZED`. An expired nonce returns `EXPIRED`.
4. `subject` is `sub`. It must be non-empty and at most 255 bytes. Then follow §5.2. `email`,
   `email_verified`, `name` and `picture` only fill `ProfilePrefill`. They are never stored and never
   looked up.

### 5.4 Phone OTP

```
StartPhoneCode(n) ─► SMS(code) ─► VerifyPhoneCode(n, code) ─► OK(keyring) | NEEDS_BINDING(ticket)
                                      │ wrong ─► INVALID (attempts--) ─► … ─► EXHAUSTED
                                      └ late  ─► EXPIRED
```

1. **Normalize** both RPCs the same way. Parse with libphonenumber
   (`github.com/nyaruka/phonenumbers`), using `default_region` only if the number lacks a leading
   `+`. The number must pass `IsValidNumber` and is formatted as E.164. A failure returns `INVALID`.
   The subject is the E.164 string, stored only as its HMAC (§6.1). The plaintext number exists only
   in memory for the duration of a request, to send the SMS.
2. **Start.** No SMS sender returns `PROVIDER_UNAVAILABLE`. Limits: a 60 s cooldown per number, at
   most 5 sends per number per rolling 24 h, and the global budget. Exceeding any of them returns
   `RATE_LIMITED`. Generate a uniform 6-digit code with `crypto/rand`. In one txn, upsert
   `PhoneChallengeRecord{phone_hash, HMAC-SHA256(salt, code), salt(16), now + 10 min, attempts = 5}`
   keyed by the number's §6.1 HMAC, replacing any earlier code, and update the send counters. Send
   after commit. If the send fails, void the code (keeping the counters) and return
   `PROVIDER_UNAVAILABLE`. Otherwise return `OK` (`expires_in = 600`) **whether or not the number is
   bound**.
3. **Verify.** All of this happens in one txn with the challenge row locked, so concurrent guesses
   cannot exceed the attempt cap. With no challenge (or no live code), return `INVALID`. With an
   expired code, void it and return `EXPIRED`. With `attempts_remaining ≤ 0`, return `EXHAUSTED`.
   Compare the HMAC in constant time. If it is wrong, decrement and return `INVALID`, or
   `EXHAUSTED` when the count reaches 0. If it is right, void the code and follow §5.2 in the same
   txn. "Void" clears the code hash, salt and attempts but keeps the row, because it carries the
   cooldown and the 24 h send counters; the row is deleted once both the code and the send window
   have expired.

The worst case is 5 sends × 5 attempts = 25 guesses per number per 24 h, a probability of about
2.5×10⁻⁵. The code is never stored, and only its hash is. Logs carry at most the last two digits.

### 5.5 Passkeys

Configuration: the RP ID, the RP display name, and the allowed origins. Origins cover the web
(`https://…`), iOS (`https://<rp id>` through associated domains) and Android
(`android:apk-key-hash:<base64url SHA-256 of signing cert>`). A ceremony lasts 5 minutes. The
verifier is `github.com/go-webauthn/webauthn`.

**PRF secrecy.** The server MUST NOT receive PRF output. Before go-webauthn parses
`credential_json`, the server parses it as generic JSON. If
`clientExtensionResults.prf.results` exists, or any `clientExtensionResults.prf` member other than
`enabled`, or `clientExtensionResults.hmacGetSecret` (the CTAP2 secret underlying PRF), the server
returns `INVALID`. Member names are matched case-insensitively, because the JSON decoder used later
matches them that way. It must not log the body, and it must not persist anything
from that request. The ceremony is still consumed. `credential_json` may be at most 64 KiB.

**Registration.** Registration never binds. It yields a ticket, and the account is chosen by
CreateAccount or Bind.

```
BeginPasskeyRegistration(name) ─► {ceremony_id, options_json}
   ─► navigator.credentials.create / ASAuthorization / CredentialManager  (+ prf.eval.first = PRF_INPUT)
   ─► FinishPasskeyRegistration(ceremony_id, json) ─► NEEDS_BINDING(ticket, method{id, credential_id})
   ─► CreateAccount(ticket, …) | Bind(ticket, …)
```

- **Begin.** `display_name` is trimmed and must be 1 to 64 characters. Otherwise `INVALID`. Generate
  `user_handle` (32 random bytes, never the account id, and new for each registration so that a
  synced platform keychain does not overwrite an earlier credential) and `ceremony_id` (32 random
  bytes). Call `webauthn.BeginRegistration` with the user
  `{id: user_handle, name = displayName = display_name}`, `ResidentKey: required`,
  `UserVerification: required`, attestation `none`, and no `excludeCredentials`. Store
  `PasskeyCeremonyRecord{SHA-256(ceremony_id), REGISTRATION, SessionData JSON, user_handle,
  display_name, now + 5 min}`. `options_json` is `json.Marshal(creation.Response)`, the inner
  `publicKey` object. It carries no PRF extension: the client adds `prf.eval.first = PRF_INPUT`
  itself, so go-webauthn is configured to ignore unsolicited extension outputs (the `prf.enabled`
  it then sees).
- **Finish.** Look up the ceremony and delete it, whatever the outcome. If it is missing or the type
  is wrong, return `INVALID`. If it has expired, return `EXPIRED`. Apply the PRF check. Then call
  `protocol.ParseCredentialCreationResponseBytes` and `webauthn.CreateCredential`, which check the
  challenge, origin, RP ID hash, UP and UV flags and attestation. A failure returns `UNAUTHORIZED`.
  The credential id must be 16 to 1023 bytes. If a `MethodRecord(PASSKEY, credential_id)` already
  exists, return `ALREADY_BOUND`. Otherwise follow §5.2 with subject = credential id and
  `passkey = PasskeyCredentialRecord{credential_id, COSE public key, attestation type, aaguid,
  sign_count, user_handle, BE, BS, transports}`.

**Assertion.** Both shapes evaluate PRF with `prf.eval.first = PRF_INPUT` and unlock in one
prompt.

```
targeted (client knows credential ids):
  BeginPasskeyAssertion([ids]) ─► {ceremony_id, options_json(allowCredentials)}
    ─► get() with prf.eval.first ─► FinishPasskeyAssertion ─► OK(keyring)

discoverable (new device, nothing known):
  BeginPasskeyAssertion([]) ─► {ceremony_id, options_json}
    ─► get() with prf.eval.first ─► FinishPasskeyAssertion ─► OK(keyring, method{credential_id})
```

- **Begin.** Accept at most 16 `credential_ids`, each at most 1023 bytes. Otherwise `INVALID`. Use
  `webauthn.BeginDiscoverableLogin` with `UserVerification: required`. When ids are given, also set
  `WithAllowedCredentials`. Store a `PasskeyCeremonyRecord{…, ASSERTION, SessionData, now + 5 min}`.
- **Finish.** Handle the ceremony and PRF check as for registration, then call
  `protocol.ParseCredentialRequestResponseBytes`. Find `MethodRecord(PASSKEY, rawId)`; if it is
  missing (unknown, revoked or never bound), return `INVALID`. The response's `userHandle` must
  equal the stored `user_handle`. Validate with go-webauthn, checking the challenge, origin, RP ID
  hash, UP and UV, the signature against the stored public key and `allowCredentials` when it was
  set. A failure returns `UNAUTHORIZED`. Counter rule: if the stored count or the new count is
  non-zero, the new count must be strictly greater than the stored one; otherwise return
  `UNAUTHORIZED` (possible clone). The BE flag must equal the stored BE. In the §5.2 txn, update
  `sign_count`, BS, and `last_used_at`.
- **Multiple credentials** are separate methods. **Revocation** is `RemoveMethod`, which deletes the
  credential and its PRF wrapper. After that its assertions return `INVALID`. **Synced passkeys**
  carry the same credential id on every device, so restoring from a synced credential is the
  targeted path, and its counter is usually 0.

### 5.6 CreateAccount (first method, new account)

Client: generate the account key and the root (`root_generation = 1`). Build the `Keyring` and
encrypt it at `revision = 1`. Build the wrappers: a PLATFORM_SECRET wrapper, and a PASSKEY_PRF
wrapper for the pending passkey (`unlock_id = method.method_id`) if PRF returned output during
create. Sign `AccountAuthorization{create_account{keyring, wrappers}, bind_ticket_hash}`.

Server: run §3.1. Then, in one txn:

1. Lock the ticket row by hash. If it is missing, return `INVALID`.
2. If the ticket is already consumed: by the same `account_id`, return the recorded result (with the
   method when OK); by any other account, return `INVALID`.
3. If the ticket has expired, return `EXPIRED`.
4. If `account_id` already exists, return `ACCOUNT_EXISTS`. The ticket is not consumed.
5. The keyring must have `revision = 1`, `root_generation = 1` and `format_version = 1`, with
   ciphertext of 28 bytes to 64 KiB. Validate the wrappers (§5.10). Only the ticket's pending
   passkey method may have a PRF wrapper. A failure returns `INVALID` and does not consume the
   ticket.
6. Insert the `AccountRecord`, the `MethodRecord` (with `method_id`, label and passkey taken from the
   ticket) and the wrappers. A unique violation on `(kind, subject)` rolls back the inserts and
   returns `ALREADY_BOUND`, except for a PHONE subject bound to another account: that binding is
   **moved** in the same txn (§5.7 step 7).
7. Record consumption (`consumed_by_account_id`, result) for OK and ALREADY_BOUND.

### 5.7 Bind (extra method, existing account)

```
signed-in device: prove new method ─► NEEDS_BINDING(ticket, pending method)
  ─► [passkey with PRF output: build PRF wrapper for pending method_id]
  ─► Bind(ticket, sign{bind{wrappers, expected_revision}, bind_ticket_hash})
```

Server: run §3.1. Then, in one txn, apply steps 1 to 3 of §5.6, followed by:

4. Lock the account. If it is missing, return `UNKNOWN_ACCOUNT`.
5. If the account already has 20 methods, return `LIMIT_EXCEEDED`.
6. If `wrappers` is non-empty, `expected_revision` must equal the keyring revision. Otherwise return
   `REVISION_CONFLICT`. Validate the wrappers (§5.10), where a PRF wrapper may name only the pending
   method.
7. Insert the method. On a unique violation on `(kind, subject)`: if it is to *this* account,
   return `OK` with the existing `MethodInfo`, ignore `wrappers`, and leave the client to re-put
   them for the existing `method_id`. If it is to a *different* account and the kind is PHONE, lock
   that account, delete its method row for the number, and insert the new one: the number **moves
   immediately**. The old account keeps its keyring and other methods, and may be left with zero
   methods (it is then reachable only from its enrolled devices, which hold the account key and can
   Bind again). Wrappers are keyed by account, so nothing of the old account is visible to the new
   one. Any other kind on a different account returns `ALREADY_BOUND`. Redemptions of tickets for
   one number can run concurrently, and each verified redemption moves the number: none is refused
   with `ALREADY_BOUND` because another redemption got there first. The number ends up on the
   redemption that commits last, bound exactly once, and each ticket is still consumed once. The
   move (delete and insert) is one txn, so the number is never bound twice or to nobody.
8. Insert the wrappers. Record consumption for OK and ALREADY_BOUND.

`INVALID`, `EXPIRED`, `UNKNOWN_ACCOUNT`, `LIMIT_EXCEEDED` and `REVISION_CONFLICT` leave the ticket
redeemable until it expires, so a client can fix the request and retry without proving the method
again. Signature failures (§3.1) never touch the ticket.

### 5.8 ListMethods, GetWrappedKeyring

`ListMethods`: run §3.1, then return every method (without subjects), the keyring revision, and
the number of current-generation wrappers by kind (`platform_secret_wrappers`,
`passkey_prf_wrappers`, `recovery_code_wrappers`). `PasskeyInfo.has_unlock` is true when a
current-generation wrapper with `unlock_id = method_id` exists.

`GetWrappedKeyring`: run §3.1, then return the same `WrappedKeyring` as §5.2.

### 5.9 RemoveMethod

Run §3.1. Then, in one txn with the account locked:

1. The method must exist and belong to the account. Otherwise `NOT_FOUND`.
2. If it is the account's only method, return `LAST_METHOD`.
3. If it is a passkey or recovery code whose own wrapper (`unlock_id = method_id`) is the account's
   only current-generation wrapper, return `LAST_UNLOCK_ROUTE`.
4. Delete the method and, for a passkey or recovery code, its wrapper.

Removing a social or phone method never deletes a platform-secret wrapper, because those wrappers
belong to the device ecosystem and not to the login. The server cannot know whether the remaining
routes still work, so the client MUST check that first (§7).

### 5.10 PutWrappedKeyring and wrapper validation

Run §3.1. Then, in one txn with the account locked:

1. `expected_revision` must equal the stored revision. Otherwise return `REVISION_CONFLICT` with
   `revision` set to the stored value. An operation with no keyring, no puts and no deletes returns
   `INVALID`.
2. If `keyring` is set: `revision = expected + 1`, `format_version = 1`, and `root_generation` is
   either the current generation or current + 1 (a rotation). Otherwise `INVALID`. In a rotation,
   delete every wrapper, and every put must carry the new generation.
3. Apply the deletes (unknown ids are ignored), then the puts (upsert by `unlock_id`).
4. Let `before` be the number of current-generation wrappers before this call (for a rotation, the
   old generation) and `after` the number of current-generation wrappers after it. If `before > 0`
   and `after = 0`, roll back and return `LAST_UNLOCK_ROUTE`.
5. Return OK with the new revision. A call that changes only wrappers does not change the revision.

Each wrapper (here, in CreateAccount and in Bind) must satisfy all of the following, or the request
returns `INVALID`:

- `unlock_id` is 16 bytes and `kind` is PLATFORM_SECRET, PASSKEY_PRF or RECOVERY_CODE;
- `root_generation` is the keyring's (new) generation and `format_version = 1`;
- `ciphertext` is exactly 60 bytes;
- for PLATFORM_SECRET, `kek_hint` is 0 to 32 bytes; for PASSKEY_PRF and RECOVERY_CODE it is empty;
- a PASSKEY_PRF `unlock_id` equals the `method_id` of one of this account's passkey methods (or the
  pending one in CreateAccount and Bind);
- a RECOVERY_CODE `unlock_id` equals the `method_id` of the account's recovery-code method. So
  CreateAccount and Bind never accept one, and PutWrappedKeyring accepts one only to re-wrap the
  existing code (for example after a rotation, while the client still has the code at hand);
  SetRecoveryCode is the only way to create one (§5.12);
- an upsert may not change an existing wrapper's `kind`.

The account may hold at most 32 wrappers. Otherwise `LIMIT_EXCEEDED`.

### 5.11 Rate limits and sizes

The server keeps a global request budget (configurable, default 240/min) shared by replicas through
`RateLimitRecord`. Signed RPCs are limited to 60/min per account. Phone sends are limited as in
§5.4. Anonymous passkey Begin calls are limited by the global budget. `RecoverWithCode` is limited
by the global budget and to 5 per lookup id per minute (§5.12). Rate-limit buckets use a hash
of the number, never the raw number. Oversized fields return `INVALID` before any work. The limits
are 16 KiB for id tokens, 64 KiB for WebAuthn JSON, 256 KiB for authorizations and 64 KiB for the
keyring.

### 5.12 Recovery code (SetRecoveryCode, RecoverWithCode)

The user must be able to recover with only the code, having lost every other method and device.
The code therefore locates the account (by its lookup id) and unlocks it (by its KEK), and the two
are separate HKDF outputs, so nothing the server stores or sees unwraps the root (§2.5).

```
unlocked device: secret ─► code (shown once) ; lookup_id ; KEK ─► RootWrapper(RECOVERY_CODE, unlock_id = random 16)
   ─► SetRecoveryCode(sign{set_recovery_code{lookup_id, wrapper, expected_revision}, challenge}) ─► OK(method)
new device: code ─► secret ─► lookup_id ─► RecoverWithCode(lookup_id) ─► OK(keyring) | INVALID
   ─► unwrap locally with KEK ─► account key ─► Bind(new method) / PutWrappedKeyring(platform secret)
```

**SetRecoveryCode** creates the account's code or replaces it. It needs an unlocked account (only
the account key can sign it) and fresh authorization (a single-use `ACCOUNT_PROOF` nonce). Run
§3.1, then in one txn with the account locked:

1. `lookup_id` is 32 bytes and `wrapper` is a valid RECOVERY_CODE wrapper of the current root
   generation (§5.10, where its own `unlock_id` is the method id it names). Otherwise `INVALID`.
2. `expected_revision` equals the stored revision. Otherwise `REVISION_CONFLICT`.
3. Delete the account's existing recovery-code method and its wrapper. Replacing is atomic: the old
   code stops working in the transaction in which the new one starts.
4. The wrapper upsert may not change an existing wrapper's kind (`INVALID`); the account then holds
   fewer than 20 methods and at most 32 wrappers (`LIMIT_EXCEEDED`).
5. Insert `MethodRecord{method_id = wrapper.unlock_id, kind = RECOVERY_CODE, subject = §6.1
   HMAC of lookup_id, label "Recovery code"}` and the wrapper. Any unique violation (the method id
   is taken, or another account holds this lookup id) returns `INVALID`, and the client generates a
   new code. Return `OK` with the method.

**RecoverWithCode** needs nothing else. `lookup_id` must be 32 bytes. In one txn: charge the global
budget, then the lookup id's bucket (`"recovery:" ‖` its §6.1 HMAC, 5 per minute), *before* the
lookup and whether or not the id is bound. Then find the method as for any subject (§6.1,
including re-keying) and answer as a bound login (§5.2): `OK` with the method and the
`WrappedKeyring`, and never a bind ticket. Every other outcome is a bare `INVALID`: a malformed,
unknown, replaced or removed code is indistinguishable, and `RATE_LIMITED` is charged alike for
bound and unbound ids.

**Removal** is `RemoveMethod` on the recovery-code method (§5.9): the wrapper goes with it, and the
last-method and last-unlock-route rules apply. **Root rotation** (§2.4) deletes the recovery wrapper
like every other old-generation wrapper. The client does not keep the code, so the method stays a
login method without an unlock (`recovery_code_wrappers = 0`) until the code is regenerated.

Locks: SetRecoveryCode takes only its own account row and then the method rows; RecoverWithCode
takes the rate-limit rows and then the method row (`FOR UPDATE`) and never an account row. A
recovery racing a replacement therefore either precedes it (and returns the old wrapper) or follows
it (and finds no method): `INVALID`.

## 6. What the server stores

| Record | Key / uniqueness (DB-enforced) | Contents | Secret? |
|---|---|---|---|
| `AccountRecord` | PK `account_id` | one `KeyringEnvelope` | ciphertext only |
| `MethodRecord` | PK `method_id`; **UNIQUE (`kind`, `subject`)**; index `account_id`; **UNIQUE (`account_id`) WHERE kind = RECOVERY_CODE** | subject HMAC + key version, label, passkey public data | HMAC only (§6.1) |
| `WrapperRecord` | **PK (`account_id`, `unlock_id`)** | `RootWrapper` | ciphertext only |
| `NonceRecord` | PK `SHA-256(nonce)` | purpose, expiry | hash only |
| `PhoneChallengeRecord` | PK phone HMAC (§6.1) | HMAC(code), attempts, send counters | hash only |
| `BindTicketRecord` | PK `SHA-256(ticket)` | proven (kind, subject HMAC, key version), pending method, consumption | hash only |
| `PasskeyCeremonyRecord` | PK `SHA-256(ceremony_id)` | go-webauthn SessionData, user handle | challenge is not secret after use |
| `RateLimitRecord` | PK `bucket` | window counter | no |

`account_id` is a public key. No row holds anything that decrypts anything, and no row holds a
phone number or provider subject in plaintext.

Per-dialect migrations (SQLite and PostgreSQL) MUST declare the unique constraints shown in bold.
Migration 1 creates the tables; migration 2 (`login_v2_recovery_code`) adds the partial unique
index `login_methods_one_recovery_code`, so "one recovery code per account" is a database rule.
Every write that changes an account's methods, wrappers or keyring MUST lock the account row first.
Doing so serializes concurrent links, removals and keyring writes for that account. On PostgreSQL
(READ COMMITTED) locks are `SELECT … FOR UPDATE`.

A txn that can touch more than one account (a phone number moving between accounts, §5.7 step 7)
MUST take its locks in one global order, so that two moves in opposite directions cannot deadlock:
the ticket row, then the identifier (a transaction-scoped advisory lock keyed by the subject HMAC,
which also orders first-time inserts when no row exists yet), then account rows in ascending
`account_id` byte order. The lock for the other account is taken before any write, from a read of
the current holder, and the move re-checks the holder once all locks are held. The host retries
deadlocks (SQLSTATE 40P01) and serialization failures (40001) as a backstop, but a retry is not a
substitute for the order. Expired rows are removed lazily on read and by a
one-shot wake scheduled for the earliest deadline plus a one-minute grace; there is no periodic job.

### 6.1 Identifiers at rest

```
subject = HMAC-SHA256(identifier_key, PAE("social/login/v2/subject", i64(kind), identifier))
```

`identifier` is the E.164 number, the provider `sub`, the passkey credential id, or the recovery
code's lookup id. `identifier_key`
is a 32-byte server secret from configuration (`LOGIN_IDENTIFIER_KEY`), with an integer version
stored beside every subject. Development mode may default it; production startup fails without it.

Rotation: configure a new current key and version, and keep the old ones as previous keys. Lookups
try the current key first, then previous keys newest first; a hit under an old key is re-keyed to
the current key in the same txn. A key can be dropped once no row carries its version. Losing every
key orphans every binding (the accounts remain usable from enrolled devices). Phone challenge rows
are short-lived and are not re-keyed; a challenge started under the old key is simply not found.

## 7. KMP client rules

1. Generate the account key, root, platform secrets and `kek_hint`s on device with a CSPRNG. Never
   send, log or derive them from identifiers. Zero PRF outputs and KEKs after use.
2. Store the root and the platform secret in OS-protected storage. Record whether each platform
   secret is **device-only** or **recoverable** (synchronizable keychain, Block Store with cloud
   backup). Write one PLATFORM_SECRET wrapper per platform secret.
3. Show **recovery readiness** only after verifying a usable second route: unwrap it successfully
   (a fresh PRF evaluation, or a synced secret read back) on the current device, or confirm it with
   a second device. A wrapper's existence is not enough.
4. **Passkey enrollment.** Request `prf.eval.first = PRF_INPUT` (§2.3) at create. If `results.first` is
   present, derive the KEK and send the PRF wrapper in CreateAccount or Bind. If it is not, after
   binding run a targeted assertion with `evalByCredential` and `PutWrappedKeyring` the wrapper. If
   PRF is still unavailable, keep the passkey as a login-only method, mark it "cannot unlock", and
   require another route.
5. **Strip PRF before sending.** Remove `clientExtensionResults.prf.results` (keeping `enabled` is
   fine) from every serialized response. Native adapters: iOS
   `ASAuthorizationPublicKeyCredentialPRFAssertionOutput` and Android Credential Manager JSON must
   never enter `credential_json`, telemetry or logs.
6. **Recovery after `OK`.** Try PLATFORM_SECRET wrappers whose `kek_hint` matches a local secret. For
   passkeys, use the targeted assertion's PRF (run it if the first assertion was discoverable). If
   nothing unwraps, show a **locked** state, keep the ciphertext, and offer trusted-device transfer
   or another method. Never create a new account or keyring because unlock failed.
7. **`NEEDS_BINDING` while signing in** means no account uses that method. Ask explicitly ("Create a
   new account" or "Use another sign-in method"). Never create an account silently.
8. **Linking from a signed-in device.** `OK` with your own `account_id` means the method is already
   linked. `OK` with a different `account_id` means the method belongs to another account: show the
   conflict and never merge or switch silently. `NEEDS_BINDING` means call `Bind`.
9. Before `RemoveMethod` or deleting a wrapper, verify (rule 3) that another current-generation
   route still unwraps on this device. The server's `LAST_UNLOCK_ROUTE` check is only a backstop.
10. **Keyring writes.** Read-modify-write with `expected_revision`. On `REVISION_CONFLICT`, call
    `GetWrappedKeyring`, decrypt, merge (union of secrets; retired generations are kept), and
    retry. Refuse any envelope whose revision is below the highest revision seen locally
    (rollback), and any whose AAD fails.
11. A **returning enrolled device** never calls login to open mail or start Lockers. Login screens
    appear only for enrollment and recovery.
12. Send the number as entered plus `default_region`. Never use the phone number or any provider
    subject as a contact, mail or locker identifier.
13. **Recovery code.** Generate it on device (§2.5), show it once and never store it, log it or put
    it in telemetry; send only its lookup id. Creating one needs an unlocked account; regenerating
    replaces the old one. Parse a typed code locally and refuse a malformed one without a request.
    After recovery, adopt the account and bind new methods with the recovered account key (Bind).
    After a root rotation the code no longer unlocks; offer to regenerate it.

## 8. Threat notes

- **Replay.** OIDC tokens are bound to a single-use server nonce and limited by `iat` and `exp`. An
  OTP challenge is deleted on success. Each WebAuthn ceremony is single-use with a server
  challenge. Account authorizations need a single-use nonce, or a ticket that is consumed with its
  outcome recorded. `audience` blocks cross-deployment replay, and label 7 blocks reuse of a
  signature from another Social protocol (labels 1 to 6 sign different payloads). A retried Bind or
  CreateAccount returns the recorded outcome and never spends a second proof.
- **Collision.** `(kind, subject)` is unique in the database. Apple and Google subjects live in
  different `kind` namespaces. Email is never consulted. Passkey credential ids are unique. A
  `CreateAccount` for an existing `account_id` fails with `ACCOUNT_EXISTS`.
- **Concurrent link.** Suppose two tickets exist for one subject (two proofs before either bind).
  The unique constraint lets the first bind win, and the other gets `ALREADY_BOUND`, or `OK`
  (idempotent) if it is for the same account. If one ticket is raced by two accounts, the
  ticket-row lock means the first consumes it and the second gets `INVALID`. Account-row locks
  serialize binds, removals and keyring writes within an account.
- **Last-method removal.** Two concurrent `RemoveMethod` calls on a two-method account serialize on
  the account lock, so the second gets `LAST_METHOD`. A wrapper cannot be removed to zero
  (`LAST_UNLOCK_ROUTE`). An account-key holder can still delete wrappers that are not the last one.
  The client rules (rule 9) guard against that.
- **Number reassignment or SIM swap.** A new holder of the number who passes OTP receives the old
  account's id and *ciphertext only*, plus a ticket. Without a platform secret or PRF output it
  unwraps nothing, and without the old account key it cannot Bind, Remove or Put on that account.
  Redeeming the ticket in CreateAccount or Bind for *its own* account moves the number (§5.7): the
  old account loses phone login immediately, possibly down to zero methods. The old owner's
  enrolled devices are unaffected, because login is not needed to use them, and they can bind a new
  method with the account key. Phone numbers are never locators or key inputs, so reassignment
  exposes nothing else.
- **OTP-only takeover** gains nothing beyond the above: the attacker's new account holds the
  number, never the victim's wrappers or keyring. This is the S2 acceptance case, and it is a denial
  of phone login to the victim, not a disclosure.
- **PRF unavailable.** The passkey still authenticates and returns ciphertext. Unlock then needs a
  platform secret, device transfer or another passkey. The client marks such passkeys login-only.
  If a client bug sends PRF output, the server rejects the request unread and unlogged. The client
  MUST then treat that credential's KEK as exposed and rotate (§2.4).
- **Malicious or compromised server.** It holds only ciphertext and public data. It can withhold
  or roll back data, which is a denial of service: the AAD binds the revision, and clients reject
  lower revisions. It can write a
  binding row that gives an attacker's login the victim's *ciphertext*, which still cannot be
  decrypted. It cannot obtain a KEK.
- **Account-key compromise** is already total compromise in Lockers. In login it also allows
  binding methods and replacing the keyring (denial of service), and rotation cannot undo that.
  Recovery from it is a new account.
- **Enumeration.** `StartPhoneCode` answers the same for bound and unbound numbers.
  `Authenticate*` reveals binding status only to whoever just proved the method.
- **Recovery code.** Whoever holds the code holds the account: it unwraps the root and with it the
  account key. It must be kept like a password; regenerating it revokes a leaked copy. The server
  sees the lookup id only in `RecoverWithCode` and stores only its HMAC; neither derives the KEK.
  A malicious server that records lookup ids learns nothing it can unwrap. Guessing is a 2¹²⁸
  search, so rate limits protect availability rather than secrecy. The bound path does more work
  than the unbound one, which a timing attacker could measure, but only for a lookup id it already
  holds. Setting a code needs the account key, so an OTP-only or social-only attacker cannot add
  one.
- **Logging.** See invariant 9. go-webauthn errors may include parsed client data, so log only the
  error *type*.

## 9. Test matrix (S2 gate)

For each of Apple, Google, phone and passkey, test: first-account creation, recovery on a new
device (with the platform secret or PRF), linking as an extra method, collision with another
account, a concurrent bind of the same subject, a replayed proof (token, code, ceremony,
authorization, ticket), an expired proof, removal of a non-last method, and refusal of the last
method.

Passkey-specific tests: targeted single-prompt unlock; discoverable single-prompt unlock; PRF
unavailable (login works, unlock refused, another route works); PRF output present in the request
(`INVALID`, nothing persisted); synced credential restore on each platform; counter regression; BE
flip; revocation followed by assertion.

Phone-specific tests: normalization equivalence (national and `+` forms give the same subject),
cooldown, the 24 h cap, exhaustion, and a code replaced by a new start.

Recovery-code tests: recovery with the code alone on a new device and a Bind with the recovered key;
a wrong, malformed or replaced code (one bare `INVALID`); regeneration invalidating the old code;
removal and `LAST_METHOD` / `LAST_UNLOCK_ROUTE`; rate limits for bound and unbound ids alike; the
one-per-account index; rotation dropping the wrapper; identifier-key re-keying; concurrent
recoveries, concurrent sets, and a set racing recoveries or a removal.

Keyring tests: CAS conflict and merge; rotation dropping old wrappers; `LAST_UNLOCK_ROUTE` on put
and on remove; rollback rejection on the client.

OTP-only takeover: a different device that proves the number gets ciphertext but cannot unlock,
bind or remove on the victim's account; redeeming the ticket for its own account moves the number,
and the victim keeps its keyring and other methods.

## Open questions

1. **Phone number reassignment.** *Decided:* a verified OTP redeemed via CreateAccount or Bind
   moves the number immediately (§5.7), even if the old account is left with zero methods. A
   cooling-off claim that the old account's devices could veto would need a notification channel
   login does not have.
2. **PRF input.** *Decided:* a fixed, domain-separated input `SHA-256("social/login/v2/passkey-prf/v1")`
   for every credential (§2.3), replacing the handoff's per-credential random input, so discoverable
   recovery unlocks in one prompt. The per-credential `prf_salt` fields are reserved in the proto.
3. **ktcrypto primitives.** The `ktcrypto` 0.0.8 sources expose `AES.GCM.encrypt(key, data)`
   without AAD, and no HMAC or HKDF. The KMP client needs AES-256-GCM with AAD and an explicit
   nonce layout, plus HKDF-SHA256. They should be added to ktcrypto (as a published release, not by
   republishing an existing version) or provided in the client module. 0.0.9 has not been checked.
4. **Subjects at rest.** *Decided:* subjects are stored as a versioned HMAC (§6.1), never in
   plaintext. The cost is a deployment secret whose loss orphans every binding.
5. **Independent recovery.** *Decided (owner, 2026-12-20):* a user-held recovery code, as a new
   method kind and unlock kind (§2.5, §5.12), non-custodial. Trusted-device transfer is still not
   part of this proto.
6. **Wrapper removal by a compromised account key** (anything above the last wrapper) cannot be
   prevented server-side. Defending against it needs out-of-band notification to the other
   devices.
7. **Recovery rate limit by caller.** The server has no caller identity (no client IP or device
   key reaches the login extension, and phone OTP limits only per number and globally), so
   `RecoverWithCode` is limited per lookup id and by the global budget. A per-caller limit would
   need the host to pass a trusted client address. With 128-bit codes this affects availability,
   not secrecy.
8. **Recovery code after a root rotation.** Rotation drops the recovery wrapper and the client
   cannot re-wrap it without the code. The method stays (it still finds the account) but no longer
   unlocks until the user regenerates the code. An alternative is to delete the method with the
   wrapper; that is not done today.

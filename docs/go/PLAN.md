# Social in Go — execution plan

## Context
Handoff 02: add a Go Social server that composes into the Go Lockers host (kitkit/go, `github.com/latenighthack/lockers/go/lockers`) and is embedded by slowpostd (03). The Kotlin server, KMP domain and UI stay as they are. The Kotlin Social server is small (about 2.4k LOC: login-core plus providers, rooms Join, remote-content). Accounts, profiles and contacts are client-side over lockers, so Go-side work there is parity tests against the Go Lockers host.

Decisions (user, 2026-12-19):
- New non-custodial `login.v2` proto, implemented in Go only. Kotlin keeps v1. KMP gets a v2 client.
- Rooms Join is ported as-is for parity (custodial room key, encrypted at rest) and kept out of the Slowpost extension set.
- This agent owns both Go and KMP (passkey platform adapters, keyring wrapping).
- Code lives in `social/go`, module `github.com/latenighthack/social/go`, using `replace ../../kitkit/go` until lockers is tagged.

## Layout
```
go/
  gen/                 protoc-gen-go + go-grpc from existing proto/ (M mappings, protos untouched)
  scripts/gen.sh
  social/              PUBLIC: Extensions(cfg) []lockers.Extension, Config, feature selection
  socialtest/          PUBLIC: in-process host helpers (lockerstest + fakes: OIDC issuer, SMS sink, WebAuthn authenticator)
  internal/signing     SignedContent verify (labels 1–6), byte fixtures captured from Kotlin
  internal/login       v2 core: bindings, challenges, nonces, wrapped-key records, rate limits
  internal/login/{apple,google,phone,passkey}
  internal/rooms       Join v1 port (atomic redeem, revoke, expiry, max uses)
  internal/content     reserve/upload/finalize/get; BlobStore, UploadIssuer, DeliveryResolver
  internal/content/{fs,s3,memblob}, delivery/{direct,cloudfront,signed}
  cmd/socialtestd      standalone Lockers host + all Social extensions (for KMP JVM e2e tests)
```
Every feature is a `lockers.Extension` with per-dialect migrations (sqlite and postgres). Uniqueness is enforced in SQL. Deadlines use one-shot `Wake.Schedule` or a lazy expiry check, with no periodic sweeps.

## login.v2 (non-custodial)
The wire contract and server/client rules are in `docs/go/login-v2.md`; it supersedes the summary below where they differ.
- The server stores binding (provider, subject) → account_id, unique in the DB, with no auto-merge by email. It also stores opaque `WrappedKeyring` blobs (client-wrapped root; ciphertext only) bound to account, method, credential and version.
- RPCs: RequestNonce; AuthenticateSocial (Apple/Google OIDC: iss/aud/sig/exp/nonce); StartPhoneCode/VerifyPhoneCode (E.164 normalize, single use, attempt and send caps); BeginPasskeyRegistration/FinishPasskeyRegistration; BeginPasskeyAssertion/FinishPasskeyAssertion (go-webauthn: challenge, RP ID, origin, UV, multi-credential, revoke); Bind (bind ticket plus a proof signed with the account key over the ticket, which counts as fresh authorization); ListMethods/RemoveMethod (refuse to remove the last method); PutWrappedKeyring/GetWrappedKeyring.
- Login returns account_id, wrapped keyrings and a session proof. PRF output never reaches the server; serializers strip extension secrets. Login proofs and wrappers are never logged.

## Waves
- W0 (me): scaffold go/, gen.sh, gen/, go.mod with replace, commit to branch `go/social`.
- W1 (parallel, worktrees):
  - A, Opus: write the login.v2 proto and design doc, then the Go core, Apple/Google and phone.
  - B, Sonnet: rooms Join port with parity tests from JoinServiceIntegrationTest / DurableInviteCodeStoreTest.
  - C, Sonnet: content extension: legacy PUT/GET paths, plus reserve → direct PUT → finalize → GET, with fs/S3(minio-compatible)/memblob and delivery resolvers.
  - D, Sonnet: signing verification plus Kotlin-captured byte fixtures; socialtest fakes; socialtestd.
- W2: passkey Go (Opus) once A's proto lands; KMP login.v2 client, passkey adapters and keyring wrapping (Opus).
- W3 (after Lockers L2): S1 parity, where the KMP JVM client against socialtestd creates an account and 2 profiles, a second device observes, and cross-account reads fail. Then S3/S4 large tests and S5 composition with slowpostd.

## Verification
- `cd go && go test -race ./... && go vet ./...` on memory, sqlite and postgres (ephemeral initdb).
- Large tests: KMP JVM tests launch `socialtestd` (ktbuf Go) and run login, content and rooms flows, plus Fullhouse consumer regression for the Kotlin side.
- Negative suites: replay, expiry, collisions, concurrent bind, last-method removal, duplicate finalize, overwrite after finalize, idle trace (zero wakeups after a 24h fake clock).

## Status (2026-12-19)
Merged on `go/social`: scaffold + bindings, signing parity (Kotlin↔Go fixtures), rooms Join port
(custodial, excluded from Slowpost), remote content + RemoteAssets (fs/S3/memory; app/origin/CDN/
CloudFront), login.v2 contract + Go server (Apple, Google, phone, passkeys; HMAC identifiers; phone
moves immediately; fixed PRF input; race-free on Postgres), public `social` package, S1 large tests
(KMP client vs Kotlin, Go memory, Go SQLite — all green), KMP login.v2 client + iOS/Android/JS
passkey and secret-storage adapters.

Pending / external:
- Owner-only reads (branch `go/owner-only`): `social.AccessPolicy` makes keyspaces 1, 2, 8, 10 (account
  room) owner-only on Go; `AccountKeySource`/`ProfileKeySource` are the connector's `RoomReadAuthority`;
  S1 (c) asserts denial on Go. Merged. Needs a lockers release with the connector hook and the
  owner-read session wait (kitkit 6e18e84; local Fullhouse `lockers 0.1.22-fh.3dc366da93c77a90c925`); Fullhouse's own `LockersClient.create` needs
  `readAuthority` to talk to Go. Account switch clears the connector (S-l; branch `feat/account-clear`,
  kitkit f5622fe, local Fullhouse `lockers 0.1.22-fh.78fb16c2cf61c139d959`); needs a lockers release.
  Decisions (user): a new account is Ready only after its private room is locked; restore treats
  PERMISSION_DENIED as "no account" (nothing is persisted on that path).
- Done: login and content expiry run on `HostDeps.Owned`.
- ktcrypto 0.1.1 (AES-GCM AAD, HMAC, HKDF, Node RNG): local Fullhouse only; needs external release.
  Until then build with `-PfhWorkspace=…/.fh-worktrees/ktcrypto-aead-hkdf/.fh/dependencies.json
  -Dmaven.repo.local=…/.fh/maven`.
- protoc-gen-kt bytes redaction in `toString()` (branch `security/redact-bytes-tostring`): needs a
  generator release and Fullhouse `protocGenKt` pin bump.
- S3 content and avatars — merged (5ba7693), green on Kotlin / Go memory / Go SQLite: KMP RemoteAssets client + durable resumable uploader,
  `avatars-domain` (on-device metadata stripping, per-variant AES-GCM, disclosure in the signed
  profile Avatar, publish after finalize), socialtestd content flags, large tests on filesystem / S3 /
  CDN. Open: platform thumbnail generation, profile disclosures readable by anyone with the profile id
  (keyspace 3 is open), room avatars still legacy plaintext,
  no avatar watch use case, content keys visible in generated `toString()` until the redaction release.
- S4 relationships — merged: `RelationshipsLargeTest` on Kotlin, Go memory and Go SQLite; see
  `docs/go/relationships.md`. Fixed: contact mutations right after a restart were denied on Go
  (unattested read before the session opened); fixed in the connector (kitkit dafe17b: attested reads
  wait for a session). `AccountKeySource`/`ProfileKeySource` override `requiresAttestation` → true only
  for keyspaces 1, 2, 8, 10 and whole-room reads; the `ContactsManagerImpl` session wait is gone. The
  same fix ended the `FoundationLargeTest` flake on Go (about 1 run in 6 under load): the session
  stream drops for a few ms with RESOURCE_EXHAUSTED from ktbuf's 64-frame stream queues (client
  "RPC response queue is full", server "Too many pending RPC requests"), and an owner-only read in
  that gap went out unattested. Those drops still happen (about 17 per run); open for
  Lockers/ktbuf. Open: a block is client-only and does not stop the blocked
  profile reading public disclosures (needs audience-scoped encrypted disclosures); profile keys cannot
  rotate (the key is the identity); `rooms.createGroup` right after restart fails until profiles load.
- S5 slowpostd composition: waiting on the owner's review of the slowpostd plan.

## Release hold (2026-12-20)
Owner instruction: everything stays local-only (no pushes, tags or publishes for any repo) until every
open decision for ktcrypto, ktbuf, lockers and social is settled. The consolidated list is
`kitkit/docs/go/OPEN-DECISIONS.md`; Social's items are S-a … S-n there. Social builds lockers and
ktbuf from local checkouts (`go/go.mod` replaces; fh workspace for Kotlin). `ContactsManager.isLoaded`
is merged (server-confirmed contacts; start a `watchContacts` collector only after it turns true).

## Owner decisions (2026-12-20)
- S-a: merge go/social → main and tag the Go module `go/vX.Y.Z` (first `go/v0.1.0`) once the hold lifts.
- S-b recovery: add a user-held recovery code as a new unlock kind (non-custodial). Required before
  real private mail. Built on `feat/recovery-code` (local): login-v2.md §2.5 and §5.12.
- S-b/6 compromised account key removing methods: accepted for v1; notify other devices later.
- S-c login HMAC secret: deployment secret manager plus a sealed offline backup; rotate by version,
  re-hashing on next login.
- S-d/S-f: keep for v1 (profile id is the read capability; blocks are client-side). Future design: a
  public identifier only for connection establishment, then a separate profile per relationship
  with updates fanned out to it.
- S-e: no profile-key rotation (per-relationship profiles contain a compromise).
- S-g rooms Join: fix in Go only: expired code returns INVALID_CODE, an idempotent retry doesn't
  spend a use, expired codes are deleted lazily. Done in `go/internal/rooms` (branch
  `fix/rooms-join-go`); the Kotlin server is unchanged. See "Rooms Join" in `go/README.md`.
- S-h: do NOT release the protoc-gen-kt toString redaction; the generator stays agnostic to
  content. Keep secrets out of logs at the source instead (don't log these protos / wrap secret
  bytes in redacting types where they're handled).
- S-i uploads: bind each upload to a per-upload pseudonym (a client-held secret), not the account.
  Done on `feat/upload-pseudonym`: a per-asset secret, its commitment stored instead of an owner, the
  content Owner hook removed (see go/README.md, Remote content).
- S-j: Social with private data is Go-server only; the Kotlin server stays for existing Fullhouse use.
- S-k avatars: accepted for v1 as is.
- S-l: add a connector cache-clear API in Lockers for account switch. Adopted on `feat/account-clear`:
  sign-out clears the client before revoking the key, refuses while changes are unsent unless
  discarded, and a persisted marker finishes an interrupted sign-out on launch. Follow-ups on
  `feat/account-clear-followups` (kitkit 78de327): the clear waits for writes to settle, offline
  sign-out proceeds when nothing is pending, and launch recovery destroys the old server session.
- S-m: Fullhouse readAuthority waits until Fullhouse moves to the Go server.
- S-n: Social owns the owner-only keyspace list (keyspace 40 stays in it).
- Label 8 (Slowpost letters) is frozen.
- S-o: add Google sign-in on iOS; no Apple sign-in on Android.

# S4 Relationships

S4 acceptance (handoff 02): photo replacement reaches online recipients immediately and offline
recipients on reconnect; owner-only watches, separate activity membership, blocking and key
replacement are verified. All of it is client behaviour over lockers. The Go server contributes the
owner-only read policy (`social.AccessPolicy`) and live delivery. No Go code changed for S4.

Tests: `RelationshipsLargeTest` in `:avatars-domain` (it wires account, profiles, contacts, rooms and
avatars as an app does). Photo tests need RemoteAssets and run only on socialtestd (`jvmGoTest`,
`jvmGoSqliteTest`) with the filesystem adapter. The rest also run on the Kotlin server (`jvmTest`),
where the owner-only assertions are replaced by the Kotlin server's world-readable behaviour.

## Model as implemented

| Concept | Where | Who can read it |
|---|---|---|
| Friend / block | one `ContactRecord` per profile in the owner's account room, keyspace 10 | owner only on Go; world-readable on Kotlin |
| Profile disclosures, avatar locator and content keys | signed `Profile` locker in the profile room, keyspace 3 | anyone with the profile id |
| Activity membership | rooms: shared room key, roster (6), member profiles (7) | room members |

Contacts drive nothing else: no manager reads `ContactRecord` apart from `ContactsManager`.

## Acceptance items

- **Photo replacement.** A new revision is published after its variants are finalized. A connected
  contact's existing profile-room subscription delivers it live; the test requires that within 5 s
  of the owner seeing its own publish. An offline contact's `ProfilesManager` follows its cached
  profiles at `start` through the connector's snapshot watch, so the new revision arrives on
  reconnect without another `observe`, even when the connector's restored subscription accepted it
  before the manager started.
- **Owner-only watches.** Connector watches are whole-room subscriptions. On Go, a non-owner's
  `GetLocker` on keyspaces 1, 2, 8 and 10 returns `PERMISSION_DENIED` whether or not the locker
  exists. Its snapshots and live delivery leave those keyspaces out, including changes made after
  it subscribed. The owner's second device gets the same changes live.
- **Separate activity membership.** Friending grants no room membership. Joining a room creates no
  contact. Unfriending or blocking a member leaves that member in the room and able to write.
  Leaving a room leaves the contact list as it was.
- **Blocking.** A block lives in the owner's account room. It reaches the account's other devices
  live, survives a process restart, keeps an independent friend mark, and on Go the blocked
  profile cannot read it.
- **Key replacement.** A profile's key is its identity (the profile id), and contacts pin it. The
  model has no way to rotate it. What does get replaced is the avatar: each revision encrypts
  every variant under fresh random AES-256-GCM keys. The test checks that contacts decrypt the new
  revision, that the previous keys do not open it, and that a disclosure pairing the new asset with
  the old keys is rejected. An unapproved replacement fails closed. Another account cannot write
  the profile locker, even with a disclosure signed by its own key (the server rejects it as
  locked), and contacts keep only disclosures signed by the profile key.

## Decisions and divergences

- **A block is client-only, as handoff 02 specifies ("client-only friend and block semantics").**
  It does not stop the blocked profile from reading the blocker's later disclosures or new avatar
  revisions. Keyspace 3 is open, and the avatar's content keys travel inside the public
  disclosure. The test asserts this so the gap stays visible. Closing it needs audience-scoped
  encrypted disclosures: handoff 02's "encrypted disclosures to scoped write-only destinations",
  with recipient keys as in 03. That is a protocol design and was not started here. No client
  behaviour was attached to a block either, for example hiding the blocked profile, because no
  product rule specifies one.
- **Profile key rotation is not implemented.** Lockers supports lock-key ratchets
  (`LockKeySource.onRatcheted`), but the profile key is the identity. Rotating it means a new
  profile id, so contacts would have to re-verify through a trusted path, which is outside the
  current model. "Key replacement" is therefore checked as fresh avatar content keys plus
  fail-closed handling of unapproved keys.

## Bug fixed

`ContactsManagerImpl` mutations read the current record before writing. After a restart, the
account is Ready while the client is still offline. The connector attaches an owner attestation
only once its session is open, so a mutation made in that window sent an unattested `GetLocker`
for keyspace 10, and Go denied it. Mutations now wait for the connection. The regression test is
`a contact change made right after a restart is not denied`. The root cause is in the connector:
`OwnerReadAttestor` sends a read without attestation when there is no session. Any other early
read of an owner-only keyspace hits the same race and should be fixed there.

# Locker keyspace allocation

Keyspace numbers partition lockers within a room and are a **cross-repo allocation concern**:
two features sharing a number would collide in every room. Each feature declares its numbers in
its own `*Keyspaces.kt`; this file is the registry of who owns what. Claim a contiguous block
here before shipping a new feature.

| # | Owner (repo/module) | Constant | Room | Contents | Access (Go server) |
|---|---------------------|----------|------|----------|--------------------|
| 1 | social/account/domain | `AccountKeyspaces` | account | account state | **owner-only**: only the owner's devices read it (restore probes it with the key being restored); the account room is ROOM-locked to the account key, which every owner device holds |
| 2 | social/profiles/domain | `ProfileKeyspaces.PROFILE_SOURCE` | account | profile secrets (sealed profile private keys) | **owner-only**: read only by the owner's `MyProfilesManager`; covered by the account room's ROOM lock (account key) |
| 3 | social/profiles/domain | `ProfileKeyspaces.PROFILE` | profile | profile disclosures | open: other profiles read them (`ProfilesManager`, rooms member profiles) |
| 4 | social/rooms/domain | `RoomsKeyspaces.INBOX` | profile | sealed invites (unlocked, open writes) | open: unlocked, so no key could prove ownership and owner-only would deny everyone |
| 5 | social/rooms/domain | `RoomsKeyspaces.ROOM_INFO` | any | room info disclosures | open: read by every member and by invitees |
| 6 | social/rooms/domain | `RoomsKeyspaces.MEMBERSHIP` | any | member roster entries | open: read by every member |
| 7 | social/rooms/domain | `RoomsKeyspaces.MEMBER_PROFILES` | any | member profile associations | open: read by every member |
| 8 | social/rooms/domain | `RoomsKeyspaces.ACCOUNT_ROOMS` | account | synced room records (room keys) | **owner-only**: read only by the owner's `RoomsManager`; account room ROOM lock |
| 9 | social/messages/domain | `MessagesKeyspaces.MESSAGING` | any | one immutable signed locker per message; notifications accelerate discovery | open: shared room content |
| 10 | social/contacts/domain | `ContactsKeyspaces` | account | contact records | **owner-only**: read only by the owner's `ContactsManager`; account room ROOM lock |
| 11 | social/typing/domain | `TypingKeyspaces` | any | typing signals | open: shared room content |
| 12 | social/read-receipts/domain | `ReadReceiptsKeyspaces` | any | read pointers | open: shared room content |
| 13 | gwb/widgets-domain | `WidgetsKeyspaces.WIDGET_REGISTRY` | parent chat room | one `WidgetRef` per widget (locker id = widget id) | open: shared room content |
| 14 | gwb/widgets-domain | `WidgetsKeyspaces.WIDGET_INFO` | widget child room | `WidgetInfo` (child→parent link; marks widget rooms) | open: shared room content |
| 15 | gwb/widgets-domain | `WidgetsKeyspaces.WIDGET_BUNDLE` | widget child room | rendered `WidgetBundleState` | open: shared room content |
| 16 | gwb/widgets-domain | `WidgetsKeyspaces.WIDGET_DATA` | widget child room | `WidgetData` bundle | open: shared room content |
| 17 | gwb/widgets-domain | `WidgetsKeyspaces.WIDGET_STATE` | widget child room | generator `GenState` JSON | open: shared room content |
| 18 | gwb/widgets-domain | `WidgetsKeyspaces.WIDGET_KV` | widget child room | agent notes/counters (locker id = sha256(key)) | open: shared room content |
| 19 | gwb (reserved) | — | — | reserved for widgets growth | open |
| 20–39 | unallocated | | | | open |
| 40 | slowpost client (mail) | — | account | Slowpost mail state | **owner-only**: read only by the owner's Slowpost client; account room ROOM lock |
| 41 | slowpost client (friends) | — | rendezvous | Slowpost friend replies | open: both friends must read it; contents are sealed to the recipient's mailbox key |
| 42+ | unallocated | | | | open |

## Access (Go server)

The Go server serves **owner-only** keyspaces only to a session that proves, with an owner attestation,
that it holds the scope's effective lock key (the KEYSPACE lock, else the ROOM lock; a whole-room read
needs the ROOM lock). Everyone else gets `PERMISSION_DENIED` on reads of them, and whole-room reads,
snapshots and live delivery leave them out. The Kotlin server has no access policy: there every locker
is world-readable and the account room's secrets rely on their encryption. The policy is
`social.AccessPolicy` (`go/social/access.go`); `social.Extensions` always registers it, and hosts that
compose Social otherwise pass it to `lockers.Config.AccessPolicy`.

The policy sees only `(room, keyspace)`, so it is decided by keyspace number alone. That is safe because
1, 2, 8, 10 and 40 are used only in the account room. The room id can't decide it: account, profile, group
and derived child rooms are all public-keyed ids (key ‖ marker) and indistinguishable. **A keyspace
used in the account room must never be reused in any other room**, or it becomes unreadable there to
everyone but that room's lock holder.

Owner-only also needs a lock: an unlocked owner-only scope is denied to everyone, its owner included.
So a new account's room is locked before the account is Ready (`AccountManagerImpl`), and a restore
that is denied the account state has nothing to restore. Clients prove ownership through the
connector's `RoomReadAuthority`: `AccountKeySource` attests reads of its own account room with the
account key, and `ProfileKeySource` attests its profiles' content keyspace (3) with the profile key and
defers everything else to the account.

## Signed-content labels

Signature labels are separate from locker keyspaces: profile disclosure = 1, room-info disclosure = 2,
message = 3, read receipt = 4, typing = 5, direct invite = 6, login.v2 account authorization = 7
(`AccountAuthorization`, see `docs/go/login-v2.md`), Slowpost letter = 8 (signed with the sender's
profile key through `MyProfilesManager.sign`). Receipt and typing signatures bind the
claimed profile and room as well as the content; a shared room write key is not proof of authorship.

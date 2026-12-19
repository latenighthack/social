# Configured storage

Social managers accept a shared ktstore `Database`. Use `MessagesStorage.configuration(identity,
ProfilesStorage.definitions + RemoteContentStorage.definitions + RoomsStorage.definitions +
ConnectorStorage.definitions + hostDefinitions)`
before `createDatabase`. It adopts the historical V1 schema at V3, then partitions local drafts,
history and delivery queues by account at V4. For an existing host migration chain, append
`MessagesStorage.upgrade(previousConfiguration)` to the version that still contains the V1 message
stores. Its migration preserves payload bytes and all unrelated host stores.
Rooms keeps creates that haven't reached the server in `RoomsStorage.definitions`. A new host
includes them in its definitions; a host whose configuration already ships must instead wrap it in
`RoomsStorage.upgrade(previousConfiguration)`, which adds one version that creates the store
(adding definitions at an unchanged version fails to open existing databases).
Remote content's RemoteAssets upload queue and the avatars store follow the same rule: a new host
includes `RemoteContentStorage.definitions` and `AvatarsStorage.definitions`; a shipped host wraps its
configuration in `RemoteContentStorage.upgrade` (adds only the asset queue to the legacy one) and
`AvatarsStorage.upgrade`.
Open the database before preparing/starting managers. Each group also has a
configured in-memory test factory. Key/value stores keep their independent API.

Server hosts compose `LoginStorage.definitions` with lockers/application definitions.
`LoginServerExtensionFactory` declares these through the extension seam and uses
the shared database; standalone extension construction uses a configured login handle.

V1 definitions preserve physical names, payload codecs and index encodings. Version 3
adoption preserves the original protobuf bytes, reconstructs indexes and converts
legacy Android text blob keys to actual BLOB bindings. Optional legacy stores absent
from an installation are created. Frozen SQLite fixtures verify every owned store,
unknown fields, key lookups and reopen. Keep V1 contracts unchanged for future
migrations; introduce new definitions and consecutive version transitions instead.

## Membership and restart recovery

Join/create persist an encrypted membership intent before publishing room membership. A restart
repairs unfinished work without redeeming an invite again. Leave records a durable tombstone before
removing membership and completes cleanup before discarding its encrypted key. Continuous source
observation keeps other devices synchronized. Each message has its own durable locker; local outbox
and echo status are committed together. Bounded live windows retain full history in durable storage.
Room history uses a signed causal counter and stable id tie-breaker; wall-clock timestamps are for display.

Nonce and invite state must survive service reconstruction. `RoomsServiceStorage.upgrade` demonstrates
an explicit host migration for an already-opened V3 schema; do not silently append stores at V3.

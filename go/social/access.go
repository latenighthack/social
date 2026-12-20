package social

import (
	"context"

	"github.com/latenighthack/lockers/go/lockers"
)

// The account room's private keyspaces (docs/keyspaces.md, "Access (Go server)"), Social's own plus
// those consumers allocate in the account room. Each is used only inside
// the owner's account room, is covered by the account room's ROOM lock (the account key), and has
// no non-owner reader, so the Go host serves it only to sessions attesting with that key. Every
// other Social keyspace stays open: profile disclosures and room data are read by other profiles,
// and the unlocked rooms inbox has no key to attest with.
const (
	keyspaceAccountState   = 1  // account/domain AccountKeyspaces.ACCOUNT_STATE
	keyspaceProfileSecrets = 2  // profiles/domain ProfileKeyspaces.PROFILE_SOURCE
	keyspaceAccountRooms   = 8  // rooms/domain RoomsKeyspaces.ACCOUNT_ROOMS
	keyspaceContacts       = 10 // contacts/domain ContactsKeyspaces.CONTACTS
	keyspaceSlowpostMail   = 40 // slowpost client mail state, kept in the account room
)

// AccessPolicy is Social's owner-only read policy for a Lockers Go host: the account-room
// keyspaces 1, 2, 8, 10 and 40 are owner-only and everything else is open. It is decided from the
// keyspace alone (the room is not consulted): those numbers are allocated to the account room
// only, and account rooms are not distinguishable from other public-keyed rooms by id.
//
// Extensions always includes it; hosts that compose Social without Extensions can pass it to
// lockers.Config.AccessPolicy directly. The Kotlin server has no access policy and ignores it.
func AccessPolicy(_ []byte, keyspace int32) lockers.Access {
	switch keyspace {
	case keyspaceAccountState, keyspaceProfileSecrets, keyspaceAccountRooms, keyspaceContacts, keyspaceSlowpostMail:
		return lockers.AccessOwnerOnly
	}
	return lockers.AccessOpen
}

// accessExtension registers AccessPolicy on the host (lockers.AccessPolicyProvider).
type accessExtension struct{}

var _ lockers.AccessPolicyProvider = accessExtension{}

func (accessExtension) Name() string                                  { return "social-access" }
func (accessExtension) Migrations() []lockers.Migration               { return nil }
func (accessExtension) Register(lockers.Registrar) error              { return nil }
func (accessExtension) Start(context.Context, lockers.HostDeps) error { return nil }
func (accessExtension) Stop(context.Context) error                    { return nil }

func (accessExtension) AccessPolicy(room []byte, keyspace int32) lockers.Access {
	return AccessPolicy(room, keyspace)
}

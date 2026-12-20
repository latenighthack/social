package com.latenighthack.social.profiles.domain

import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.encode
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.common.v1.Secp256R1Key
import com.latenighthack.lockers.common.v1.Signature
import com.latenighthack.lockers.connector.LockKeySource
import com.latenighthack.lockers.connector.RoomReadAuthority

/**
 * The lock key source handed to the `LockersClient` once profiles are in play: profile-room
 * writes are signed by the matching profile key from [myProfiles]; everything else (notably the
 * account room, where profile sources live) falls back to the account's key source. A concrete
 * two-source chain — not a general registry.
 *
 * As the [RoomReadAuthority] it follows the same locks: reads of a profile's own content keyspace,
 * which only that keyspace's lock covers, are attested by the profile key, and everything else
 * goes to [fallback] when it is a read authority too (the account's key source is). A whole
 * profile room has no ROOM lock, so nothing can attest it.
 *
 * Which reads require an attestation is the account's policy (owner-only keyspaces 1, 2, 8 and 10
 * and whole-room reads), so it asks [fallback]; the profile keyspace it attests itself is open.
 */
class ProfileKeySource(
    private val myProfiles: MyProfilesManagerImpl,
    private val fallback: LockKeySource,
) : LockKeySource, RoomReadAuthority {

    override suspend fun writeKeyFor(roomId: RoomId, lockerId: LockerId): Secp256r1KeyPair? =
        myProfiles.writeKey(roomId, lockerId) ?: fallback.writeKeyFor(roomId, lockerId)

    override suspend fun attest(room: RoomId, keyspace: LockerKeyspace?, preimage: ByteArray): Signature? {
        if (keyspace?.value == ProfileKeyspaces.PROFILE.value) {
            myProfiles.writeKey(room, LockerId(ByteArray(0), keyspace))?.let { key ->
                return Signature(
                    publicKey = Secp256R1Key.PublicKey(key.publicKey.encode()),
                    signature = key.privateKey.sign(preimage),
                    signingVersion = 2,
                )
            }
        }
        return (fallback as? RoomReadAuthority)?.attest(room, keyspace, preimage)
    }

    override fun requiresAttestation(room: RoomId, keyspace: LockerKeyspace?): Boolean =
        (fallback as? RoomReadAuthority)?.requiresAttestation(room, keyspace) ?: false
}

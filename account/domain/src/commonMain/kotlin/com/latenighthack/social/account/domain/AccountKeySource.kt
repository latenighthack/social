package com.latenighthack.social.account.domain

import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.encode
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.common.v1.Secp256R1Key
import com.latenighthack.lockers.common.v1.Signature
import com.latenighthack.lockers.connector.AuthenticationKeySource
import com.latenighthack.lockers.connector.AuthenticationSessionGeneration
import com.latenighthack.lockers.connector.LockKeySource
import com.latenighthack.lockers.connector.RoomReadAuthority

/**
 * The account's key source for the `LockersClient`: it just forwards to its [account] for
 * key material and tells the account when the session is (re)generated or revoked. (Making
 * several key sources cooperate for different rooms is a later, separate concern.)
 *
 * As the [RoomReadAuthority] it proves ownership of the account room, which is ROOM-locked to the
 * account key, for any scope in it. The Go server serves the account room's keyspaces only to
 * that proof (docs/keyspaces.md); every other room's requests go out unchanged.
 *
 * Only the owner-only keyspaces (1, 2, 8 and 10, as in `go/social/access.go`) and whole-room reads,
 * which the server would answer with those keyspaces left out, require an attestation; the
 * connector holds those reads until the session is open. Open keyspaces are read at once.
 */
class AccountKeySource(
    private val account: AccountManagerImpl,
) : AuthenticationKeySource, AuthenticationSessionGeneration, LockKeySource, RoomReadAuthority {

    override val sessionGeneration get() = account.generation

    override suspend fun getSessionKeyPair(): Secp256r1KeyPair = account.sessionKeyPair()

    override suspend fun hasSessionKeyPair(): Boolean = account.hasSessionKey()

    override suspend fun generateSessionKeyPair() = account.regenerateSession()

    override suspend fun revokeKeys() = account.revokeSession()

    override suspend fun writeKeyFor(roomId: RoomId, lockerId: LockerId): Secp256r1KeyPair? =
        account.writeKey(roomId, lockerId)

    override suspend fun attest(room: RoomId, keyspace: LockerKeyspace?, preimage: ByteArray): Signature? =
        account.readKey(room)?.let { key ->
            Signature(
                publicKey = Secp256R1Key.PublicKey(key.publicKey.encode()),
                signature = key.privateKey.sign(preimage),
                signingVersion = 2,
            )
        }

    override fun requiresAttestation(room: RoomId, keyspace: LockerKeyspace?): Boolean =
        keyspace == null || keyspace.value in OWNER_ONLY_KEYSPACES

    private companion object {
        // Account state, profile secrets, account rooms, contacts and Slowpost mail state: see docs/keyspaces.md.
        val OWNER_ONLY_KEYSPACES = setOf(1L, 2L, 8L, 10L, 40L)
    }
}

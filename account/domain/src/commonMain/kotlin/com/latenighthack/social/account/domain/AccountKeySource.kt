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
}

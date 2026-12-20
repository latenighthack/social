package com.latenighthack.social.account.domain

import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.connector.StreamFatalError
import com.latenighthack.social.runtime.AccountSession
import com.latenighthack.social.runtime.DomainLifecycle
import kotlinx.coroutines.flow.StateFlow

/**
 * The account: the identity key, the public-key-locked "private room" it authors, and the
 * session over both. It owns the key material; [AccountKeySource] is the thin adapter that
 * hands that material to the `LockersClient`. Build the client from an [AccountKeySource]
 * wrapping this manager, then [start] the manager with that client.
 */
interface AccountManager : AccountSession {
    val lifecycle: StateFlow<Lifecycle>

    /** Begin driving the lifecycle over [lockers]. Idempotent; resumable after [stop]. */
    fun start(lockers: LockersClient)

    /** Stop driving the lifecycle. Resume with [start]. */
    fun stop()

    /** Create the identity if none exists; returns the 33-byte compressed account id. */
    suspend fun createAccount(): ByteArray

    /**
     * The account's private room derived from the locally persisted identity key, or null if no
     * key exists yet. Reads only local key storage — no connection or [Ready] state required — so
     * callers can address the account room opportunistically before the session connects.
     */
    suspend fun localAccountRoom(): RoomId?

    /**
     * Adopt [privateKey] as the identity and restore the account from its private room,
     * returning the 33-byte compressed account id. Throws [NoAccountToRestoreException] if the
     * room has no account state to restore, or [IllegalArgumentException] if the key is invalid.
     */
    suspend fun restoreAccount(privateKey: ByteArray): ByteArray

    /**
     * Sign out, clearing everything the lockers client cached for this account first.
     *
     * Unless [discardPendingChanges], it first waits (bounded) for the client to connect so pending
     * writes can flush. Then it stops [managers] and itself, clears the client it was started with
     * while the account key can still sign the server's session destroy, and revokes the key. A
     * marker persisted for the duration makes [finishInterruptedSignOut] complete a sign-out that
     * a crash interrupted.
     *
     * Throws [PendingChangesException] when writes could not flush (offline, or still in flight at
     * the bound): nothing was cleared, the account stays signed in and [managers] run again on the
     * same client. Ask the user, then call again with [discardPendingChanges] to drop those writes.
     *
     * On success the client is unusable: the host builds a new `LockersClient` on the same storage
     * and starts the managers on it. A manager that was never started has no client to clear; then
     * only the key is revoked.
     */
    suspend fun signOut(
        managers: Collection<DomainLifecycle> = emptyList(),
        discardPendingChanges: Boolean = false,
    ): SignOutResult

    /**
     * Finish a sign-out that a crash interrupted, before the host creates its client on
     * [database] and [connectorState]: wipes the connector's state for the old account and revokes
     * its key. Returns null when no sign-out was in progress. The server session cannot be destroyed
     * from here, so the result always reports it as not destroyed.
     */
    suspend fun finishInterruptedSignOut(database: Database, connectorState: KeyValueStore): SignOutResult?

    /**
     * Export the account's identity — its 33-byte compressed account id and its raw private key — so
     * a custodial login service can hold it on the user's behalf (see the login feature). This is the
     * only path that surfaces the private key outside the account; it is otherwise handed only to the
     * lockers client via [AccountKeySource]. Throws if no identity exists yet.
     */
    suspend fun exportIdentity(): Identity

    /** Encrypt account-owned secret material with a key bound to its record context. */
    suspend fun protectSecret(context: String, plaintext: ByteArray): ByteArray

    /** Decrypt account-owned material; authentication failure throws. */
    suspend fun unprotectSecret(context: String, ciphertext: ByteArray): ByteArray

    /** An account's identity secret: its account id paired with the raw private key that backs it. */
    class Identity(val accountId: ByteArray, val privateKey: ByteArray) {
        override fun toString(): String = "Identity(redacted)"
    }

    /**
     * A completed sign-out. When [serverSessionDestroyed] is false (offline or timed out) the session
     * was revoked on this device only: the server keeps it, and any push registration it carries,
     * until it expires, so the host should rotate its push token.
     */
    data class SignOutResult(val serverSessionDestroyed: Boolean)

    /**
     * Thrown by [signOut] when writes have not reached the server: the client stayed [offline]
     * throughout the bounded wait, or the connector still counted [inFlightWrites] caller writes or
     * [unresolvedWrites] ratchet writes. Nothing was cleared and the account stays signed in.
     */
    class PendingChangesException(
        val offline: Boolean,
        val inFlightWrites: Int,
        val unresolvedWrites: Int,
        cause: Throwable? = null,
    ) : IllegalStateException(
        if (offline) "sign-out refused: offline, so pending changes cannot be confirmed as sent"
        else "sign-out refused: $inFlightWrites write(s) in flight, $unresolvedWrites unresolved",
        cause,
    )

    /** The observable account state. */
    sealed interface Lifecycle {
        /** No key yet — offer to create an account. */
        data object NoAccount : Lifecycle

        /** A key exists; the session is opening or reconnecting. */
        @Deprecated("no longer emitted: a present key now goes straight to Ready (offline-first); observe the client's isConnected for connectivity")
        data object Connecting : Lifecycle

        /**
         * A key exists; account id and private room are derived locally, so a persisted or
         * restored identity is emitted with or without a connection (cached state serves reads
         * offline). The private room's server-side lock/init runs on the first connected tick; a
         * newly created identity, whose room does not exist yet, is Ready only once that succeeds.
         */
        data class Ready(val accountId: ByteArray, val privateRoom: RoomId) : Lifecycle

        /** A terminal session failure (key rejected, upgrade required). */
        data class Fatal(val error: StreamFatalError) : Lifecycle

        /** The account was signed out (key revoked). */
        data object SignedOut : Lifecycle
    }
}

/** Thrown by [AccountManager.restoreAccount] when the key's private room holds no account state. */
class NoAccountToRestoreException(
    message: String = "no account state in the private room to restore",
) : Exception(message)

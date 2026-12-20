package com.latenighthack.social.example

import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.account.domain.AccountManager.SignOutResult
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.withContext

/**
 * The database must be composed and opened by the host before calling this function. A sign-out
 * that a crash interrupted is finished first, destroying the old server session when the server is
 * reachable; a host that registers push tokens rotates its token when that result reports
 * `serverSessionDestroyed == false`.
 */
suspend fun SocialComponent.startSocial(connectorState: KeyValueStore, version: Version): LockersClient {
    account.finishInterruptedSignOut(database, connectorState, rpcClient)
    lifecycles.forEach { it.prepare() }
    return startManagers(connectorState, version)
}

/**
 * Signs the account out (see [AccountManager.signOut]), which clears the client from [startSocial],
 * then builds the next account's client on the same storage and starts the managers on it. Throws
 * [AccountManager.PendingChangesException], with the current client still running, if changes have
 * not reached the server; call again with [discardPendingChanges] once the user agrees to drop them.
 */
suspend fun SocialComponent.signOutSocial(
    connectorState: KeyValueStore,
    version: Version,
    discardPendingChanges: Boolean = false,
): Pair<SignOutResult, LockersClient> {
    val result = account.signOut(lifecycles, discardPendingChanges)
    return result to startManagers(connectorState, version)
}

/** Stop children before closing connector resources; the host closes database and HTTP later. */
suspend fun SocialComponent.stopSocial(client: LockersClient) {
    lifecycles.forEach { it.stop() }
    lifecycles.forEach { it.stopAndJoin() }
    tasks.cancel()
    client.close()
}

@Suppress("TooGenericExceptionCaught") // Release constructed resources on every startup failure, then rethrow.
private suspend fun SocialComponent.startManagers(connectorState: KeyValueStore, version: Version): LockersClient {
    val client = LockersClient.create(
        rpcClient = rpcClient, database = database, keyValueStore = connectorState,
        keySource = authenticationKeySource, appVersion = version, lockKeySource = lockKeySource,
        readAuthority = readAuthority,
    )
    try {
        lifecycles.forEach { it.start(client) }
        return client
    } catch (failure: Throwable) {
        withContext(NonCancellable) { stopSocial(client) }
        throw failure
    }
}

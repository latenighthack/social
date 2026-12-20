package com.latenighthack.social.account.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.ktstore.TransactionMode
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.domain.AccountManager.SignOutResult
import com.latenighthack.social.largetest.runSocialServerTest
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import kotlin.random.Random
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull
import kotlin.test.assertTrue

/** A sign-out that a crash interrupted is finished on the next launch, before any client is built. */
class InterruptedSignOutTest {

    /** What survives a process: the account's keys, the connector's keys and the host database. */
    private class Storage {
        val accountKeys = KeyValueStore(InMemoryKeyValueStoreDelegate())
        val connectorState = KeyValueStore(InMemoryKeyValueStoreDelegate())
        val database = Database(
            ConnectorStorage.configuration("interrupted-sign-out-${Random.nextLong()}", emptyList()),
            InMemoryStoreDelegate(),
        )

        suspend fun connectorRows(): Int {
            val stores = ConnectorStorage.definitions.map { it.storeName }.toSet()
            return database.transaction(stores, TransactionMode.READ_ONLY) { stores.sumOf { getAll(it).size } }
        }
    }

    private suspend fun client(rpc: RpcClient, storage: Storage, account: AccountManagerImpl): LockersClient {
        val keys = AccountKeySource(account)
        return LockersClient.create(
            rpcClient = rpc, database = storage.database, keyValueStore = storage.connectorState,
            keySource = keys, appVersion = Version(0, 0, 1), lockKeySource = keys, readAuthority = keys,
        )
    }

    /** Signs in a new account whose private room is cached, then returns its running client. */
    private suspend fun signedIn(rpc: RpcClient, storage: Storage): Pair<AccountManagerImpl, LockersClient> {
        val account = AccountManagerImpl(storage.accountKeys)
        val lockers = client(rpc, storage, account)
        account.start(lockers)
        account.createAccount()
        realTime { account.lifecycle.first { it is Lifecycle.Ready } }
        assertTrue(storage.connectorRows() > 0)
        return account to lockers
    }

    /** The next launch: recovery runs before the host builds its client. */
    private suspend fun relaunch(rpc: RpcClient, storage: Storage) {
        val account = AccountManagerImpl(storage.accountKeys)
        assertEquals(SignOutResult(serverSessionDestroyed = false), account.finishInterruptedSignOut(storage.database, storage.connectorState))
        assertNull(account.localAccountRoom(), "the old account key was revoked")
        assertEquals(0, storage.connectorRows())
        assertNull(storage.accountKeys.get(AccountManagerImpl.SIGN_OUT_PENDING_KEY, ::rawBytes))
        // Nothing is pending any more.
        assertNull(account.finishInterruptedSignOut(storage.database, storage.connectorState))

        val lockers = client(rpc, storage, account)
        account.start(lockers)
        assertEquals(Lifecycle.NoAccount, account.lifecycle.value)
        assertEquals(emptyList(), lockers.getAllKnownLockers())
        account.stop()
        lockers.closeAndJoin()
    }

    @Test(timeout = 60_000)
    fun `a crash between the client clear and the key revocation is finished on the next launch`() =
        runSocialServerTest { server ->
            val storage = Storage()
            val (account, lockers) = signedIn(server.rpcClient, storage)

            // Sign-out recorded its intent and cleared the client, then the process died.
            account.stop()
            storage.accountKeys.save(AccountManagerImpl.SIGN_OUT_PENDING_KEY, byteArrayOf(1), ::rawBytes)
            realTime { lockers.clearForAccountSwitch() }

            relaunch(server.rpcClient, storage)
        }

    @Test(timeout = 60_000)
    fun `a crash before the client clear is finished from storage on the next launch`() =
        runSocialServerTest { server ->
            val storage = Storage()
            val (account, lockers) = signedIn(server.rpcClient, storage)

            // Sign-out recorded its intent, then the process died with the old account's cache intact.
            account.stop()
            storage.accountKeys.save(AccountManagerImpl.SIGN_OUT_PENDING_KEY, byteArrayOf(1), ::rawBytes)
            lockers.closeAndJoin()

            relaunch(server.rpcClient, storage)
        }

    private companion object {
        fun rawBytes(bytes: ByteArray): ByteArray = bytes

        suspend fun <T> realTime(block: suspend () -> T): T = withContext(Dispatchers.Default) { withTimeout(15_000) { block() } }
    }
}

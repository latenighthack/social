package com.latenighthack.social.account.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.ktstore.KeyValueStoreDelegate
import com.latenighthack.ktstore.TransactionMode
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.domain.AccountManager.SignOutResult
import com.latenighthack.social.account.v1.AccountRecord
import com.latenighthack.social.account.v1.toByteArray
import com.latenighthack.social.largetest.runSocialServerTest
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import kotlin.random.Random
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFails
import kotlin.test.assertFalse
import kotlin.test.assertNull
import kotlin.test.assertTrue

/** A sign-out that a crash interrupted is finished on the next launch, before any client is built. */
class InterruptedSignOutTest {

    /** Account keys whose next delete of [crashOnDelete] fails, like a process death at that point. */
    private class CrashingKeyValues(private val source: KeyValueStoreDelegate = InMemoryKeyValueStoreDelegate()) :
        KeyValueStoreDelegate by source {
        @Volatile var crashOnDelete: String? = null
        override suspend fun deleteItem(key: String) {
            if (key == crashOnDelete) { crashOnDelete = null; error("simulated crash") }
            source.deleteItem(key)
        }
    }

    /** What survives a process: the account's keys, the connector's keys and the host database. */
    private class Storage {
        val accountKeyValues = CrashingKeyValues()
        val accountKeys = KeyValueStore(accountKeyValues)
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

    /** The old account's key and its server session, as the connector persisted it for reopening. */
    private class OldSession(val privateKey: ByteArray, val sessionId: ByteArray, val keyValues: Map<String, ByteArray>)

    private suspend fun oldSession(storage: Storage, account: AccountManagerImpl, lockers: LockersClient): OldSession {
        val sessionId = requireNotNull(realTime { lockers.sessionId.first { it != null } }).rawValue
        return OldSession(
            account.exportIdentity().privateKey,
            sessionId,
            SESSION_KEYS.associateWith { requireNotNull(storage.connectorState.get(it, ::rawBytes)).copyOf() },
        )
    }

    /**
     * Opens a client on fresh storage seeded with [old]'s session and key. It reopens the same session
     * while the server keeps it; once the server destroyed it, the client gets a different one.
     */
    private suspend fun reopensSameSession(rpc: RpcClient, old: OldSession): Boolean {
        val probeStorage = Storage()
        old.keyValues.forEach { (key, value) -> probeStorage.connectorState.save(key, value, ::rawBytes) }
        probeStorage.accountKeys.save(
            AccountManagerImpl.ACCOUNT_RECORD_KEY, AccountRecord { privateKey = old.privateKey }, AccountRecord::toByteArray,
        )
        val probe = client(rpc, probeStorage, AccountManagerImpl(probeStorage.accountKeys))
        try {
            realTime { probe.awaitConnected() }
            return requireNotNull(probe.sessionId.value).rawValue.contentEquals(old.sessionId)
        } finally {
            probe.closeAndJoin()
        }
    }

    /** The next launch: recovery runs before the host builds its client. */
    private suspend fun relaunch(rpc: RpcClient, storage: Storage) {
        val account = AccountManagerImpl(storage.accountKeys)
        assertEquals(
            SignOutResult(serverSessionDestroyed = true),
            realTime { account.finishInterruptedSignOut(storage.database, storage.connectorState, rpc) },
        )
        assertNull(account.localAccountRoom(), "the old account key was revoked")
        assertEquals(0, storage.connectorRows())
        assertNull(storage.accountKeys.get(AccountManagerImpl.SIGN_OUT_PENDING_KEY, ::rawBytes))
        // Nothing is pending any more.
        assertNull(account.finishInterruptedSignOut(storage.database, storage.connectorState, rpc))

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
            val old = oldSession(storage, account, lockers)

            // Sign-out cleared the client, which destroyed the server session, then the process died
            // as it revoked the key.
            storage.accountKeyValues.crashOnDelete = AccountManagerImpl.ACCOUNT_RECORD_KEY
            assertFails { realTime { account.signOut() } }
            assertEquals(0, storage.connectorRows())

            relaunch(server.rpcClient, storage)
            assertFalse(reopensSameSession(server.rpcClient, old), "the old session is gone from the server")
        }

    @Test(timeout = 60_000)
    fun `a crash before the client clear is finished from storage on the next launch`() =
        runSocialServerTest { server ->
            val storage = Storage()
            val (account, lockers) = signedIn(server.rpcClient, storage)
            val old = oldSession(storage, account, lockers)

            // Sign-out recorded its intent, then the process died with the old account's cache intact.
            account.stop()
            storage.accountKeys.save(AccountManagerImpl.SIGN_OUT_PENDING_KEY, byteArrayOf(1), ::rawBytes)
            lockers.closeAndJoin()

            // Recovery destroys the session the connector still records.
            relaunch(server.rpcClient, storage)
            assertFalse(reopensSameSession(server.rpcClient, old), "the old session is gone from the server")
        }

    private companion object {
        /** The connector keys that let a client reopen its session. */
        val SESSION_KEYS = listOf("session_id", "next_sequence_bytes")

        fun rawBytes(bytes: ByteArray): ByteArray = bytes

        suspend fun <T> realTime(block: suspend () -> T): T = withContext(Dispatchers.Default) { withTimeout(15_000) { block() } }
    }
}

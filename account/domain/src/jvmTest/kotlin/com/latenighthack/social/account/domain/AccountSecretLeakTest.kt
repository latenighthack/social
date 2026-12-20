package com.latenighthack.social.account.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.largetest.SecretLeakGuard
import com.latenighthack.social.largetest.runSocialServerTest
import com.latenighthack.social.observability.observedBy
import kotlinx.coroutines.flow.first
import kotlin.test.Test

/** The account private key never reaches telemetry, stdout/stderr or an error or state's text. */
class AccountSecretLeakTest {
    private class Device(val account: AccountManagerImpl, val lockers: LockersClient)

    private suspend fun device(rpc: RpcClient, guard: SecretLeakGuard): Device {
        val account = AccountManagerImpl(KeyValueStore(InMemoryKeyValueStoreDelegate())).observedBy(guard.telemetry)
        val keys = AccountKeySource(account)
        val lockers = LockersClient.create(
            rpcClient = rpc,
            database = Database(ConnectorStorage.configuration("leak-account-${kotlin.random.Random.nextLong()}", emptyList()), InMemoryStoreDelegate()),
            keyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
            keySource = keys, appVersion = Version(0, 0, 1), lockKeySource = keys, readAuthority = keys,
        )
        account.start(lockers)
        return Device(account, lockers)
    }

    @Test(timeout = 60_000)
    fun `create, export, restore and sign out keep the private key out of captured text`() = runSocialServerTest { server ->
        val guard = SecretLeakGuard()
        val first = device(server.rpcClient, guard)
        guard.run {
            first.account.createAccount()
            first.account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
        }
        val identity = first.account.exportIdentity()
        guard.secret("account private key", identity.privateKey)
        guard.observe(identity, first.account.lifecycle.value)

        val second = device(server.rpcClient, guard)
        guard.run {
            second.account.restoreAccount(identity.privateKey)
            second.account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
        }
        guard.observe(second.account.exportIdentity(), second.account.lifecycle.value)
        // Failure paths carry their message and stack into the captured text.
        guard.failure { second.account.restoreAccount(identity.privateKey) }
        val third = device(server.rpcClient, guard)
        guard.failure { third.account.restoreAccount(ByteArray(32) { 1 }) }
        guard.run { second.account.signOut() }
        guard.observe(second.account.lifecycle.value)

        guard.assertClean()
        listOf(first, second, third).forEach { it.account.stop(); it.lockers.close() }
    }
}

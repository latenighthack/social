package com.latenighthack.social.login.v2.usecase

import com.latenighthack.ktbuf.test.server.runTestWithServer
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.server.attachTestServices
import com.latenighthack.lockers.server.rpcClient
import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.social.account.domain.AccountKeySource
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.domain.AccountManagerImpl
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Enrollment
import com.latenighthack.social.login.v2.domain.LoginV2Manager.RecoveryCodeResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.State
import com.latenighthack.social.login.v2.domain.LoginV2ManagerImpl
import com.latenighthack.social.login.v2.testing.FakeLoginPlatform
import com.latenighthack.social.login.v2.testing.FakeLoginServer
import com.latenighthack.social.login.v2.testing.FakePasskeys
import com.latenighthack.social.runtime.DomainLifecycle
import io.ktor.server.application.Application
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import kotlin.random.Random
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertIs
import kotlin.test.assertTrue

/** Sign-in over a real in-process Lockers server, with the fake login.v2 server for login. */
class SignInUseCaseTest {
    private val login = FakeLoginServer()
    private val passkeys = FakePasskeys()
    private val synced = mutableMapOf<String, ByteArray>()

    private class RecordingLifecycle : DomainLifecycle {
        val calls = mutableListOf<String>()
        override suspend fun prepare() { calls += "prepare" }
        override fun start(lockers: LockersClient) { calls += "start" }
        override fun stop() { calls += "stop" }
        override suspend fun stopAndJoin() { calls += "stopAndJoin" }
    }

    private inner class Device(val account: AccountManagerImpl, val lockers: LockersClient) {
        val loginManager = LoginV2ManagerImpl(login, FakeLoginPlatform(passkeys, synced), KeyValueStore(InMemoryKeyValueStoreDelegate()), login.audience)
        val feature = RecordingLifecycle()
        val signIn = SignInUseCase(loginManager, account, setOf(account, loginManager, feature))
        val create = CreateLoginAccountUseCase(loginManager, account)

        init { account.start(lockers) }

        /** A new account, enrolled with [phone], whose private room exists on the server. */
        suspend fun createWithPhone(phone: String): ByteArray {
            val needs = assertIs<Authentication.NeedsBinding>(loginManager.verifyPhoneCode(phone, "US", FakeLoginServer.PHONE_CODE))
            assertIs<Enrollment.Enrolled>(create.create(needs.ticket))
            val ready = realTime { account.lifecycle.first { it is Lifecycle.Ready } } as Lifecycle.Ready
            awaitRoom()
            return ready.accountId
        }

        /** Restore needs the AccountState locker that the connected tick writes into the private room. */
        suspend fun awaitRoom() = realTime {
            val keyspace = LockerKeyspace { value = 1L }
            val state = lockers.typed(keyspace, ::identity, ::identity)
            val room = checkNotNull(account.localAccountRoom())
            while (state.getLocker(room, LockerId(ByteArray(32), keyspace)) == null) delay(50)
        }
    }

    private suspend fun device(rpcClient: RpcClient): Device {
        val account = AccountManagerImpl(KeyValueStore(InMemoryKeyValueStoreDelegate()))
        val keySource = AccountKeySource(account)
        val lockers = LockersClient.create(
            rpcClient = rpcClient,
            database = Database(ConnectorStorage.configuration("login-v2-${Random.nextLong()}", emptyList()), InMemoryStoreDelegate()),
            keyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
            keySource = keySource,
            appVersion = Version(0, 0, 1),
            lockKeySource = keySource,
            readAuthority = keySource,
        )
        return Device(account, lockers)
    }

    @Test(timeout = 60_000)
    fun signingInAsAnotherAccountSwitchesTheDevice() = runTestWithServer(Application::attachTestServices) { server, _ ->
        val other = device(server.rpcClient)
        val otherId = other.createWithPhone("+15555550111")

        val device = device(server.rpcClient)
        val mineId = device.createWithPhone("+15555550122")
        assertTrue(!mineId.contentEquals(otherId))

        val unlocked = assertIs<Authentication.Unlocked>(device.loginManager.verifyPhoneCode("+15555550111", "US", FakeLoginServer.PHONE_CODE))
        val result = assertIs<SignInResult.SignedIn>(device.signIn.signIn(unlocked, device.lockers))
        assertTrue(result.switched)
        assertContentEquals(otherId, device.account.exportIdentity().accountId)
        val ready = realTime { device.account.lifecycle.first { it is Lifecycle.Ready && it.accountId.contentEquals(otherId) } }
        assertIs<Lifecycle.Ready>(ready)
        assertContentEquals(otherId, assertIs<State.Unlocked>(device.loginManager.state.value).accountId)
        assertEquals(listOf("stop", "stopAndJoin", "prepare", "start"), device.feature.calls)

        device.lockers.close()
        other.lockers.close()
    }

    @Test(timeout = 60_000)
    fun signingInAsTheSameAccountOnlyAdopts() = runTestWithServer(Application::attachTestServices) { server, _ ->
        val device = device(server.rpcClient)
        val id = device.createWithPhone("+15555550133")
        device.loginManager.forget()
        val unlocked = assertIs<Authentication.Unlocked>(device.loginManager.verifyPhoneCode("+15555550133", "US", FakeLoginServer.PHONE_CODE))
        val result = assertIs<SignInResult.SignedIn>(device.signIn.signIn(unlocked, device.lockers))
        assertEquals(false, result.switched)
        assertContentEquals(id, assertIs<State.Unlocked>(device.loginManager.state.value).accountId)
        assertTrue(device.feature.calls.isEmpty())
        device.lockers.close()
    }

    @Test(timeout = 60_000)
    fun theRecoveryCodeSignsInOnANewDevice() = runTestWithServer(Application::attachTestServices) { server, _ ->
        val original = device(server.rpcClient)
        val id = original.createWithPhone("+15555550144")
        val watch = WatchRecoveryCodeUseCase(original.loginManager)
        assertEquals(false, watch.watch().first())
        val code = assertIs<RecoveryCodeResult.Created>(CreateRecoveryCodeUseCase(original.loginManager).create()).code
        assertEquals(true, watch.watch().first())

        val fresh = device(server.rpcClient)
        val recover = RecoverWithCodeUseCase(fresh.loginManager, fresh.signIn)
        val wrong = assertIs<SignInResult.Refused>(recover.recover(code.reversed(), fresh.lockers))
        assertEquals(LoginResult.LOGIN_RESULT_INVALID, wrong.result)
        assertEquals(State.NoAccount, fresh.loginManager.state.value)

        val result = assertIs<SignInResult.SignedIn>(recover.recover(code, fresh.lockers))
        assertContentEquals(id, result.accountId)
        assertContentEquals(id, fresh.account.exportIdentity().accountId)
        assertContentEquals(id, assertIs<State.Unlocked>(fresh.loginManager.state.value).accountId)

        assertEquals(LoginResult.LOGIN_RESULT_OK, RemoveRecoveryCodeUseCase(original.loginManager).remove())
        assertEquals(false, watch.watch().first())
        assertIs<SignInResult.Refused>(RecoverWithCodeUseCase(original.loginManager, original.signIn).recover(code, original.lockers))
        original.lockers.close()
        fresh.lockers.close()
    }
}

private fun identity(bytes: ByteArray): ByteArray = bytes

/** Waits on real servers need wall-clock time, not runTest's virtual time. */
private suspend fun <T> realTime(block: suspend () -> T): T = withContext(Dispatchers.Default) { withTimeout(15_000) { block() } }

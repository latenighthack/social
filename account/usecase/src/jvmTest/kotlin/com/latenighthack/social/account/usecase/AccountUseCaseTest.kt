package com.latenighthack.social.account.usecase

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.runtime.DomainLifecycle
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.test.runTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertIs
import kotlin.test.assertTrue

/** The use cases are thin wrappers, so they're tested against a fake of the concept. */
private class FakeAccountManager : AccountManager {
    override val owner = MutableStateFlow<String?>(null)
    override suspend fun protectSecret(context: String, plaintext: ByteArray): ByteArray = error("unused in this fake")
    override suspend fun unprotectSecret(context: String, ciphertext: ByteArray): ByteArray = error("unused in this fake")
    var hasAccount = false
        private set

    override val lifecycle: StateFlow<AccountManager.Lifecycle> =
        MutableStateFlow(AccountManager.Lifecycle.NoAccount)

    override fun start(lockers: LockersClient) {}
    override fun stop() {}
    override suspend fun createAccount(): ByteArray { hasAccount = true; return ByteArray(33) }
    override suspend fun localAccountRoom(): RoomId? = null
    override suspend fun restoreAccount(privateKey: ByteArray): ByteArray { hasAccount = true; return ByteArray(33) }
    var pendingChanges = false
    override suspend fun signOut(
        managers: Collection<DomainLifecycle>,
        discardPendingChanges: Boolean,
    ): AccountManager.SignOutResult {
        if (pendingChanges && !discardPendingChanges) throw AccountManager.PendingChangesException(true, 0, 0)
        hasAccount = false
        return AccountManager.SignOutResult(serverSessionDestroyed = !pendingChanges)
    }
    override suspend fun finishInterruptedSignOut(database: Database, connectorState: KeyValueStore, rpcClient: RpcClient) =
        null
    override suspend fun exportIdentity(): AccountManager.Identity =
        AccountManager.Identity(ByteArray(33), ByteArray(32))
}

class AccountUseCaseTest {

    @Test
    fun `create account then sign out`() = runTest {
        val manager = FakeAccountManager()

        val created = CreateAccountUseCase(manager).create()
        assertIs<AccountResult.Ready>(created)
        assertEquals(33, created.accountId.size)
        assertTrue(manager.hasAccount)

        val signedOut = SignOutUseCase(manager, emptySet()).signOut()
        assertEquals(AccountResult.SignedOut(serverSessionDestroyed = true), signedOut)
        assertFalse(manager.hasAccount)
    }

    @Test
    fun `pending changes keep the account until the user chooses to discard them`() = runTest {
        val manager = FakeAccountManager()
        CreateAccountUseCase(manager).create()
        manager.pendingChanges = true
        val signOut = SignOutUseCase(manager, emptySet())

        assertEquals(AccountResult.PendingChanges, signOut.signOut())
        assertTrue(manager.hasAccount)

        assertEquals(AccountResult.SignedOut(serverSessionDestroyed = false), signOut.signOut(discardPendingChanges = true))
        assertFalse(manager.hasAccount)
    }
}

package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.generate
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.social.login.v2.CreateAccountRequest
import com.latenighthack.social.login.v2.FinishPasskeyAssertionRequest
import com.latenighthack.social.login.v2.FinishPasskeyRegistrationRequest
import com.latenighthack.social.login.v2.Keyring
import com.latenighthack.social.login.v2.KeyringEnvelope
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.MethodKind
import com.latenighthack.social.login.v2.RemoveMethodRequest
import com.latenighthack.social.login.v2.SetRecoveryCodeRequest
import com.latenighthack.social.login.v2.UnlockKind
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Enrollment
import com.latenighthack.social.login.v2.domain.LoginV2Manager.KeyringResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.RecoveryCodeResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.State
import com.latenighthack.social.login.v2.platform.PrfOutput
import com.latenighthack.social.login.v2.testing.FakeLoginPlatform
import com.latenighthack.social.login.v2.testing.FakeLoginServer
import com.latenighthack.social.login.v2.testing.FakePasskeys
import kotlinx.coroutines.test.runTest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertIs
import kotlin.test.assertTrue

class LoginV2ManagerTest {
    private val server = FakeLoginServer()
    private val passkeys = FakePasskeys()
    private val synced = mutableMapOf<String, ByteArray>()

    private inner class Device(
        val platform: FakeLoginPlatform = FakeLoginPlatform(passkeys, synced),
        val store: KeyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
    ) {
        val manager = LoginV2ManagerImpl(server, platform, store, server.audience)

        /** The same device after an app restart: same storage, fresh manager. */
        fun restarted() = Device(platform, store)
    }

    private suspend fun Device.createWithPhone(number: String = "+15555550101"): ByteArray {
        val needs = assertIs<Authentication.NeedsBinding>(manager.verifyPhoneCode(number, "US", FakeLoginServer.PHONE_CODE))
        val key = Secp256r1KeyPair.generate()
        assertIs<Enrollment.Enrolled>(manager.createAccount(needs.ticket, key.privateKey.encode()))
        return key.publicKey.encode()
    }

    private fun Device.keyring(): Keyring = assertIs<State.Unlocked>(manager.state.value).keyring

    @Test
    fun createAccountSendsOnlyCiphertextAndUnlocksLocally() = runTest {
        val device = Device()
        val accountId = device.createWithPhone()

        val state = assertIs<State.Unlocked>(device.manager.state.value)
        assertContentEquals(accountId, state.accountId)
        assertEquals(1L, state.revision)
        assertEquals(listOf("mailbox", "archive", "private-state"), state.keyring.secrets.map { it.purpose })
        val envelope = server.envelope(accountId)!!
        assertEquals(1L, envelope.revision)
        assertEquals(listOf(UnlockKind.UNLOCK_KIND_PLATFORM_SECRET), server.wrappers(accountId).map { it.kind })

        // Nothing the server received contains the account key, the root or the platform secret.
        val root = device.manager.session!!.root
        val secrets = listOf(state.keyring.accountPrivateKey, root) + synced.values
        val sent = server.requests.filterIsInstance<CreateAccountRequest>().single()
        val wire = sent.authorization!!.content + sent.bindTicket
        for (secret in secrets) assertFalse(wire.containsRun(secret))
    }

    @Test
    fun newDeviceRestoresWithTheSyncedPlatformSecret() = runTest {
        val first = Device()
        val accountId = first.createWithPhone()

        val second = Device(platform = FakeLoginPlatform(passkeys, synced))
        val unlocked = assertIs<Authentication.Unlocked>(second.manager.verifyPhoneCode("+15555550101", "US", FakeLoginServer.PHONE_CODE))
        assertContentEquals(accountId, unlocked.accountId)
        assertContentEquals(first.keyring().accountPrivateKey, unlocked.accountPrivateKey)
        assertEquals(State.NoAccount, second.manager.state.value, "authentication alone never adopts")
        second.manager.adopt(unlocked)
        assertEquals(first.keyring(), second.keyring())
    }

    @Test
    fun aDeviceWithoutASecretIsLockedAndKeepsNothing() = runTest {
        Device().createWithPhone()
        val stranger = Device(platform = FakeLoginPlatform(FakePasskeys(), mutableMapOf()))
        val locked = assertIs<Authentication.Locked>(stranger.manager.verifyPhoneCode("+15555550101", "US", FakeLoginServer.PHONE_CODE))
        assertTrue(locked.ticket != null, "a proven phone number gets a ticket")
        assertEquals(State.NoAccount, stranger.manager.state.value)
    }

    @Test
    fun passkeyAccountRestoresOnANewDeviceInOnePrompt() = runTest {
        val first = Device(platform = FakeLoginPlatform(passkeys, mutableMapOf(), canStoreSecrets = false))
        val needs = assertIs<Authentication.NeedsBinding>(first.manager.registerPasskey("Alice's phone"))
        val key = Secp256r1KeyPair.generate()
        val enrolled = assertIs<Enrollment.Enrolled>(first.manager.createAccount(needs.ticket, key.privateKey.encode()))
        assertEquals(true, enrolled.passkeyUnlock)
        assertEquals(listOf(UnlockKind.UNLOCK_KIND_PASSKEY_PRF), server.wrappers(key.publicKey.encode()).map { it.kind })

        val prompts = passkeys.prompts
        val second = Device(platform = FakeLoginPlatform(passkeys, mutableMapOf()))
        val unlocked = assertIs<Authentication.Unlocked>(second.manager.assertPasskey())
        assertEquals(1, passkeys.prompts - prompts, "discoverable login unlocks in a single prompt")
        assertContentEquals(key.privateKey.encode(), unlocked.accountPrivateKey)
        // The PRF output never reached the server.
        val sent = server.requests.filterIsInstance<FinishPasskeyAssertionRequest>().map { it.credentialJson } +
            server.requests.filterIsInstance<FinishPasskeyRegistrationRequest>().map { it.credentialJson }
        assertTrue(sent.none { "results" in it })
    }

    @Test
    fun passkeyWithoutPrfStaysLoginOnly() = runTest {
        val first = Device()
        first.platform.prfAvailable = false
        val accountId = first.createWithPhone()
        val needs = assertIs<Authentication.NeedsBinding>(first.manager.registerPasskey("No PRF"))
        val enrolled = assertIs<Enrollment.Enrolled>(first.manager.bind(needs.ticket))
        assertEquals(false, enrolled.passkeyUnlock)
        assertEquals(2, passkeys.prompts, "the targeted assertion was tried once")
        assertEquals(listOf(UnlockKind.UNLOCK_KIND_PLATFORM_SECRET), server.wrappers(accountId).map { it.kind })

        // On a device without the platform secret the passkey still logs in, but cannot unlock.
        val second = Device(platform = FakeLoginPlatform(passkeys, mutableMapOf(), prfAvailable = false))
        val locked = assertIs<Authentication.Locked>(second.manager.assertPasskey())
        assertContentEquals(accountId, locked.accountId)
    }

    @Test
    fun prfMissingAtRegistrationIsAddedByATargetedAssertion() = runTest {
        val device = Device()
        val accountId = device.createWithPhone()
        device.platform.prfAvailable = false
        val needs = assertIs<Authentication.NeedsBinding>(device.manager.registerPasskey("Later PRF"))
        device.platform.prfAvailable = true
        val enrolled = assertIs<Enrollment.Enrolled>(device.manager.bind(needs.ticket))
        assertEquals(true, enrolled.passkeyUnlock)
        assertEquals(
            setOf(UnlockKind.UNLOCK_KIND_PLATFORM_SECRET, UnlockKind.UNLOCK_KIND_PASSKEY_PRF),
            server.wrappers(accountId).map { it.kind }.toSet(),
        )
    }

    @Test
    fun bindingASecondMethodReusesTheSameKeyring() = runTest {
        val first = Device()
        val accountId = first.createWithPhone()
        val before = server.envelope(accountId)!!
        val needs = assertIs<Authentication.NeedsBinding>(first.manager.registerPasskey("Second"))
        assertIs<Enrollment.Enrolled>(first.manager.bind(needs.ticket))
        assertEquals(before, server.envelope(accountId), "binding adds a wrapper, never a keyring")

        val second = Device(platform = FakeLoginPlatform(passkeys, mutableMapOf()))
        val unlocked = assertIs<Authentication.Unlocked>(second.manager.assertPasskey())
        second.manager.adopt(unlocked)
        assertEquals(first.keyring(), second.keyring())
    }

    @Test
    fun bindNeedsAnUnlockedAccount() = runTest {
        val device = Device()
        val needs = assertIs<Authentication.NeedsBinding>(device.manager.registerPasskey("Orphan"))
        assertFailsWith<IllegalStateException> { device.manager.bind(needs.ticket) }
    }

    @Test
    fun listAndRemoveMethods() = runTest {
        val device = Device()
        val accountId = device.createWithPhone()
        val needs = assertIs<Authentication.NeedsBinding>(device.manager.authenticateSocial(MethodKind.METHOD_KIND_GOOGLE, "sub-1", device.manager.requestSocialNonce()!!))
        assertIs<Enrollment.Enrolled>(device.manager.bind(needs.ticket))

        val listed = device.manager.listMethods()
        assertEquals(LoginResult.LOGIN_RESULT_OK, listed.result)
        assertEquals(setOf(MethodKind.METHOD_KIND_PHONE, MethodKind.METHOD_KIND_GOOGLE), listed.methods.map { it.kind }.toSet())
        assertEquals(1, listed.platformSecretWrappers)

        val google = listed.methods.single { it.kind == MethodKind.METHOD_KIND_GOOGLE }
        assertEquals(LoginResult.LOGIN_RESULT_OK, device.manager.removeMethod(google.methodId))
        val phone = listed.methods.single { it.kind == MethodKind.METHOD_KIND_PHONE }
        assertEquals(LoginResult.LOGIN_RESULT_LAST_METHOD, device.manager.removeMethod(phone.methodId))
        assertEquals(1, server.wrappers(accountId).size)
    }

    @Test
    fun removingTheOnlyWorkingUnlockRouteIsRefusedLocally() = runTest {
        val browser = Device(platform = FakeLoginPlatform(passkeys, mutableMapOf(), canStoreSecrets = false))
        val needs = assertIs<Authentication.NeedsBinding>(browser.manager.registerPasskey("Only route"))
        assertIs<Enrollment.Enrolled>(browser.manager.createAccount(needs.ticket, Secp256r1KeyPair.generate().privateKey.encode()))
        val google = assertIs<Authentication.NeedsBinding>(browser.manager.authenticateSocial(MethodKind.METHOD_KIND_GOOGLE, "sub-2", browser.manager.requestSocialNonce()!!))
        assertIs<Enrollment.Enrolled>(browser.manager.bind(google.ticket))

        val passkey = browser.manager.listMethods().methods.single { it.kind == MethodKind.METHOD_KIND_PASSKEY }
        val calls = server.requests.size
        assertEquals(LoginResult.LOGIN_RESULT_LAST_UNLOCK_ROUTE, browser.manager.removeMethod(passkey.methodId))
        assertEquals(calls, server.requests.size, "refused before any RPC")
        assertTrue(server.requests.filterIsInstance<RemoveMethodRequest>().isEmpty())
    }

    @Test
    fun concurrentKeyringWritesMergeOnConflict() = runTest {
        val first = Device()
        val accountId = first.createWithPhone()
        val second = Device(platform = FakeLoginPlatform(passkeys, synced))
        second.manager.adopt(assertIs(second.manager.verifyPhoneCode("+15555550101", "US", FakeLoginServer.PHONE_CODE)))

        val a = first.keyring().let { it.copy(secrets = it.secrets + Keyring.KeyringSecret(purpose = "mailbox", generation = 2, secret = ByteArray(32) { 1 })) }
        assertIs<KeyringResult.Current>(first.manager.putKeyring(a))
        val b = second.keyring().let { keyring ->
            keyring.copy(secrets = keyring.secrets.map { if (it.purpose == "archive") it.copy(retired = true) else it } +
                Keyring.KeyringSecret(purpose = "archive", generation = 2, secret = ByteArray(32) { 2 }))
        }
        val merged = assertIs<KeyringResult.Current>(second.manager.putKeyring(b))
        assertEquals(3L, merged.revision)
        val keys = merged.keyring.secrets.map { it.purpose to it.generation }.toSet()
        assertTrue(("mailbox" to 2) in keys && ("archive" to 2) in keys)
        assertTrue(merged.keyring.secrets.single { it.purpose == "archive" && it.generation == 1 }.retired)
        assertEquals(3L, server.envelope(accountId)!!.revision)

        val refreshed = assertIs<KeyringResult.Current>(first.manager.getKeyring())
        assertEquals(merged.keyring, refreshed.keyring)
    }

    @Test
    fun aRolledBackKeyringIsRefused() = runTest {
        val device = Device()
        val accountId = device.createWithPhone()
        val old: KeyringEnvelope = server.envelope(accountId)!!
        assertIs<KeyringResult.Current>(device.manager.putKeyring(device.keyring()))
        server.servedEnvelope = old
        assertIs<KeyringResult.Failed>(device.manager.getKeyring())
        assertIs<Authentication.Failed>(device.manager.verifyPhoneCode("+15555550101", "US", FakeLoginServer.PHONE_CODE))
    }

    @Test
    fun aVerifiedPhoneNumberMovesToTheRedeemingAccount() = runTest {
        val owner = Device()
        val ownerId = owner.createWithPhone("+15555550199")

        val newcomer = Device(platform = FakeLoginPlatform(FakePasskeys(), mutableMapOf()))
        val locked = assertIs<Authentication.Locked>(newcomer.manager.verifyPhoneCode("+15555550199", "US", FakeLoginServer.PHONE_CODE))
        val ticket = locked.ticket!!
        assertContentEquals(ownerId, ticket.boundAccountId)
        val key = Secp256r1KeyPair.generate()
        val enrolled = assertIs<Enrollment.Enrolled>(newcomer.manager.createAccount(ticket, key.privateKey.encode()))
        assertTrue(enrolled.moved)
        assertEquals(key.publicKey.encode().hex(), server.ownerOf(MethodKind.METHOD_KIND_PHONE, "+15555550199"))
    }

    @Test
    fun prepareRestoresTheDeviceAccountAndForgetDropsIt() = runTest {
        val device = Device()
        device.createWithPhone()
        val keyring = device.keyring()

        val restarted = device.restarted()
        assertEquals(State.NoAccount, restarted.manager.state.value, "init does no work")
        restarted.manager.prepare()
        assertEquals(keyring, restarted.keyring())

        restarted.manager.forget()
        assertEquals(State.NoAccount, restarted.manager.state.value)
        assertTrue(restarted.platform.device.isEmpty(), "the local root is gone")
        assertTrue(synced.isNotEmpty(), "platform secrets are kept")
        val again = restarted.restarted()
        again.manager.prepare()
        assertEquals(State.NoAccount, again.manager.state.value)
    }

    @Test
    fun recoveryCodeAloneRestoresOnABareDevice() = runTest {
        val first = Device()
        val accountId = first.createWithPhone()
        val created = assertIs<RecoveryCodeResult.Created>(first.manager.createRecoveryCode())
        assertEquals(MethodKind.METHOD_KIND_RECOVERY_CODE, created.method.kind)
        assertTrue(assertIs<State.Unlocked>(first.manager.state.value).hasRecoveryCode)
        assertEquals("Created", created.toString())

        // The code is not stored anywhere on the device, and never reached the server.
        val secret = decodeRecoveryCode(created.code)!!
        val stored = first.platform.device.values + synced.values
        assertTrue(stored.none { it.containsRun(secret) || it.contentEquals(created.code.encodeToByteArray()) })
        val wire = server.requests.filterIsInstance<SetRecoveryCodeRequest>().single().authorization!!.content
        assertFalse(wire.containsRun(secret))

        // No synced secret, no passkey: only the code.
        val bare = Device(platform = FakeLoginPlatform(FakePasskeys(), mutableMapOf()))
        val unlocked = assertIs<Authentication.Unlocked>(bare.manager.recoverWithCode(created.code.lowercase().replace("-", " ")))
        assertContentEquals(accountId, unlocked.accountId)
        bare.manager.adopt(unlocked)
        assertEquals(first.keyring(), bare.keyring())
        assertEquals(MethodKind.METHOD_KIND_RECOVERY_CODE, unlocked.method.kind)
    }

    @Test
    fun aWrongOrMistypedCodeFails() = runTest {
        val device = Device()
        device.createWithPhone()
        val code = assertIs<RecoveryCodeResult.Created>(device.manager.createRecoveryCode()).code
        val requests = server.requests.size
        val typo = (if (code[0] == 'A') 'B' else 'A') + code.substring(1)
        assertEquals(LoginResult.LOGIN_RESULT_INVALID, assertIs<Authentication.Failed>(Device().manager.recoverWithCode(typo)).result)
        assertEquals(requests, server.requests.size, "a mistyped code is refused before any request")
        val other = encodeRecoveryCode(ByteArray(16) { 1 })
        assertEquals(LoginResult.LOGIN_RESULT_INVALID, assertIs<Authentication.Failed>(Device().manager.recoverWithCode(other)).result)
    }

    @Test
    fun regeneratingReplacesTheCodeAndRemovingDropsIt() = runTest {
        val device = Device()
        val accountId = device.createWithPhone()
        val old = assertIs<RecoveryCodeResult.Created>(device.manager.createRecoveryCode()).code
        val next = assertIs<RecoveryCodeResult.Created>(device.manager.createRecoveryCode()).code
        assertIs<Authentication.Failed>(Device().manager.recoverWithCode(old))
        assertIs<Authentication.Unlocked>(Device().manager.recoverWithCode(next))
        assertEquals(1, server.wrappers(accountId).count { it.kind == UnlockKind.UNLOCK_KIND_RECOVERY_CODE })

        assertEquals(LoginResult.LOGIN_RESULT_OK, device.manager.removeRecoveryCode())
        assertFalse(assertIs<State.Unlocked>(device.manager.state.value).hasRecoveryCode)
        assertIs<Authentication.Failed>(Device().manager.recoverWithCode(next))
        assertEquals(LoginResult.LOGIN_RESULT_NOT_FOUND, device.manager.removeRecoveryCode())
    }

    @Test
    fun theCodeIsNotRemovedWhenItIsTheOnlyRouteHere() = runTest {
        val first = Device()
        first.createWithPhone()
        val code = assertIs<RecoveryCodeResult.Created>(first.manager.createRecoveryCode()).code
        val bare = Device(platform = FakeLoginPlatform(FakePasskeys(), mutableMapOf()))
        bare.manager.adopt(assertIs<Authentication.Unlocked>(bare.manager.recoverWithCode(code)))
        // On this device nothing else unwraps the root (the platform secret is the first device's).
        assertEquals(LoginResult.LOGIN_RESULT_LAST_UNLOCK_ROUTE, bare.manager.removeRecoveryCode())
        assertEquals(LoginResult.LOGIN_RESULT_OK, first.manager.removeRecoveryCode())
    }

    @Test
    fun aCredentialCarryingPrfResultsIsNeverSent() = runTest {
        val device = Device()
        device.platform.leakPrfResults = true
        assertFailsWith<IllegalStateException> { device.manager.registerPasskey("Leaky") }
        assertTrue(server.requests.filterIsInstance<FinishPasskeyRegistrationRequest>().isEmpty())
    }

    @Test
    fun secretsAreRedactedFromToString() = runTest {
        val device = Device()
        device.createWithPhone()
        val unlocked = assertIs<Authentication.Unlocked>(Device().manager.verifyPhoneCode("+15555550101", "US", FakeLoginServer.PHONE_CODE))
        assertEquals("Unlocked(method=METHOD_KIND_PHONE)", unlocked.toString())
        assertEquals("Unlocked(revision=1)", device.manager.state.value.toString())
        assertEquals("PrfOutput(redacted)", PrfOutput(ByteArray(32)).toString())
    }

    private fun ByteArray.containsRun(needle: ByteArray): Boolean =
        (0..size - needle.size).any { start -> needle.indices.all { this[start + it] == needle[it] } }
}

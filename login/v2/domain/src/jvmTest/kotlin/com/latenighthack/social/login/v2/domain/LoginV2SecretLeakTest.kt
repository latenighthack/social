package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.generate
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.social.largetest.SecretLeakGuard
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Enrollment
import com.latenighthack.social.login.v2.domain.LoginV2Manager.State
import com.latenighthack.social.login.v2.testing.FakeLoginPlatform
import com.latenighthack.social.login.v2.testing.FakeLoginServer
import com.latenighthack.social.login.v2.testing.FakePasskeys
import kotlinx.coroutines.test.runTest
import kotlin.test.Test
import kotlin.test.assertIs

/**
 * No login.v2 secret (account key, root, platform secret, keyring secrets, PRF output, bind ticket)
 * reaches stdout/stderr or the text of any result, state or error. login.v2 has no telemetry hook, so
 * this guards the text paths only.
 */
class LoginV2SecretLeakTest {
    private val server = FakeLoginServer()
    private val passkeys = FakePasskeys()
    private val synced = mutableMapOf<String, ByteArray>()

    private fun manager(platform: FakeLoginPlatform) =
        LoginV2ManagerImpl(server, platform, KeyValueStore(InMemoryKeyValueStoreDelegate()), server.audience)

    @Test
    fun `create, passkey enrolment, restore and keyring writes keep secrets out of captured text`() = runTest {
        val guard = SecretLeakGuard()
        val first = manager(FakeLoginPlatform(passkeys, synced))
        val key = Secp256r1KeyPair.generate()
        guard.secret("account private key", key.privateKey.encode())

        // Phone: prove, create the account, then enrol a passkey on the same account.
        val phone = guard.run { first.verifyPhoneCode("+15555550101", "US", FakeLoginServer.PHONE_CODE) }
        val needs = assertIs<Authentication.NeedsBinding>(phone)
        guard.observe(phone, needs.ticket)
        val created = guard.run { first.createAccount(needs.ticket, key.privateKey.encode()) }
        guard.observe(created, first.state.value)
        guard.secret("root", first.session!!.root)
        synced.forEach { (name, value) -> guard.secret("platform secret $name", value) }
        val unlocked = assertIs<State.Unlocked>(first.state.value)
        unlocked.keyring.secrets.forEach { guard.secret("keyring ${it.purpose}", it.secret) }

        val registered = guard.run { first.registerPasskey("Alice") }
        guard.observe(registered)
        val enrolled = guard.run { first.bind(assertIs<Authentication.NeedsBinding>(registered).ticket) }
        assertIs<Enrollment.Enrolled>(enrolled)
        guard.observe(enrolled)
        for (credential in passkeys.credentials) {
            guard.secret("passkey secret", credential.secret)
            guard.secret("passkey PRF output", SHA256.digest(credential.secret + "WebAuthn PRF".encodeToByteArray() + byteArrayOf(0) + passkeyPrfInput()))
        }

        // A new device with only the passkey: one assertion unlocks, adopting opens the keyring.
        val second = manager(FakeLoginPlatform(passkeys, mutableMapOf()))
        val opened = guard.run { second.assertPasskey() }
        guard.observe(opened, assertIs<Authentication.Unlocked>(opened).accountPrivateKey.size)
        guard.run { second.adopt(opened) }
        guard.observe(second.state.value, guard.run { second.getKeyring() })
        guard.observe(guard.run { second.putKeyring(assertIs<State.Unlocked>(second.state.value).keyring) })

        // Failure paths carry their message and stack into the captured text.
        val stranger = manager(FakeLoginPlatform(FakePasskeys(), mutableMapOf()))
        guard.failure { stranger.bind(assertIs<Authentication.NeedsBinding>(stranger.registerPasskey("Orphan")).ticket) }
        guard.failure { first.putKeyring(unlocked.keyring.copy(accountPrivateKey = ByteArray(32) { 9 })) }
        guard.observe(first.state.value)

        guard.assertClean(requireTelemetry = false)
    }
}

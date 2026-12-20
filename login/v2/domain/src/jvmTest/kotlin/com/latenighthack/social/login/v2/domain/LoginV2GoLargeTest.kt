package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktbuf.rpc.HttpRpcClient
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.generate
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.social.largetest.GoServerProcess
import com.latenighthack.social.largetest.ServerKind
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.LoginServiceRpc
import com.latenighthack.social.login.v2.MethodKind
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Enrollment
import com.latenighthack.social.login.v2.domain.LoginV2Manager.KeyringResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.RecoveryCodeResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.State
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withContext
import org.junit.Assume.assumeTrue
import java.net.URI
import java.net.URLEncoder
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.security.MessageDigest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertIs

/**
 * login.v2 end to end against the real Go server (`socialtestd -login -fake-oidc -sms-sink`, which
 * defaults passkeys to RP ID localhost and origin https://localhost). Runs only under `jvmGoTest`
 * (opt in with -Psocial.goServer=true or SOCIAL_GO_SERVER=1); a plain jvmTest skips it.
 */
class LoginV2GoLargeTest {
    private val authenticator = SoftwareAuthenticator()
    private val synced = mutableMapOf<String, ByteArray>()

    private class Server(val process: GoServerProcess) {
        val base = "http://${process.hostPort}"
        val rpc = HttpRpcClient(base, false)
        private val http = HttpClient.newHttpClient()

        fun manager(platform: SoftwarePlatform) =
            LoginV2ManagerImpl(LoginServiceRpc(rpc), platform, KeyValueStore(InMemoryKeyValueStoreDelegate()), AUDIENCE)

        fun smsCode(e164: String): String = get("/socialtest/sms/last?to=" + URLEncoder.encode(e164, Charsets.UTF_8))

        fun googleToken(subject: String, nonce: String): String =
            http.send(
                HttpRequest.newBuilder(URI.create("$base/socialtest/oidc/google/token"))
                    .POST(HttpRequest.BodyPublishers.ofString("""{"sub":"$subject","nonce":"$nonce"}""")).build(),
                HttpResponse.BodyHandlers.ofString(),
            ).body()

        private fun get(path: String): String =
            http.send(HttpRequest.newBuilder(URI.create(base + path)).GET().build(), HttpResponse.BodyHandlers.ofString()).body()
    }

    private fun goTest(block: suspend Server.() -> Unit) {
        assumeTrue("needs the Go server (jvmGoTest)", ServerKind.selected == ServerKind.GO)
        val process = GoServerProcess.start(args = listOf("-login", "-fake-oidc", "-sms-sink"))
        try {
            runBlocking(Dispatchers.Default) { Server(process).block() }
        } finally {
            process.stop()
        }
    }

    private suspend fun Server.phone(manager: LoginV2ManagerImpl, e164: String): Authentication {
        assertEquals(LoginResult.LOGIN_RESULT_OK, manager.startPhoneCode(e164, "US"))
        val code = withContext(Dispatchers.IO) { smsCode(e164) }
        return manager.verifyPhoneCode(e164, "US", code)
    }

    @Test
    fun newDeviceRestoresWithTheSamePasskey() = goTest {
        val first = manager(SoftwarePlatform(authenticator))
        val needs = assertIs<Authentication.NeedsBinding>(first.registerPasskey("Alice"))
        val key = Secp256r1KeyPair.generate()
        val enrolled = assertIs<Enrollment.Enrolled>(first.createAccount(needs.ticket, key.privateKey.encode()))
        assertEquals(true, enrolled.passkeyUnlock)
        val keyring = assertIs<State.Unlocked>(first.state.value).keyring

        // A new device with nothing local and only the synced passkey: one prompt unlocks.
        val prompts = authenticator.prompts
        val second = manager(SoftwarePlatform(authenticator))
        val unlocked = assertIs<Authentication.Unlocked>(second.assertPasskey())
        assertEquals(1, authenticator.prompts - prompts)
        assertContentEquals(key.publicKey.encode(), unlocked.accountId)
        second.adopt(unlocked)
        assertEquals(keyring, assertIs<State.Unlocked>(second.state.value).keyring)
    }

    @Test
    fun withoutPrfThePasskeyLogsInButCannotUnlock() = goTest {
        authenticator.prfAvailable = false
        val first = manager(SoftwarePlatform(authenticator, synced))
        val needs = assertIs<Authentication.NeedsBinding>(first.registerPasskey("No PRF"))
        val key = Secp256r1KeyPair.generate()
        val enrolled = assertIs<Enrollment.Enrolled>(first.createAccount(needs.ticket, key.privateKey.encode()))
        assertEquals(false, enrolled.passkeyUnlock, "login-only")
        val methods = first.listMethods()
        assertEquals(1, methods.platformSecretWrappers)
        assertEquals(0, methods.passkeyPrfWrappers)

        val stranger = manager(SoftwarePlatform(authenticator))
        val locked = assertIs<Authentication.Locked>(stranger.assertPasskey())
        assertContentEquals(key.publicKey.encode(), locked.accountId)
        // Another route (the synced platform secret) still unlocks.
        val viaSecret = manager(SoftwarePlatform(authenticator, synced))
        assertIs<Authentication.Unlocked>(viaSecret.assertPasskey())
    }

    // The iOS Google client hands the SDK the raw server nonce, so the token's claim is the raw
    // nonce (the fake issuer mints exactly that). The hashed form Apple uses must not pass for Google.
    @Test
    fun googleAcceptsTheRawNonceClaimAndRefusesTheHashedOne() = goTest {
        val manager = manager(SoftwarePlatform(authenticator, synced))
        val hashedNonce = manager.requestSocialNonce()!!
        val hashedClaim = MessageDigest.getInstance("SHA-256").digest(hashedNonce.toByteArray())
            .joinToString("") { "%02x".format(it) }
        val refused = manager.authenticateSocial(MethodKind.METHOD_KIND_GOOGLE, googleToken("g-hash", hashedClaim), hashedNonce)
        assertIs<Authentication.Failed>(refused)

        val rawNonce = manager.requestSocialNonce()!!
        assertIs<Authentication.NeedsBinding>(
            manager.authenticateSocial(MethodKind.METHOD_KIND_GOOGLE, googleToken("g-raw", rawNonce), rawNonce),
        )
    }

    @Test
    fun bindingSecondMethodsKeepsOneKeyring() = goTest {
        val first = manager(SoftwarePlatform(authenticator, synced))
        val created = assertIs<Authentication.NeedsBinding>(phone(first, "+16502530001"))
        val key = Secp256r1KeyPair.generate()
        assertIs<Enrollment.Enrolled>(first.createAccount(created.ticket, key.privateKey.encode()))
        val keyring = assertIs<State.Unlocked>(first.state.value).keyring

        val passkey = assertIs<Authentication.NeedsBinding>(first.registerPasskey("Second"))
        assertEquals(true, assertIs<Enrollment.Enrolled>(first.bind(passkey.ticket)).passkeyUnlock)
        val nonce = first.requestSocialNonce()!!
        val google = assertIs<Authentication.NeedsBinding>(first.authenticateSocial(MethodKind.METHOD_KIND_GOOGLE, googleToken("g-1", nonce), nonce))
        assertIs<Enrollment.Enrolled>(first.bind(google.ticket))

        val listed = first.listMethods()
        assertEquals(1L, listed.keyringRevision, "binding never writes a keyring")
        assertEquals(setOf(MethodKind.METHOD_KIND_PHONE, MethodKind.METHOD_KIND_PASSKEY, MethodKind.METHOD_KIND_GOOGLE), listed.methods.map { it.kind }.toSet())

        // Every route opens the same keyring on another device.
        val viaPasskey = manager(SoftwarePlatform(authenticator))
        viaPasskey.adopt(assertIs<Authentication.Unlocked>(viaPasskey.assertPasskey()))
        assertEquals(keyring, assertIs<State.Unlocked>(viaPasskey.state.value).keyring)
        val viaGoogle = manager(SoftwarePlatform(authenticator, synced))
        val again = viaGoogle.requestSocialNonce()!!
        viaGoogle.adopt(assertIs<Authentication.Unlocked>(viaGoogle.authenticateSocial(MethodKind.METHOD_KIND_GOOGLE, googleToken("g-1", again), again)))
        assertEquals(keyring, assertIs<State.Unlocked>(viaGoogle.state.value).keyring)

        // A CAS write from one device is read back by the other.
        val updated = keyring.copy(secrets = keyring.secrets.map { if (it.purpose == "mailbox") it.copy(retired = true) else it })
        assertEquals(2L, assertIs<KeyringResult.Current>(viaPasskey.putKeyring(updated)).revision)
        assertEquals(updated, assertIs<KeyringResult.Current>(viaGoogle.getKeyring()).keyring)
        val routes = first.listMethods()
        assertEquals(1, routes.platformSecretWrappers)
        assertEquals(1, routes.passkeyPrfWrappers)
    }

    /**
     * Recovery with the code alone: a phone account creates a code; a brand-new device with nothing
     * cached (no synced secret, no passkey) recovers the same account and keyring with it and binds a
     * passkey with the recovered account key. The code keeps working until it is regenerated, and
     * stops then.
     */
    @Test
    fun recoveryCodeAloneRestoresAndBindsAPasskey() = goTest {
        val first = manager(SoftwarePlatform(authenticator, synced))
        val created = assertIs<Authentication.NeedsBinding>(phone(first, "+16502530002"))
        val key = Secp256r1KeyPair.generate()
        assertIs<Enrollment.Enrolled>(first.createAccount(created.ticket, key.privateKey.encode()))
        val keyring = assertIs<State.Unlocked>(first.state.value).keyring
        val code = assertIs<RecoveryCodeResult.Created>(first.createRecoveryCode()).code

        // A brand-new device: its own empty authenticator and secret storage, nothing local.
        val fresh = SoftwareAuthenticator()
        val second = manager(SoftwarePlatform(fresh))
        val unlocked = assertIs<Authentication.Unlocked>(second.recoverWithCode(code))
        assertContentEquals(key.publicKey.encode(), unlocked.accountId)
        assertEquals(MethodKind.METHOD_KIND_RECOVERY_CODE, unlocked.method.kind)
        second.adopt(unlocked)
        assertEquals(keyring, assertIs<State.Unlocked>(second.state.value).keyring, "the keyring decrypts")

        // Bind a passkey through the ordinary Bind flow, signed by the recovered account key.
        val passkey = assertIs<Authentication.NeedsBinding>(second.registerPasskey("Recovered device"))
        assertEquals(true, assertIs<Enrollment.Enrolled>(second.bind(passkey.ticket)).passkeyUnlock)
        val methods = second.listMethods()
        assertEquals(setOf(MethodKind.METHOD_KIND_PHONE, MethodKind.METHOD_KIND_RECOVERY_CODE, MethodKind.METHOD_KIND_PASSKEY), methods.methods.map { it.kind }.toSet())
        assertEquals(1, methods.recoveryCodeWrappers)
        val viaPasskey = manager(SoftwarePlatform(fresh))
        assertContentEquals(key.publicKey.encode(), assertIs<Authentication.Unlocked>(viaPasskey.assertPasskey()).accountId)

        // The old code still works until it is regenerated...
        assertIs<Authentication.Unlocked>(manager(SoftwarePlatform(SoftwareAuthenticator())).recoverWithCode(code))
        val next = assertIs<RecoveryCodeResult.Created>(second.createRecoveryCode()).code
        // ...and stops then, while the new one works.
        val stale = assertIs<Authentication.Failed>(manager(SoftwarePlatform(SoftwareAuthenticator())).recoverWithCode(code))
        assertEquals(LoginResult.LOGIN_RESULT_INVALID, stale.result)
        val again = manager(SoftwarePlatform(SoftwareAuthenticator()))
        again.adopt(assertIs<Authentication.Unlocked>(again.recoverWithCode(next)))
        assertEquals(keyring, assertIs<State.Unlocked>(again.state.value).keyring)
        assertEquals(1, second.listMethods().recoveryCodeWrappers)
    }

    private companion object {
        /** login.DevelopmentAudience in go/internal/login/config.go. */
        const val AUDIENCE = "login.v2:development"
    }
}

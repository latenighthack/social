package com.latenighthack.social.login.v2.testing

import com.latenighthack.ktcrypto.RNG
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.randomBytes
import com.latenighthack.social.login.v2.platform.LoginPlatform
import com.latenighthack.social.login.v2.platform.LoginPlatform.PasskeyCredential
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.PrfOutput
import kotlin.io.encoding.Base64
import kotlin.io.encoding.ExperimentalEncodingApi

/**
 * Synced passkeys shared by every [FakeLoginPlatform] built over them (one user's password manager).
 * A credential's PRF output is SHA-256(credential secret ‖ "WebAuthn PRF\0" ‖ input).
 */
class FakePasskeys {
    class Credential(val id: ByteArray, val secret: ByteArray)

    val credentials = mutableListOf<Credential>()

    /** User prompts shown so far (registrations plus assertions). */
    var prompts = 0
}

/**
 * A device for tests: [synced] stands for the user's end-to-end-encrypted platform sync (iCloud
 * Keychain, Block Store backup) and is shared between devices; device-only secrets stay here.
 * [prfAvailable] = false models an authenticator without PRF; [canStoreSecrets] = false a platform without secret storage.
 */
class FakeLoginPlatform(
    val passkeys: FakePasskeys = FakePasskeys(),
    val synced: MutableMap<String, ByteArray> = mutableMapOf(),
    var prfAvailable: Boolean = true,
    private val canStoreSecrets: Boolean = true,
) : LoginPlatform {
    val device = mutableMapOf<String, ByteArray>()

    /** Return PRF output inside the JSON too (a broken adapter). */
    var leakPrfResults = false

    override suspend fun registerPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        passkeys.prompts++
        val credential = FakePasskeys.Credential(RNG.randomBytes(16), RNG.randomBytes(32))
        passkeys.credentials += credential
        val name = Regex("\"name\":\"([^\"]*)\"").find(optionsJson)?.groupValues?.get(1) ?: "Passkey"
        return answer(credential, prfInput, """"name":"$name",""")
    }

    override suspend fun assertPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        passkeys.prompts++
        val allowed = Regex("\"([A-Za-z0-9_-]+)\"").findAll(optionsJson.substringAfter("allowCredentials", ""))
            .map { it.groupValues[1] }.toSet()
        val credential = passkeys.credentials.lastOrNull { allowed.isEmpty() || FakeLoginServer.base64Url(it.id) in allowed }
            ?: error("no passkey for this site")
        return answer(credential, prfInput, "")
    }

    override suspend fun readSecret(name: String): ByteArray? = (device[name] ?: synced[name])?.copyOf()

    override suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage? {
        if (!canStoreSecrets) return null
        deleteSecret(name)
        if (storage == SecretStorage.RECOVERABLE) synced[name] = value.copyOf() else device[name] = value.copyOf()
        return storage
    }

    override suspend fun deleteSecret(name: String) {
        device.remove(name)
        synced.remove(name)
    }

    @OptIn(ExperimentalEncodingApi::class)
    private suspend fun answer(credential: FakePasskeys.Credential, prfInput: ByteArray, extra: String): PasskeyCredential {
        val prf = if (prfAvailable) SHA256.digest(credential.secret + "WebAuthn PRF".encodeToByteArray() + byteArrayOf(0) + prfInput) else null
        val results = if (leakPrfResults && prf != null) ""","results":{"first":"${Base64.UrlSafe.encode(prf)}"}""" else ""
        val json = """{"id":"${FakeLoginServer.base64Url(credential.id)}",$extra"clientExtensionResults":{"prf":{"enabled":$prfAvailable$results}}}"""
        return PasskeyCredential(json, prf?.let(::PrfOutput))
    }
}

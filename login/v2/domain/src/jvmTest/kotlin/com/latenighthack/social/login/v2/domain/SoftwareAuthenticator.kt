package com.latenighthack.social.login.v2.domain

import com.latenighthack.social.login.v2.platform.LoginPlatform
import com.latenighthack.social.login.v2.platform.LoginPlatform.PasskeyCredential
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.PrfOutput
import java.io.ByteArrayOutputStream
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.MessageDigest
import java.security.SecureRandom
import java.security.Signature
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.util.Base64
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

/**
 * A software WebAuthn platform authenticator (P-256 / ES256, attestation "none") answering the Go
 * server's options JSON like a browser or credential manager would, after go/socialtest/webauthn.go.
 * Its credentials are shared by every [SoftwarePlatform] built on it (a synced passkey). PRF is
 * HMAC-SHA256(credential secret, "WebAuthn PRF\0" ‖ input), and [prfAvailable] = false models an
 * authenticator without PRF.
 */
class SoftwareAuthenticator(private val origin: String = "https://localhost", var prfAvailable: Boolean = true) {
    class Credential(val id: ByteArray, val userHandle: ByteArray, val key: KeyPair, val prfSecret: ByteArray)

    val credentials = mutableListOf<Credential>()
    var prompts = 0
    private val random = SecureRandom()

    fun create(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        prompts++
        val challenge = decode(field(optionsJson, "challenge"))
        val rpId = Regex("\"rp\":\\{[^}]*\"id\":\"([^\"]+)\"").find(optionsJson)!!.groupValues[1]
        val userHandle = decode(Regex("\"user\":\\{[^}]*\"id\":\"([^\"]+)\"").find(optionsJson)!!.groupValues[1])
        val key = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }.generateKeyPair()
        val credential = Credential(bytes(32), userHandle, key, bytes(32))
        credentials += credential
        val point = (key.public as ECPublicKey).w
        val cose = Cbor().map(5).int(1).int(2).int(3).int(-7).int(-1).int(1)
            .int(-2).bytes(unsigned32(point.affineX.toByteArray())).int(-3).bytes(unsigned32(point.affineY.toByteArray())).done()
        val attested = ByteArray(16) + byteArrayOf((credential.id.size shr 8).toByte(), credential.id.size.toByte()) + credential.id + cose
        val authData = authenticatorData(rpId, FLAGS or ATTESTED, count = 0, attested)
        val attestation = Cbor().map(3).text("fmt").text("none").text("attStmt").map(0).text("authData").bytes(authData).done()
        val clientData = clientData("webauthn.create", challenge)
        val json = """{"id":"${b64(credential.id)}","rawId":"${b64(credential.id)}","type":"public-key","authenticatorAttachment":"platform",""" +
            """"response":{"clientDataJSON":"${b64(clientData)}","attestationObject":"${b64(attestation)}","transports":["internal","hybrid"]},""" +
            """"clientExtensionResults":{"prf":{"enabled":$prfAvailable}}}"""
        return PasskeyCredential(json, prf(credential, prfInput))
    }

    fun get(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        prompts++
        val challenge = decode(field(optionsJson, "challenge"))
        val rpId = field(optionsJson, "rpId")
        val allowed = Regex("\"allowCredentials\":\\[(.*?)]").find(optionsJson)?.groupValues?.get(1).orEmpty()
            .let { list -> Regex("\"id\":\"([^\"]+)\"").findAll(list).map { decode(it.groupValues[1]).toList() }.toSet() }
        val credential = credentials.lastOrNull { allowed.isEmpty() || it.id.toList() in allowed } ?: error("no passkey for this site")
        val authData = authenticatorData(rpId, FLAGS, count = 0, ByteArray(0))
        val clientData = clientData("webauthn.get", challenge)
        val signature = Signature.getInstance("SHA256withECDSA").run {
            initSign(credential.key.private)
            update(authData + sha256(clientData))
            sign()
        }
        val json = """{"id":"${b64(credential.id)}","rawId":"${b64(credential.id)}","type":"public-key","authenticatorAttachment":"platform",""" +
            """"response":{"clientDataJSON":"${b64(clientData)}","authenticatorData":"${b64(authData)}","signature":"${b64(signature)}",""" +
            """"userHandle":"${b64(credential.userHandle)}"},"clientExtensionResults":{}}"""
        return PasskeyCredential(json, prf(credential, prfInput))
    }

    private fun prf(credential: Credential, input: ByteArray): PrfOutput? {
        if (!prfAvailable) return null
        val mac = Mac.getInstance("HmacSHA256").apply { init(SecretKeySpec(credential.prfSecret, "HmacSHA256")) }
        return PrfOutput(mac.doFinal("WebAuthn PRF".toByteArray() + byteArrayOf(0) + input))
    }

    private fun clientData(type: String, challenge: ByteArray) =
        """{"type":"$type","challenge":"${b64(challenge)}","origin":"$origin","crossOrigin":false}""".toByteArray()

    private fun authenticatorData(rpId: String, flags: Int, count: Int, attested: ByteArray) =
        sha256(rpId.toByteArray()) + byteArrayOf(flags.toByte(), (count ushr 24).toByte(), (count ushr 16).toByte(), (count ushr 8).toByte(), count.toByte()) + attested

    private fun field(json: String, name: String) = Regex("\"$name\":\"([^\"]+)\"").find(json)!!.groupValues[1]

    private fun bytes(n: Int) = ByteArray(n).also(random::nextBytes)

    private companion object {
        /** User present, user verified, backup eligible and backed up (a synced passkey). */
        const val FLAGS = 0x01 or 0x04 or 0x08 or 0x10
        const val ATTESTED = 0x40

        fun sha256(bytes: ByteArray): ByteArray = MessageDigest.getInstance("SHA-256").digest(bytes)

        fun b64(bytes: ByteArray): String = Base64.getUrlEncoder().withoutPadding().encodeToString(bytes)

        fun decode(value: String): ByteArray = Base64.getUrlDecoder().decode(value.trimEnd('='))

        fun unsigned32(value: ByteArray): ByteArray = value.takeLast(32).toByteArray().let { ByteArray(32 - it.size) + it }
    }
}

/** A device over a [SoftwareAuthenticator]: [synced] stands for the user's platform sync. */
class SoftwarePlatform(
    private val authenticator: SoftwareAuthenticator,
    private val synced: MutableMap<String, ByteArray> = mutableMapOf(),
) : LoginPlatform {
    private val device = mutableMapOf<String, ByteArray>()

    override suspend fun registerPasskey(optionsJson: String, prfInput: ByteArray) = authenticator.create(optionsJson, prfInput)

    override suspend fun assertPasskey(optionsJson: String, prfInput: ByteArray) = authenticator.get(optionsJson, prfInput)

    override suspend fun readSecret(name: String): ByteArray? = (device[name] ?: synced[name])?.copyOf()

    override suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage {
        deleteSecret(name)
        if (storage == SecretStorage.RECOVERABLE) synced[name] = value.copyOf() else device[name] = value.copyOf()
        return storage
    }

    override suspend fun deleteSecret(name: String) {
        device.remove(name)
        synced.remove(name)
    }
}

/** Just enough deterministic CBOR for a COSE key and an attestation object. */
private class Cbor {
    private val out = ByteArrayOutputStream()

    private fun head(major: Int, value: Long): Cbor {
        val m = major shl 5
        when {
            value < 24 -> out.write(m or value.toInt())
            value < 0x100 -> { out.write(m or 24); out.write(value.toInt()) }
            value < 0x10000 -> { out.write(m or 25); out.write((value shr 8).toInt()); out.write(value.toInt() and 0xff) }
            else -> { out.write(m or 26); for (shift in listOf(24, 16, 8, 0)) out.write(((value shr shift) and 0xff).toInt()) }
        }
        return this
    }

    fun int(value: Int) = if (value >= 0) head(0, value.toLong()) else head(1, (-1L - value))
    fun bytes(value: ByteArray) = head(2, value.size.toLong()).also { out.write(value) }
    fun text(value: String) = value.toByteArray().let { head(3, it.size.toLong()).also { _ -> out.write(it) } }
    fun map(entries: Int) = head(5, entries.toLong())
    fun done(): ByteArray = out.toByteArray()
}

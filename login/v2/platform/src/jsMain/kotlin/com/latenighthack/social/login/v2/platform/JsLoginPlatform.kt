package com.latenighthack.social.login.v2.platform

import com.latenighthack.social.login.v2.platform.LoginPlatform.PasskeyCredential
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.LoginPlatform.UserCancelledException
import kotlin.js.Promise
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.await
import org.khronos.webgl.ArrayBuffer
import org.khronos.webgl.Int8Array
import org.khronos.webgl.Uint8Array

/**
 * login.v2 in a browser. Passkeys go through `navigator.credentials` with `extensions.prf`; the PRF
 * output is read from `getClientExtensionResults()` and never enters the returned JSON. A dismissed
 * (or timed-out) prompt rejects with `NotAllowedError`, surfaced as [UserCancelledException].
 *
 * Secrets live in this origin's IndexedDB database [databaseName], sealed with AES-256-GCM under a
 * sealing key generated once by WebCrypto as non-extractable and kept (structured-cloned, still
 * non-extractable) in the same database. Each write uses a fresh random 12-byte nonce, and the
 * secret's name is the AEAD's associated data, so a sealed value moved under another name fails to
 * open. Nothing in a browser is synced end to end, so every write reports [SecretStorage.DEVICE_ONLY].
 * Without IndexedDB or WebCrypto (an insecure context, Node) nothing is stored: reads return null
 * and writes return null, as the [LoginPlatform] contract allows.
 *
 * Threat model: this keeps raw secrets off disk. Reading the browser profile's files, or copying
 * the IndexedDB database out, yields only ciphertext, because the key's bytes are held by the
 * browser and cannot be exported. It does not protect against script running in this origin (an
 * XSS or a malicious dependency): such script can call [readSecret], or use the key to decrypt,
 * exactly as this class does. Anyone who can run code as the browser (or read its process memory)
 * is likewise out of scope.
 */
class JsLoginPlatform internal constructor(private val secrets: SecretDatabase?) : LoginPlatform {
    constructor(databaseName: String = "com.latenighthack.social.login.v2") :
        this(if (IndexedDbSecretDatabase.isAvailable()) IndexedDbSecretDatabase(databaseName) else null)

    /** The sealing key once loaded or made; a `CryptoKey`. */
    private var sealingKey: dynamic = null

    override suspend fun registerPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        val options = JSON.parse<dynamic>(optionsJson)
        options.challenge = decode(options.challenge as String)
        options.user.id = decode(options.user.id as String)
        val excluded = options.excludeCredentials as Array<dynamic>?
        excluded?.forEach { it.id = decode(it.id as String) }
        options.extensions = js("({})")
        options.extensions.prf = js("({ eval: {} })")
        options.extensions.prf.eval.first = toUint8Array(prfInput)
        val request: dynamic = js("({})")
        request.publicKey = options
        val credential: dynamic = ceremony(navigatorCredentials().create(request) as Promise<dynamic>)
            ?: error("passkey registration returned no credential")
        val response: dynamic = js("({})")
        response.clientDataJSON = encode(credential.response.clientDataJSON as ArrayBuffer)
        response.attestationObject = encode(credential.response.attestationObject as ArrayBuffer)
        response.transports = credential.response.getTransports?.call(credential.response) ?: emptyArray<String>()
        return finish(credential, response)
    }

    override suspend fun assertPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        val options = JSON.parse<dynamic>(optionsJson)
        options.challenge = decode(options.challenge as String)
        val allowed = options.allowCredentials as Array<dynamic>?
        allowed?.forEach { it.id = decode(it.id as String) }
        options.extensions = js("({})")
        options.extensions.prf = js("({ eval: {} })")
        options.extensions.prf.eval.first = toUint8Array(prfInput)
        val request: dynamic = js("({})")
        request.publicKey = options
        val credential: dynamic = ceremony(navigatorCredentials().get(request) as Promise<dynamic>)
            ?: error("passkey assertion returned no credential")
        val response: dynamic = js("({})")
        response.clientDataJSON = encode(credential.response.clientDataJSON as ArrayBuffer)
        response.authenticatorData = encode(credential.response.authenticatorData as ArrayBuffer)
        response.signature = encode(credential.response.signature as ArrayBuffer)
        val userHandle = credential.response.userHandle as ArrayBuffer?
        if (userHandle != null) response.userHandle = encode(userHandle)
        return finish(credential, response)
    }

    @Suppress("TooGenericExceptionCaught") // WebCrypto rejects with a DOMException (OperationError), not a Kotlin type.
    override suspend fun readSecret(name: String): ByteArray? {
        val database = secrets ?: return null
        val record: dynamic = database.read(name) ?: return null
        val key = key(database)
        val plain = try {
            (subtle().decrypt(aesGcm(record.iv, name), key, record.data) as Promise<ArrayBuffer>).await()
        } catch (e: CancellationException) {
            throw e
        } catch (e: Throwable) {
            throw IllegalStateException("a stored secret failed to open", e)
        }
        val bytes = toByteArray(plain)
        Uint8Array(plain).asDynamic().fill(0)
        return bytes
    }

    override suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage? {
        val database = secrets ?: return null
        val key = key(database)
        val nonce = Uint8Array(NONCE_BYTES)
        js("globalThis.crypto").getRandomValues(nonce)
        val plain = toUint8Array(value)
        val sealed = try {
            (subtle().encrypt(aesGcm(nonce, name), key, plain) as Promise<ArrayBuffer>).await()
        } finally {
            plain.asDynamic().fill(0)
        }
        val record: dynamic = js("({})")
        record.iv = nonce
        record.data = sealed
        database.write(name, record)
        return SecretStorage.DEVICE_ONLY
    }

    override suspend fun deleteSecret(name: String) {
        secrets?.delete(name)
    }

    /**
     * The origin's sealing key: loaded from the database, or generated (AES-256-GCM, non-extractable)
     * and added. Two first uses at once (here or in another tab) may both generate one; only the
     * first add is kept and every caller uses that one.
     */
    private suspend fun key(database: SecretDatabase): dynamic {
        val loaded: dynamic = sealingKey
        if (loaded != null) return loaded
        val key: dynamic = database.readKey() ?: run {
            val algorithm: dynamic = js("({ name: 'AES-GCM', length: 256 })")
            val generated: dynamic = (subtle().generateKey(algorithm, false, arrayOf("encrypt", "decrypt")) as Promise<dynamic>).await()
            database.addKey(generated)
        }
        sealingKey = key
        return key
    }

    /** AES-GCM parameters with [nonce] and the secret's [name] (UTF-8) as associated data. */
    private fun aesGcm(nonce: dynamic, name: String): dynamic {
        val algorithm: dynamic = js("({ name: 'AES-GCM' })")
        algorithm.iv = nonce
        algorithm.additionalData = toUint8Array(name.encodeToByteArray())
        return algorithm
    }

    private fun subtle(): dynamic = js("globalThis.crypto.subtle")

    /** Waits for a WebAuthn promise, turning a dismissed prompt (`NotAllowedError`) into [UserCancelledException]. */
    @Suppress("TooGenericExceptionCaught") // A WebAuthn rejection is a DOMException, matched by its name.
    private suspend fun ceremony(promise: Promise<dynamic>): dynamic = try {
        promise.await()
    } catch (e: CancellationException) {
        throw e
    } catch (e: Throwable) {
        if (e.asDynamic().name == "NotAllowedError") throw UserCancelledException("the user cancelled the passkey prompt", e)
        throw e
    }

    /** Build the response JSON with only `prf.enabled`; the PRF output goes into [PasskeyCredential.prf]. */
    private fun finish(credential: dynamic, response: dynamic): PasskeyCredential {
        val extensions: dynamic = credential.getClientExtensionResults()
        val first = extensions?.prf?.results?.first as ArrayBuffer?
        val json: dynamic = js("({})")
        json.id = credential.id
        json.rawId = encode(credential.rawId as ArrayBuffer)
        json.type = "public-key"
        json.authenticatorAttachment = credential.authenticatorAttachment
        json.response = response
        json.clientExtensionResults = js("({})")
        val enabled = extensions?.prf?.enabled
        if (enabled != null) {
            json.clientExtensionResults.prf = js("({})")
            json.clientExtensionResults.prf.enabled = enabled
        }
        return PasskeyCredential(JSON.stringify(json), first?.let { PrfOutput(toByteArray(it)) })
    }

    private fun navigatorCredentials(): dynamic = js("globalThis.navigator && globalThis.navigator.credentials")
        ?: error("passkeys are unavailable in this browser")

    private fun decode(value: String): ArrayBuffer {
        val base64 = value.replace('-', '+').replace('_', '/').let { it + "=".repeat((4 - it.length % 4) % 4) }
        val binary = js("atob")(base64) as String
        val bytes = Uint8Array(binary.length)
        val view: dynamic = bytes
        for (i in binary.indices) view[i] = binary[i].code
        return bytes.buffer
    }

    private fun encode(buffer: ArrayBuffer): String {
        val bytes = Uint8Array(buffer)
        val view: dynamic = bytes
        val binary = StringBuilder()
        for (i in 0 until bytes.length) binary.append((view[i] as Int).toChar())
        return (js("btoa")(binary.toString()) as String).replace('+', '-').replace('/', '_').trimEnd('=')
    }

    private fun toUint8Array(bytes: ByteArray): Uint8Array {
        val array = Int8Array(bytes.size)
        val view: dynamic = array
        for (i in bytes.indices) view[i] = bytes[i]
        return Uint8Array(array.buffer)
    }

    private fun toByteArray(buffer: ArrayBuffer): ByteArray {
        val view: dynamic = Int8Array(buffer)
        return ByteArray(buffer.byteLength) { view[it] as Byte }
    }

    private companion object {
        const val NONCE_BYTES = 12
    }
}

package com.latenighthack.social.login.v2.platform

import com.latenighthack.social.login.v2.platform.LoginPlatform.PasskeyCredential
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import kotlin.js.Promise
import kotlinx.coroutines.await
import org.khronos.webgl.ArrayBuffer
import org.khronos.webgl.Int8Array
import org.khronos.webgl.Uint8Array

/**
 * login.v2 in a browser. Passkeys go through `navigator.credentials` with `extensions.prf`; the PRF
 * output is read from `getClientExtensionResults()` and never enters the returned JSON. A browser
 * has no OS-protected secret storage, so [writeSecret] stores nothing (returns null) and the page
 * unlocks with a passkey (or another device) each session.
 */
class JsLoginPlatform : LoginPlatform {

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
        val credential: dynamic = (navigatorCredentials().create(request) as Promise<dynamic>).await()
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
        val credential: dynamic = (navigatorCredentials().get(request) as Promise<dynamic>).await()
            ?: error("passkey assertion returned no credential")
        val response: dynamic = js("({})")
        response.clientDataJSON = encode(credential.response.clientDataJSON as ArrayBuffer)
        response.authenticatorData = encode(credential.response.authenticatorData as ArrayBuffer)
        response.signature = encode(credential.response.signature as ArrayBuffer)
        val userHandle = credential.response.userHandle as ArrayBuffer?
        if (userHandle != null) response.userHandle = encode(userHandle)
        return finish(credential, response)
    }

    override suspend fun readSecret(name: String): ByteArray? = null

    override suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage? = null

    override suspend fun deleteSecret(name: String) = Unit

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
}

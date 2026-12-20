package com.latenighthack.social.login.v2.platform

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import androidx.credentials.CreatePublicKeyCredentialRequest
import androidx.credentials.CreatePublicKeyCredentialResponse
import androidx.credentials.CredentialManager
import androidx.credentials.GetCredentialRequest
import androidx.credentials.GetPublicKeyCredentialOption
import androidx.credentials.PublicKeyCredential
import androidx.credentials.exceptions.CreateCredentialCancellationException
import androidx.credentials.exceptions.GetCredentialCancellationException
import com.google.android.gms.auth.blockstore.Blockstore
import com.google.android.gms.auth.blockstore.DeleteBytesRequest
import com.google.android.gms.auth.blockstore.RetrieveBytesRequest
import com.google.android.gms.auth.blockstore.StoreBytesData
import com.google.android.gms.tasks.Task
import com.latenighthack.social.login.v2.platform.LoginPlatform.PasskeyCredential
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.LoginPlatform.UserCancelledException
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import kotlinx.coroutines.suspendCancellableCoroutine
import org.json.JSONObject

/**
 * login.v2 on Android. Passkeys go through Credential Manager with the WebAuthn JSON `prf`
 * extension; the PRF output is read from the response and removed from the JSON before it is
 * returned. [SecretStorage.RECOVERABLE] secrets go to Block Store, backed up to the cloud only when
 * the device offers end-to-end encryption (otherwise they are stored device-only and reported as
 * [SecretStorage.DEVICE_ONLY]). [SecretStorage.DEVICE_ONLY] secrets are sealed by a non-exportable
 * Android Keystore key and kept in app-private preferences, so no backup or transfer carries them.
 *
 * [context] must be an Activity context: Credential Manager shows its UI over it.
 */
class AndroidLoginPlatform(private val context: Context) : LoginPlatform {
    private val credentials = CredentialManager.create(context)
    private val blockStore = Blockstore.getClient(context)
    private val deviceSecrets = context.getSharedPreferences("social.login.v2.device-secrets", Context.MODE_PRIVATE)

    override suspend fun registerPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        val response = try {
            credentials.createCredential(context, CreatePublicKeyCredentialRequest(withPrf(optionsJson, prfInput)))
        } catch (e: CreateCredentialCancellationException) {
            throw UserCancelledException("the user cancelled the passkey prompt", e)
        }
        return takePrf((response as CreatePublicKeyCredentialResponse).registrationResponseJson)
    }

    override suspend fun assertPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        val request = GetCredentialRequest(listOf(GetPublicKeyCredentialOption(withPrf(optionsJson, prfInput))))
        val result = try {
            credentials.getCredential(context, request)
        } catch (e: GetCredentialCancellationException) {
            throw UserCancelledException("the user cancelled the passkey prompt", e)
        }
        val credential = result.credential as? PublicKeyCredential
            ?: error("passkey assertion returned no public-key credential")
        return takePrf(credential.authenticationResponseJson)
    }

    override suspend fun readSecret(name: String): ByteArray? {
        deviceSecrets.getString(name, null)?.let { return openDeviceSecret(Base64.decode(it, Base64.NO_WRAP)) }
        val request = RetrieveBytesRequest.Builder().setKeys(listOf(name)).build()
        return blockStore.retrieveBytes(request).await().blockstoreDataMap[name]?.bytes
    }

    override suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage {
        deleteSecret(name)
        if (storage == SecretStorage.DEVICE_ONLY) {
            deviceSecrets.edit().putString(name, Base64.encodeToString(sealDeviceSecret(value), Base64.NO_WRAP)).apply()
            return SecretStorage.DEVICE_ONLY
        }
        val backedUp = blockStore.isEndToEndEncryptionAvailable.await()
        val data = StoreBytesData.Builder().setKey(name).setBytes(value).setShouldBackupToCloud(backedUp).build()
        blockStore.storeBytes(data).await()
        return if (backedUp) SecretStorage.RECOVERABLE else SecretStorage.DEVICE_ONLY
    }

    override suspend fun deleteSecret(name: String) {
        deviceSecrets.edit().remove(name).apply()
        blockStore.deleteBytes(DeleteBytesRequest.Builder().setKeys(listOf(name)).build()).await()
    }

    /** Add `extensions.prf.eval.first` to the server's options (which carry no PRF extension). */
    private fun withPrf(optionsJson: String, prfInput: ByteArray): String {
        val options = JSONObject(optionsJson)
        val extensions = options.optJSONObject("extensions") ?: JSONObject()
        extensions.put("prf", JSONObject().put("eval", JSONObject().put("first", base64Url(prfInput))))
        return options.put("extensions", extensions).toString()
    }

    /** Read `clientExtensionResults.prf.results.first`, then remove `results` so it is never sent. */
    private fun takePrf(responseJson: String): PasskeyCredential {
        val response = JSONObject(responseJson)
        val prf = response.optJSONObject("clientExtensionResults")?.optJSONObject("prf")
        val first = prf?.optJSONObject("results")?.optString("first")?.takeIf { it.isNotEmpty() }
        prf?.remove("results")
        return PasskeyCredential(response.toString(), first?.let { PrfOutput(Base64.decode(it, Base64.URL_SAFE or Base64.NO_WRAP)) })
    }

    private fun deviceKey(): SecretKey {
        val keyStore = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
        (keyStore.getKey(DEVICE_KEY_ALIAS, null) as? SecretKey)?.let { return it }
        val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, ANDROID_KEYSTORE)
        generator.init(
            KeyGenParameterSpec.Builder(DEVICE_KEY_ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .build(),
        )
        return generator.generateKey()
    }

    private fun sealDeviceSecret(value: ByteArray): ByteArray {
        val cipher = Cipher.getInstance(AES_GCM)
        cipher.init(Cipher.ENCRYPT_MODE, deviceKey())
        return cipher.iv + cipher.doFinal(value)
    }

    private fun openDeviceSecret(sealed: ByteArray): ByteArray {
        val cipher = Cipher.getInstance(AES_GCM)
        cipher.init(Cipher.DECRYPT_MODE, deviceKey(), GCMParameterSpec(GCM_TAG_BITS, sealed, 0, GCM_IV_BYTES))
        return cipher.doFinal(sealed, GCM_IV_BYTES, sealed.size - GCM_IV_BYTES)
    }

    private fun base64Url(bytes: ByteArray) = Base64.encodeToString(bytes, Base64.URL_SAFE or Base64.NO_WRAP or Base64.NO_PADDING)

    private suspend fun <T> Task<T>.await(): T = suspendCancellableCoroutine { continuation ->
        addOnSuccessListener { continuation.resume(it) }
        addOnFailureListener { continuation.resumeWithException(it) }
    }

    private companion object {
        const val ANDROID_KEYSTORE = "AndroidKeyStore"
        const val DEVICE_KEY_ALIAS = "social.login.v2.device-secrets"
        const val AES_GCM = "AES/GCM/NoPadding"
        const val GCM_TAG_BITS = 128
        const val GCM_IV_BYTES = 12
    }
}

@file:OptIn(ExperimentalForeignApi::class, BetaInteropApi::class, ExperimentalEncodingApi::class)

package com.latenighthack.social.login.v2.platform

import com.latenighthack.social.login.v2.platform.LoginPlatform.PasskeyCredential
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.LoginPlatform.UserCancelledException
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import kotlin.io.encoding.Base64
import kotlin.io.encoding.ExperimentalEncodingApi
import kotlinx.cinterop.BetaInteropApi
import kotlinx.cinterop.CPointer
import kotlinx.cinterop.ExperimentalForeignApi
import kotlinx.cinterop.addressOf
import kotlinx.cinterop.alloc
import kotlinx.cinterop.convert
import kotlinx.cinterop.memScoped
import kotlinx.cinterop.ptr
import kotlinx.cinterop.usePinned
import kotlinx.cinterop.value
import kotlinx.coroutines.suspendCancellableCoroutine
import platform.AuthenticationServices.ASAuthorization
import platform.AuthenticationServices.ASAuthorizationController
import platform.AuthenticationServices.ASAuthorizationControllerDelegateProtocol
import platform.AuthenticationServices.ASAuthorizationControllerPresentationContextProvidingProtocol
import platform.AuthenticationServices.ASAuthorizationErrorCanceled
import platform.AuthenticationServices.ASAuthorizationErrorDomain
import platform.AuthenticationServices.ASAuthorizationPlatformPublicKeyCredentialAssertion
import platform.AuthenticationServices.ASAuthorizationPlatformPublicKeyCredentialDescriptor
import platform.AuthenticationServices.ASAuthorizationPlatformPublicKeyCredentialProvider
import platform.AuthenticationServices.ASAuthorizationPlatformPublicKeyCredentialRegistration
import platform.AuthenticationServices.ASAuthorizationPublicKeyCredentialAttestationKindNone
import platform.AuthenticationServices.ASAuthorizationPublicKeyCredentialPRFAssertionInput
import platform.AuthenticationServices.ASAuthorizationPublicKeyCredentialPRFAssertionInputValues
import platform.AuthenticationServices.ASAuthorizationPublicKeyCredentialPRFRegistrationInput
import platform.AuthenticationServices.ASAuthorizationPublicKeyCredentialUserVerificationPreferenceRequired
import platform.AuthenticationServices.ASAuthorizationRequest
import platform.AuthenticationServices.ASPresentationAnchor
import platform.CoreFoundation.CFDictionaryAddValue
import platform.CoreFoundation.CFDictionaryCreateMutable
import platform.CoreFoundation.CFMutableDictionaryRef
import platform.CoreFoundation.CFRelease
import platform.CoreFoundation.CFTypeRef
import platform.CoreFoundation.CFTypeRefVar
import platform.CoreFoundation.kCFBooleanFalse
import platform.CoreFoundation.kCFBooleanTrue
import platform.CoreFoundation.kCFTypeDictionaryKeyCallBacks
import platform.CoreFoundation.kCFTypeDictionaryValueCallBacks
import platform.Foundation.CFBridgingRelease
import platform.Foundation.CFBridgingRetain
import platform.Foundation.NSData
import platform.Foundation.NSError
import platform.Foundation.NSJSONSerialization
import platform.Foundation.NSString
import platform.Foundation.NSUTF8StringEncoding
import platform.Foundation.create
import platform.Foundation.dataUsingEncoding
import platform.Security.SecItemAdd
import platform.Security.SecItemCopyMatching
import platform.Security.SecItemDelete
import platform.Security.errSecItemNotFound
import platform.Security.errSecSuccess
import platform.Security.kSecAttrAccessible
import platform.Security.kSecAttrAccessibleAfterFirstUnlock
import platform.Security.kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
import platform.Security.kSecAttrAccount
import platform.Security.kSecAttrService
import platform.Security.kSecAttrSynchronizable
import platform.Security.kSecAttrSynchronizableAny
import platform.Security.kSecClass
import platform.Security.kSecClassGenericPassword
import platform.Security.kSecMatchLimit
import platform.Security.kSecMatchLimitOne
import platform.Security.kSecReturnData
import platform.Security.kSecValueData
import platform.darwin.NSObject
import platform.posix.memcpy

/**
 * login.v2 on iOS. Passkeys go through `ASAuthorizationPlatformPublicKeyCredentialProvider` with the
 * PRF extension (iOS 18+; on older systems, or authenticators without PRF, [PasskeyCredential.prf]
 * is null). Secrets live in the Keychain: [SecretStorage.RECOVERABLE] items are
 * `kSecAttrSynchronizable` (iCloud Keychain, end-to-end encrypted, when the user has it on) and
 * [SecretStorage.DEVICE_ONLY] items are `…ThisDeviceOnly` and never synchronize.
 *
 * Built only for iOS. The PRF output is read from the native result and never enters the JSON this
 * returns. [presentationAnchor] is the app's key window.
 */
class IosLoginPlatform(
    private val presentationAnchor: ASPresentationAnchor,
    private val keychainService: String = "com.latenighthack.social.login.v2",
) : LoginPlatform {

    override suspend fun registerPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        val options = parseJson(optionsJson)
        val rp = options["rp"] as Map<*, *>
        val user = options["user"] as Map<*, *>
        val provider = ASAuthorizationPlatformPublicKeyCredentialProvider(relyingPartyIdentifier = rp["id"] as String)
        val request = provider.createCredentialRegistrationRequestWithChallenge(
            challenge = base64UrlDecode(options["challenge"] as String).toNSData(),
            name = user["name"] as String,
            userID = base64UrlDecode(user["id"] as String).toNSData(),
        )
        request.displayName = user["displayName"] as? String
        request.userVerificationPreference = ASAuthorizationPublicKeyCredentialUserVerificationPreferenceRequired
        request.attestationPreference = ASAuthorizationPublicKeyCredentialAttestationKindNone
        request.prf = ASAuthorizationPublicKeyCredentialPRFRegistrationInput(inputValues = prfValues(prfInput))

        val registration = perform(request) as? ASAuthorizationPlatformPublicKeyCredentialRegistration
            ?: error("passkey registration returned no credential")
        val credentialId = registration.credentialID.toByteArray()
        val attestation = registration.rawAttestationObject?.toByteArray() ?: error("passkey registration returned no attestation")
        val prf = registration.prf?.first?.toByteArray()?.let(::PrfOutput)
        val json = """{"id":"${base64Url(credentialId)}","rawId":"${base64Url(credentialId)}","type":"public-key",""" +
            """"authenticatorAttachment":"platform","response":{"clientDataJSON":"${base64Url(registration.rawClientDataJSON.toByteArray())}",""" +
            """"attestationObject":"${base64Url(attestation)}","transports":["internal","hybrid"]},""" +
            """"clientExtensionResults":{"prf":{"enabled":${registration.prf?.isSupported == true}}}}"""
        return PasskeyCredential(json, prf)
    }

    override suspend fun assertPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential {
        val options = parseJson(optionsJson)
        val provider = ASAuthorizationPlatformPublicKeyCredentialProvider(relyingPartyIdentifier = options["rpId"] as String)
        val request = provider.createCredentialAssertionRequestWithChallenge(
            base64UrlDecode(options["challenge"] as String).toNSData(),
        )
        request.userVerificationPreference = ASAuthorizationPublicKeyCredentialUserVerificationPreferenceRequired
        val allowed = (options["allowCredentials"] as? List<*>).orEmpty().map {
            ASAuthorizationPlatformPublicKeyCredentialDescriptor(
                credentialID = base64UrlDecode((it as Map<*, *>)["id"] as String).toNSData(),
            )
        }
        if (allowed.isNotEmpty()) request.allowedCredentials = allowed
        request.prf = ASAuthorizationPublicKeyCredentialPRFAssertionInput(
            inputValues = prfValues(prfInput),
            perCredentialInputValues = null,
        )

        val assertion = perform(request) as? ASAuthorizationPlatformPublicKeyCredentialAssertion
            ?: error("passkey assertion returned no credential")
        val credentialId = assertion.credentialID.toByteArray()
        val authenticatorData = assertion.rawAuthenticatorData?.toByteArray() ?: error("passkey assertion returned no authenticator data")
        val signature = assertion.signature?.toByteArray() ?: error("passkey assertion returned no signature")
        val userHandle = assertion.userID?.toByteArray()
        val prf = assertion.prf?.first?.toByteArray()?.let(::PrfOutput)
        val json = """{"id":"${base64Url(credentialId)}","rawId":"${base64Url(credentialId)}","type":"public-key",""" +
            """"authenticatorAttachment":"platform","response":{"clientDataJSON":"${base64Url(assertion.rawClientDataJSON.toByteArray())}",""" +
            """"authenticatorData":"${base64Url(authenticatorData)}","signature":"${base64Url(signature)}"""" +
            (if (userHandle != null) ""","userHandle":"${base64Url(userHandle)}"""" else "") +
            """},"clientExtensionResults":{}}"""
        return PasskeyCredential(json, prf)
    }

    override suspend fun readSecret(name: String): ByteArray? = memScoped {
        val query = dictionary(
            kSecClass to kSecClassGenericPassword,
            kSecAttrService to keychainService.cf(),
            kSecAttrAccount to name.cf(),
            kSecAttrSynchronizable to kSecAttrSynchronizableAny,
            kSecReturnData to kCFBooleanTrue,
            kSecMatchLimit to kSecMatchLimitOne,
        )
        val result = alloc<CFTypeRefVar>()
        val status = SecItemCopyMatching(query, result.ptr)
        CFRelease(query)
        when (status) {
            errSecSuccess -> (CFBridgingRelease(result.value) as NSData).toByteArray()
            errSecItemNotFound -> null
            else -> error("keychain read failed ($status)")
        }
    }

    override suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage {
        deleteSecret(name)
        val recoverable = storage == SecretStorage.RECOVERABLE
        val attributes = dictionary(
            kSecClass to kSecClassGenericPassword,
            kSecAttrService to keychainService.cf(),
            kSecAttrAccount to name.cf(),
            kSecAttrSynchronizable to if (recoverable) kCFBooleanTrue else kCFBooleanFalse,
            // A synchronizable item cannot be ThisDeviceOnly; a device-only item must be.
            kSecAttrAccessible to if (recoverable) kSecAttrAccessibleAfterFirstUnlock else kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
            kSecValueData to CFBridgingRetain(value.toNSData()),
        )
        val status = SecItemAdd(attributes, null)
        CFRelease(attributes)
        check(status == errSecSuccess) { "keychain write failed ($status)" }
        return storage
    }

    override suspend fun deleteSecret(name: String) {
        val query = dictionary(
            kSecClass to kSecClassGenericPassword,
            kSecAttrService to keychainService.cf(),
            kSecAttrAccount to name.cf(),
            kSecAttrSynchronizable to kSecAttrSynchronizableAny,
        )
        val status = SecItemDelete(query)
        CFRelease(query)
        check(status == errSecSuccess || status == errSecItemNotFound) { "keychain delete failed ($status)" }
    }

    private fun prfValues(prfInput: ByteArray) =
        ASAuthorizationPublicKeyCredentialPRFAssertionInputValues(saltInput1 = prfInput.toNSData(), saltInput2 = null)

    private suspend fun perform(request: ASAuthorizationRequest): Any? = suspendCancellableCoroutine { continuation ->
        val delegate = object :
            NSObject(),
            ASAuthorizationControllerDelegateProtocol,
            ASAuthorizationControllerPresentationContextProvidingProtocol {
            override fun authorizationController(controller: ASAuthorizationController, didCompleteWithAuthorization: ASAuthorization) {
                continuation.resume(didCompleteWithAuthorization.credential)
            }

            override fun authorizationController(controller: ASAuthorizationController, didCompleteWithError: NSError) {
                continuation.resumeWithException(passkeyFailure(didCompleteWithError))
            }

            override fun presentationAnchorForAuthorizationController(controller: ASAuthorizationController): ASPresentationAnchor =
                presentationAnchor
        }
        val controller = ASAuthorizationController(authorizationRequests = listOf(request))
        controller.delegate = delegate
        controller.presentationContextProvider = delegate
        // The controller holds its delegate weakly; this handler keeps it reachable until the flow settles.
        continuation.invokeOnCancellation {
            delegate.let { controller.delegate = null }
            controller.cancel()
        }
        controller.performRequests()
    }

    private fun parseJson(json: String): Map<*, *> {
        val data = NSString.create(string = json).dataUsingEncoding(NSUTF8StringEncoding) ?: error("invalid options")
        return NSJSONSerialization.JSONObjectWithData(data, 0u, null) as? Map<*, *> ?: error("invalid options")
    }

    private fun String.cf(): CFTypeRef? = CFBridgingRetain(NSString.create(string = this))

    private fun dictionary(vararg entries: Pair<CPointer<*>?, CFTypeRef?>): CFMutableDictionaryRef? {
        val dictionary = CFDictionaryCreateMutable(null, entries.size.convert(), kCFTypeDictionaryKeyCallBacks.ptr, kCFTypeDictionaryValueCallBacks.ptr)
        entries.forEach { (key, value) -> CFDictionaryAddValue(dictionary, key, value) }
        return dictionary
    }
}

/** [UserCancelledException] for a dismissed sheet, otherwise a plain failure carrying the error code. */
internal fun passkeyFailure(error: NSError): Exception =
    if (error.domain == ASAuthorizationErrorDomain && error.code == ASAuthorizationErrorCanceled) {
        UserCancelledException("the user cancelled the passkey prompt")
    } else {
        IllegalStateException("passkey ceremony failed (${error.code})")
    }

@OptIn(ExperimentalEncodingApi::class)
private val base64Url = Base64.UrlSafe.withPadding(Base64.PaddingOption.ABSENT_OPTIONAL)

@OptIn(ExperimentalEncodingApi::class)
private fun base64Url(bytes: ByteArray): String = base64Url.encode(bytes).trimEnd('=')

@OptIn(ExperimentalEncodingApi::class)
private fun base64UrlDecode(value: String): ByteArray = base64Url.decode(value)

private fun ByteArray.toNSData(): NSData = if (isEmpty()) NSData() else usePinned {
    NSData.create(bytes = it.addressOf(0), length = size.convert())
}

private fun NSData.toByteArray(): ByteArray {
    val out = ByteArray(length.convert())
    if (out.isNotEmpty()) out.usePinned { memcpy(it.addressOf(0), bytes, length) }
    return out
}

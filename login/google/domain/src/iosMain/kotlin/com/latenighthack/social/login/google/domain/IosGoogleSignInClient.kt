package com.latenighthack.social.login.google.domain

import com.latenighthack.social.login.google.domain.GoogleSignInClient.UserCancelledException
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import kotlinx.coroutines.suspendCancellableCoroutine
import platform.Foundation.NSError

/**
 * The thin boundary to the GoogleSignIn-iOS SDK, implemented by the host app in Swift (see
 * `swift/GoogleSignInSdkAdapter.swift` in this module). It only calls `GIDSignIn` and reports
 * the outcome: the SDK is an Objective-C/Swift framework this build does not link. All nonce and
 * token handling stays in [IosGoogleSignInClient].
 */
interface GoogleSignInSdk {
    /**
     * Presents the Google sheet with [nonce] passed to the SDK unchanged, then calls [completion]
     * exactly once: with the id token string, or with the SDK's `NSError`.
     */
    fun signIn(nonce: String?, completion: (idToken: String?, error: NSError?) -> Unit)
}

/**
 * Native Google sign-in on iOS through the host's [GoogleSignInSdk]. The server-issued replay
 * [nonce] is handed to the SDK RAW, because Google echoes it verbatim into the id token's `nonce`
 * claim and the server compares it exactly. (Apple differs: it needs the SHA-256 hex.) The app wires
 * this as the [GoogleSignInClient] binding.
 */
class IosGoogleSignInClient(
    private val sdk: GoogleSignInSdk,
) : GoogleSignInClient {
    override suspend fun signIn(nonce: String?): String = suspendCancellableCoroutine { continuation ->
        sdk.signIn(nonce) { idToken, error ->
            when {
                error != null -> continuation.resumeWithException(googleSignInFailure(error))
                idToken.isNullOrBlank() ->
                    continuation.resumeWithException(IllegalStateException("Google sign-in returned no id token"))
                else -> continuation.resume(idToken)
            }
        }
    }
}

private const val GID_SIGN_IN_ERROR_DOMAIN = "com.google.GIDSignIn"
private const val GID_SIGN_IN_ERROR_CANCELED = -5L

/** [UserCancelledException] for a dismissed sheet, otherwise a plain failure with the system's description. */
internal fun googleSignInFailure(error: NSError): Exception =
    if (error.domain == GID_SIGN_IN_ERROR_DOMAIN && error.code == GID_SIGN_IN_ERROR_CANCELED) {
        UserCancelledException("the user cancelled Google sign-in")
    } else {
        RuntimeException(error.localizedDescription)
    }

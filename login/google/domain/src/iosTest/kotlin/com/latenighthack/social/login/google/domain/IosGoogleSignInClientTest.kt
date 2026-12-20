package com.latenighthack.social.login.google.domain

import com.latenighthack.social.login.google.domain.GoogleSignInClient.UserCancelledException
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertIs
import kotlin.test.assertIsNot
import kotlin.test.assertNull
import kotlinx.coroutines.test.runTest
import platform.Foundation.NSError

private class FakeSdk(private val outcome: (String?) -> Pair<String?, NSError?>) : GoogleSignInSdk {
    var calls = 0
    var receivedNonce: String? = "unset"

    override fun signIn(nonce: String?, completion: (idToken: String?, error: NSError?) -> Unit) {
        calls++
        receivedNonce = nonce
        val (token, error) = outcome(nonce)
        completion(token, error)
    }
}

private fun gidError(code: Long, domain: String = "com.google.GIDSignIn") = NSError(domain, code, null)

class IosGoogleSignInClientTest {
    @Test
    fun theServerNonceReachesTheSdkRawAndTheTokenIsReturned() = runTest {
        val sdk = FakeSdk { "id-token" to null }
        val nonce = "AbC_-123+/=raw"
        assertEquals("id-token", IosGoogleSignInClient(sdk).signIn(nonce))
        assertEquals(nonce, sdk.receivedNonce)
    }

    @Test
    fun noNonceIsPassedAsNull() = runTest {
        val sdk = FakeSdk { "t" to null }
        IosGoogleSignInClient(sdk).signIn()
        assertNull(sdk.receivedNonce)
    }

    @Test
    fun aDismissedSheetIsUserCancelled() = runTest {
        val client = IosGoogleSignInClient(FakeSdk { null to gidError(-5) })
        assertFailsWith<UserCancelledException> { client.signIn("n") }
    }

    @Test
    fun otherErrorsAreNotCancellation() {
        assertIsNot<UserCancelledException>(googleSignInFailure(gidError(-4)))
        // The same code in another domain is not Google's cancel.
        assertIsNot<UserCancelledException>(googleSignInFailure(gidError(-5, "SomeOtherDomain")))
        assertIs<UserCancelledException>(googleSignInFailure(gidError(-5)))
    }

    @Test
    fun missingOrBlankTokensFail() = runTest {
        for (token in listOf(null, "", "  ")) {
            val client = IosGoogleSignInClient(FakeSdk { token to null })
            val failure = assertFailsWith<IllegalStateException> { client.signIn("n") }
            assertIsNot<UserCancelledException>(failure)
        }
    }
}

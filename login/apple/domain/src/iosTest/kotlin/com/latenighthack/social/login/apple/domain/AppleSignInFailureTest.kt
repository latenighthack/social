package com.latenighthack.social.login.apple.domain

import com.latenighthack.social.login.apple.domain.AppleSignInClient.UserCancelledException
import kotlin.test.Test
import kotlin.test.assertIs
import kotlin.test.assertIsNot
import platform.AuthenticationServices.ASAuthorizationErrorCanceled
import platform.AuthenticationServices.ASAuthorizationErrorDomain
import platform.AuthenticationServices.ASAuthorizationErrorFailed
import platform.Foundation.NSError

class AppleSignInFailureTest {
    @Test
    fun aDismissedSheetIsUserCancelled() {
        assertIs<UserCancelledException>(appleSignInFailure(NSError(ASAuthorizationErrorDomain, ASAuthorizationErrorCanceled, null)))
    }

    @Test
    fun otherErrorsAreNotCancellation() {
        assertIsNot<UserCancelledException>(appleSignInFailure(NSError(ASAuthorizationErrorDomain, ASAuthorizationErrorFailed, null)))
        // The same code in another domain is not Apple's cancel.
        assertIsNot<UserCancelledException>(appleSignInFailure(NSError("SomeOtherDomain", ASAuthorizationErrorCanceled, null)))
    }
}

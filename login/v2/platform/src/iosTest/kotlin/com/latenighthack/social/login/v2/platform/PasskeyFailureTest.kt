package com.latenighthack.social.login.v2.platform

import com.latenighthack.social.login.v2.platform.LoginPlatform.UserCancelledException
import kotlin.test.Test
import kotlin.test.assertIs
import kotlin.test.assertIsNot
import platform.AuthenticationServices.ASAuthorizationErrorCanceled
import platform.AuthenticationServices.ASAuthorizationErrorDomain
import platform.AuthenticationServices.ASAuthorizationErrorFailed
import platform.Foundation.NSError

class PasskeyFailureTest {
    @Test
    fun aDismissedPromptIsUserCancelled() {
        assertIs<UserCancelledException>(passkeyFailure(NSError(ASAuthorizationErrorDomain, ASAuthorizationErrorCanceled, null)))
    }

    @Test
    fun otherErrorsAreNotCancellation() {
        assertIsNot<UserCancelledException>(passkeyFailure(NSError(ASAuthorizationErrorDomain, ASAuthorizationErrorFailed, null)))
        assertIsNot<UserCancelledException>(passkeyFailure(NSError("SomeOtherDomain", ASAuthorizationErrorCanceled, null)))
    }
}

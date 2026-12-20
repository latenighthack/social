package com.latenighthack.social.login.v2.usecase

import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication

/**
 * Signs in with the recovery code alone, as on a new device after every other method is lost. The
 * account it unlocks becomes this device's account through [SignInUseCase]; the user then binds new
 * methods. A wrong, mistyped, replaced or removed code, and a code that no longer unlocks the
 * account (its root was rotated since), are all [SignInResult.Refused] with
 * [LoginResult.LOGIN_RESULT_INVALID]; nothing on the device changes. [nextClient] is as for
 * [SignInUseCase.signIn].
 */
class RecoverWithCodeUseCase(
    private val login: LoginV2Manager,
    private val signIn: SignInUseCase,
) {
    suspend fun recover(code: String, lockers: LockersClient, nextClient: suspend () -> LockersClient): SignInResult =
        when (val authentication = login.recoverWithCode(code)) {
            is Authentication.Unlocked -> signIn.signIn(authentication, lockers, nextClient)
            is Authentication.Failed -> SignInResult.Refused(authentication.result)
            is Authentication.Locked, is Authentication.NeedsBinding -> SignInResult.Refused(LoginResult.LOGIN_RESULT_INVALID)
        }
}

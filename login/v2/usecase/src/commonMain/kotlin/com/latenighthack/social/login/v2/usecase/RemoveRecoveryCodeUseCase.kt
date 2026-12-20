package com.latenighthack.social.login.v2.usecase

import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager

/** Removes the signed-in account's recovery code, unless it is the last method or unlock route. */
class RemoveRecoveryCodeUseCase(private val login: LoginV2Manager) {
    suspend fun remove(): LoginResult = login.removeRecoveryCode()
}

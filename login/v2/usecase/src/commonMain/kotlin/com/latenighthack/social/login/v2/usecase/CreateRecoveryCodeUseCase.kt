package com.latenighthack.social.login.v2.usecase

import com.latenighthack.social.login.v2.domain.LoginV2Manager
import com.latenighthack.social.login.v2.domain.LoginV2Manager.RecoveryCodeResult

/**
 * Creates the signed-in account's recovery code, or replaces it (the previous code stops working).
 * Show [RecoveryCodeResult.Created.code] to the user once; it is never stored.
 */
class CreateRecoveryCodeUseCase(private val login: LoginV2Manager) {
    suspend fun create(): RecoveryCodeResult = login.createRecoveryCode()
}

package com.latenighthack.social.login.v2.usecase

import com.latenighthack.social.login.v2.domain.LoginV2Manager
import com.latenighthack.social.login.v2.domain.LoginV2Manager.State
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map

/** Whether the signed-in account has a recovery code that unlocks it (false when nothing is unlocked). */
class WatchRecoveryCodeUseCase(private val login: LoginV2Manager) {
    fun watch(): Flow<Boolean> = login.state.map { (it as? State.Unlocked)?.hasRecoveryCode == true }.distinctUntilChanged()
}

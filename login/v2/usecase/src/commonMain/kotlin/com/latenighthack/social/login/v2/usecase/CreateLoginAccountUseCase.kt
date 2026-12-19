package com.latenighthack.social.login.v2.usecase

import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.login.v2.domain.LoginV2Manager
import com.latenighthack.social.login.v2.domain.LoginV2Manager.BindTicket
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Enrollment

/**
 * Creates the login account for a just-proven method ([BindTicket] from a NEEDS_BINDING answer the
 * user chose to turn into a new account). The account key is this device's account identity
 * (created here if there is none), so the keyring carries the same key Lockers uses.
 */
class CreateLoginAccountUseCase(
    private val login: LoginV2Manager,
    private val account: AccountManager,
) {
    suspend fun create(ticket: BindTicket): Enrollment {
        account.createAccount()
        return login.createAccount(ticket, account.exportIdentity().privateKey)
    }
}

package com.latenighthack.social.account.usecase

import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.account.domain.AccountManager.PendingChangesException
import com.latenighthack.social.runtime.DomainLifecycle
import kotlinx.coroutines.CancellationException

/**
 * Signs out: stops every feature manager in [lifecycles], clears the lockers client of the
 * account's cached state and revokes the account key (see [AccountManager.signOut]). After
 * [AccountResult.SignedOut] the managers stay stopped and the old client is unusable: the host
 * builds a new `LockersClient` and starts the managers on it for the next account.
 */
class SignOutUseCase(
    private val manager: AccountManager,
    private val lifecycles: Set<DomainLifecycle>,
) {
    suspend fun signOut(discardPendingChanges: Boolean = false): AccountResult =
        try {
            AccountResult.SignedOut(manager.signOut(lifecycles, discardPendingChanges).serverSessionDestroyed)
        } catch (e: CancellationException) {
            throw e
        } catch (_: PendingChangesException) {
            AccountResult.PendingChanges
        } catch (e: Exception) {
            AccountResult.Error(e.message ?: "failed to sign out")
        }
}

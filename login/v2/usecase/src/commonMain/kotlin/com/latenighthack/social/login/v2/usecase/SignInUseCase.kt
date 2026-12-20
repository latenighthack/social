package com.latenighthack.social.login.v2.usecase

import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication
import com.latenighthack.social.runtime.DomainLifecycle
import kotlinx.coroutines.CancellationException

/**
 * Makes an [Authentication.Unlocked] account this device's account. If a different account is
 * signed in here, it is switched out first: every other feature manager is stopped, the previous
 * account is signed out (its owner-scoped caches drop with it) and its login state forgotten; then
 * the new account is adopted and restored, and the stopped managers are prepared and restarted on
 * [lockers]. Only call this after the user chose to sign in; linking a method from a signed-in
 * device never switches accounts.
 */
class SignInUseCase(
    private val login: LoginV2Manager,
    private val account: AccountManager,
    private val lifecycles: Set<DomainLifecycle>,
) {
    @Suppress("TooGenericExceptionCaught") // Restore failures become a result; cancellation propagates.
    suspend fun signIn(unlocked: Authentication.Unlocked, lockers: LockersClient): SignInResult {
        val current = if (account.localAccountRoom() != null) account.exportIdentity().accountId else null
        if (current != null && current.contentEquals(unlocked.accountId)) {
            login.adopt(unlocked)
            return SignInResult.SignedIn(unlocked.accountId, switched = false)
        }
        val others = lifecycles.filter { it !== account && it !== login }
        if (current != null) {
            others.forEach { it.stop() }
            others.forEach { it.stopAndJoin() }
            account.signOut()
        }
        login.forget()
        login.adopt(unlocked)
        return try {
            account.restoreAccount(unlocked.accountPrivateKey)
            SignInResult.SignedIn(unlocked.accountId, switched = current != null)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            SignInResult.Failed(e.message ?: "could not restore the account")
        } finally {
            if (current != null) others.forEach { it.prepare(); it.start(lockers) }
        }
    }
}

sealed interface SignInResult {
    /** [accountId] is signed in on this device; [switched] when another account was signed out for it. */
    class SignedIn(val accountId: ByteArray, val switched: Boolean) : SignInResult

    class Failed(val message: String) : SignInResult

    /** The proof was refused ([result]) before anything changed on this device. */
    class Refused(val result: LoginResult) : SignInResult
}

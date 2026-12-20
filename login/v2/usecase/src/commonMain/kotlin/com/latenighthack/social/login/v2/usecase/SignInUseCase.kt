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
 * signed in here, it is switched out first: the previous account is signed out
 * ([AccountManager.signOut] stops every other feature manager and clears [lockers] of its cached
 * state) and its login state forgotten. The cleared client is unusable, so [nextClient] builds the
 * host's next client on the same storage; the new account is restored on it, and the stopped
 * managers are prepared and restarted on it. Only call this after the user chose to sign in;
 * linking a method from a signed-in device never switches accounts.
 *
 * Throws [AccountManager.PendingChangesException] when the previous account has changes that have
 * not reached the server; then nothing changed on this device.
 */
class SignInUseCase(
    private val login: LoginV2Manager,
    private val account: AccountManager,
    private val lifecycles: Set<DomainLifecycle>,
) {
    @Suppress("TooGenericExceptionCaught") // Restore failures become a result; cancellation propagates.
    suspend fun signIn(
        unlocked: Authentication.Unlocked,
        lockers: LockersClient,
        nextClient: suspend () -> LockersClient,
    ): SignInResult {
        val current = if (account.localAccountRoom() != null) account.exportIdentity().accountId else null
        if (current != null && current.contentEquals(unlocked.accountId)) {
            login.adopt(unlocked)
            return SignInResult.SignedIn(unlocked.accountId, switched = false, lockers = lockers)
        }
        val others = lifecycles.filter { it !== account && it !== login }
        val client = if (current != null) {
            account.signOut(others)
            nextClient().also { account.start(it) }
        } else {
            lockers
        }
        login.forget()
        login.adopt(unlocked)
        return try {
            account.restoreAccount(unlocked.accountPrivateKey)
            SignInResult.SignedIn(unlocked.accountId, switched = current != null, lockers = client)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            SignInResult.Failed(e.message ?: "could not restore the account", client)
        } finally {
            if (current != null) others.forEach { it.prepare(); it.start(client) }
        }
    }
}

sealed interface SignInResult {
    /**
     * [accountId] is signed in on this device; [switched] when another account was signed out for
     * it. The managers run on [lockers], a new client after a switch, which the host now owns.
     */
    class SignedIn(val accountId: ByteArray, val switched: Boolean, val lockers: LockersClient) : SignInResult

    /** The restore failed. The managers run on [lockers], a new client if an account was signed out. */
    class Failed(val message: String, val lockers: LockersClient) : SignInResult

    /** The proof was refused ([result]) before anything changed on this device. */
    class Refused(val result: LoginResult) : SignInResult
}

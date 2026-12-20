package com.latenighthack.social.login.v2.domain

import com.latenighthack.social.login.v2.Keyring
import com.latenighthack.social.login.v2.ListMethodsResponse
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.MethodInfo
import com.latenighthack.social.login.v2.MethodKind
import com.latenighthack.social.login.v2.ProfilePrefill
import com.latenighthack.social.login.v2.platform.PrfOutput
import com.latenighthack.social.runtime.DomainLifecycle
import kotlinx.coroutines.flow.StateFlow

/**
 * Non-custodial login (login.v2, docs/go/login-v2.md). Proving a method (Apple, Google, phone, a
 * passkey or a recovery code) returns only ciphertext: the account's single encrypted keyring and the
 * wrappers of its random client root. This manager unwraps the root locally (with a platform secret
 * from OS storage, a passkey PRF output or the user's recovery code), opens the keyring, and keeps it
 * on the device so a returning device never needs login again. It creates accounts (new root,
 * keyring, first method), binds further methods to the same keyring, creates and removes the
 * recovery code, lists and removes methods, and reads and writes the keyring by compare-and-swap.
 *
 * Lifecycle: [prepare] loads this device's enrolled account and unlocks it from local storage.
 * Login runs no background work, so [start] and [stop] only satisfy [DomainLifecycle]; every
 * operation is an explicit call.
 */
interface LoginV2Manager : DomainLifecycle {
    /** This device's login account. */
    val state: StateFlow<State>

    /** A single-use OIDC nonce for a native Apple or Google request, or null if the server refused one. */
    suspend fun requestSocialNonce(): String?

    /** Prove an Apple or Google id token issued for [nonce] (from [requestSocialNonce]). */
    suspend fun authenticateSocial(kind: MethodKind, idToken: String, nonce: String): Authentication

    /** Send a code by SMS. The result is the same whether or not the number is bound. */
    suspend fun startPhoneCode(phoneNumber: String, defaultRegion: String): LoginResult

    suspend fun verifyPhoneCode(phoneNumber: String, defaultRegion: String, code: String): Authentication

    /** Create a passkey. Registration never binds: the result is [Authentication.NeedsBinding] on success. */
    suspend fun registerPasskey(displayName: String): Authentication

    /** Sign in with any passkey for this site (discoverable), evaluating PRF in the same prompt. */
    suspend fun assertPasskey(): Authentication

    /**
     * Recover with the user's recovery code alone (no other method, nothing on this device). A
     * mistyped code fails locally; a wrong, replaced or removed one fails as
     * [LoginResult.LOGIN_RESULT_INVALID]. On success, [adopt] it (or sign in) and bind new methods.
     */
    suspend fun recoverWithCode(code: String): Authentication

    /**
     * Make an unlocked account this device's login account and persist it (root in device-only OS
     * storage, keyring ciphertext in the key-value store). Throws if another account is enrolled
     * here; [forget] it first (see the sign-in use case, which also switches the account).
     */
    suspend fun adopt(unlocked: Authentication.Unlocked)

    /**
     * Create a new account whose key is [accountPrivateKey] (32-byte secp256r1) with [ticket]'s method
     * as its first method: a fresh random root, a keyring at revision 1, a platform-secret wrapper and,
     * for a passkey with PRF output, its PRF wrapper. On success it becomes this device's account.
     */
    suspend fun createAccount(ticket: BindTicket, accountPrivateKey: ByteArray): Enrollment

    /** Attach [ticket]'s method to this device's unlocked account. Reuses the same root and keyring. */
    suspend fun bind(ticket: BindTicket): Enrollment

    suspend fun listMethods(): ListMethodsResponse

    /**
     * Create this unlocked account's recovery code, or replace it: the previous code stops working
     * when the new one is stored. The code is returned once, to be shown to the user, and is never
     * stored on the device.
     */
    suspend fun createRecoveryCode(): RecoveryCodeResult

    /**
     * Remove the recovery code (as [removeMethod]: refused if it is the last method, or the last route
     * that unwraps the root on this device). [LoginResult.LOGIN_RESULT_NOT_FOUND] when there is none.
     */
    suspend fun removeRecoveryCode(): LoginResult

    /**
     * Remove a method. A passkey that holds an unlock route is removed only if another route still
     * unwraps the root on this device (otherwise `LAST_UNLOCK_ROUTE`, without calling the server).
     */
    suspend fun removeMethod(methodId: ByteArray): LoginResult

    /** Fetch, verify and decrypt the account's current keyring (refusing a rollback). */
    suspend fun getKeyring(): KeyringResult

    /**
     * Write [keyring] at the next revision by compare-and-swap. On a conflict the server's keyring is
     * fetched and merged (a union of secrets, keeping retired generations) and the write retried.
     */
    suspend fun putKeyring(keyring: Keyring): KeyringResult

    /** Drop this device's login account (its local root and keyring). Platform secrets are kept. */
    suspend fun forget()

    sealed interface State {
        /** No account is enrolled on this device. */
        data object NoAccount : State

        /** An account is enrolled but no route unwraps its root here; its ciphertext is kept. */
        class Locked(val accountId: ByteArray) : State

        /**
         * The keyring is open. [keyring] holds the account private key: never log or send it.
         * [hasRecoveryCode] is whether a recovery code unwraps the current root.
         */
        class Unlocked(val accountId: ByteArray, val revision: Long, val keyring: Keyring, val hasRecoveryCode: Boolean = false) : State {
            override fun toString(): String = "Unlocked(revision=$revision)"
        }
    }

    /** The outcome of proving a method. */
    sealed interface Authentication {
        /**
         * The method is bound and its keyring opened on this device. [ticket] is set only for a phone
         * number: redeeming it with [createAccount] or [bind] for another account moves the number.
         */
        class Unlocked internal constructor(
            val accountId: ByteArray,
            val method: MethodInfo,
            val ticket: BindTicket?,
            internal val session: Session,
        ) : Authentication {
            /** The recovered account private key, for the account manager. Never log or send it. */
            val accountPrivateKey: ByteArray get() = session.keyring.accountPrivateKey

            override fun toString(): String = "Unlocked(method=${method.kind})"
        }

        /**
         * The method is bound but nothing unwraps the root here (no platform secret on this device,
         * no PRF). The ciphertext is kept; offer another method or a trusted device. Never create a
         * new account because of this.
         */
        class Locked(val accountId: ByteArray, val method: MethodInfo, val ticket: BindTicket?) : Authentication {
            override fun toString(): String = "Locked(method=${method.kind})"
        }

        /** The method is proven and bound to no account: ask before creating one, or [bind] it. */
        class NeedsBinding(val ticket: BindTicket, val prefill: ProfilePrefill?) : Authentication {
            override fun toString(): String = "NeedsBinding(method=${ticket.method.kind})"
        }

        class Failed(val result: LoginResult) : Authentication {
            override fun toString(): String = "Failed($result)"
        }
    }

    /**
     * A single-use bind ticket for a just-proven method. A bearer secret held in memory only; for a
     * passkey it also carries the registration's PRF output, if any, until it is redeemed.
     */
    class BindTicket internal constructor(
        internal val raw: ByteArray,
        val method: MethodInfo,
        internal val prf: PrfOutput?,
        /** The account the method is bound to now (a phone number about to move), or null. */
        val boundAccountId: ByteArray?,
    ) {
        override fun toString(): String = "BindTicket(method=${method.kind})"
    }

    /** The outcome of [createAccount] or [bind]. */
    sealed interface Enrollment {
        /**
         * [method] is bound to this device's account. [passkeyUnlock] is, for a passkey, whether it
         * also unlocks (a PRF wrapper exists); false means it is login-only and another route is
         * needed. [moved] is true when a phone number was moved here from another account.
         */
        class Enrolled(val method: MethodInfo, val passkeyUnlock: Boolean?, val moved: Boolean) : Enrollment

        class Failed(val result: LoginResult) : Enrollment
    }

    /** The outcome of [createRecoveryCode]. */
    sealed interface RecoveryCodeResult {
        /** Show [code] to the user now: it is not kept anywhere and cannot be shown again. */
        class Created(val code: String, val method: MethodInfo) : RecoveryCodeResult {
            override fun toString(): String = "Created"
        }

        class Failed(val result: LoginResult) : RecoveryCodeResult {
            override fun toString(): String = "Failed($result)"
        }
    }

    sealed interface KeyringResult {
        class Current(val revision: Long, val keyring: Keyring) : KeyringResult {
            override fun toString(): String = "Current(revision=$revision)"
        }

        class Failed(val result: LoginResult) : KeyringResult
    }
}

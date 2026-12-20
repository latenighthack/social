package com.latenighthack.social.account.usecase

/** The outcome of an account use case. */
sealed interface AccountResult {
    /** An account key exists; [accountId] is the 33-byte compressed public key. */
    data class Ready(val accountId: ByteArray) : AccountResult

    /**
     * The account was signed out. When [serverSessionDestroyed] is false the server keeps the old
     * session, and its push registration, until it expires: rotate the push token.
     */
    data class SignedOut(val serverSessionDestroyed: Boolean) : AccountResult

    /**
     * Sign-out was refused because changes are still pending and have not reached the server. The
     * account stays signed in. Ask the user before signing out with `discardPendingChanges = true`.
     */
    data object PendingChanges : AccountResult

    data class Error(val message: String) : AccountResult
}

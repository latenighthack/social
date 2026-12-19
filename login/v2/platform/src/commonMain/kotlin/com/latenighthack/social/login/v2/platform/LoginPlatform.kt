package com.latenighthack.social.login.v2.platform

/**
 * The platform pieces login.v2 needs on a device: passkey ceremonies that can evaluate the WebAuthn
 * PRF extension, and OS-protected storage for secrets that never leave the client (the platform
 * secret that wraps the account root, and the root itself).
 *
 * Implementations: `IosLoginPlatform` (AuthenticationServices + Keychain), `AndroidLoginPlatform`
 * (Credential Manager + Block Store) and `JsLoginPlatform` (`navigator.credentials`, no secret
 * storage). The app wires one as the `LoginPlatform` binding.
 */
interface LoginPlatform {
    /**
     * Create a passkey from the server's `PublicKeyCredentialCreationOptionsJSON` ([optionsJson]),
     * requesting `prf.eval.first = prfInput`. Throws if the user cancels or passkeys are unsupported.
     */
    suspend fun registerPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential

    /**
     * Assert a passkey from the server's `PublicKeyCredentialRequestOptionsJSON` ([optionsJson]),
     * evaluating `prf.eval.first = prfInput`. Throws if the user cancels or passkeys are unsupported.
     */
    suspend fun assertPasskey(optionsJson: String, prfInput: ByteArray): PasskeyCredential

    /**
     * The secret stored under [name], or null if there is none on this device or ecosystem. The caller
     * owns (and wipes) the returned array, so return a fresh copy.
     */
    suspend fun readSecret(name: String): ByteArray?

    /**
     * Store [value] under [name], replacing any earlier value. [storage] is the protection asked for;
     * the result is what the platform actually provides, or null if this platform cannot store
     * secrets (a browser). The caller wipes [value] afterwards, so keep a copy, not the array.
     */
    suspend fun writeSecret(name: String, value: ByteArray, storage: SecretStorage): SecretStorage?

    suspend fun deleteSecret(name: String)

    /**
     * A finished passkey ceremony. [credentialJson] is the WebAuthn L3 `RegistrationResponseJSON` or
     * `AuthenticationResponseJSON` with `clientExtensionResults.prf.results` removed, ready to send.
     * [prf] is the PRF output, or null when the authenticator or platform did not provide one.
     */
    class PasskeyCredential(val credentialJson: String, val prf: PrfOutput?) {
        override fun toString(): String = "PasskeyCredential(prf=${if (prf == null) "unavailable" else "present"})"
    }

    enum class SecretStorage {
        /** Kept on this device only (lost with it). */
        DEVICE_ONLY,

        /** End-to-end encrypted and synced or backed up by the platform (iCloud Keychain, Block Store cloud backup). */
        RECOVERABLE,
    }
}

// kotlin.time.Clock (stdlib) is still experimental on Kotlin 2.x; only now().toEpochMilliseconds() is used.
@file:OptIn(kotlin.time.ExperimentalTime::class)

package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktcrypto.AESSymmetricKey
import com.latenighthack.ktcrypto.RNG
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.fromPrivateKey
import com.latenighthack.ktcrypto.randomBytes
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.common.domain.sign
import com.latenighthack.social.common.v1.SignedContent
import com.latenighthack.social.login.v2.AccountAuthorization
import com.latenighthack.social.login.v2.AuthenticateResponse
import com.latenighthack.social.login.v2.AuthenticateSocialRequest
import com.latenighthack.social.login.v2.BeginPasskeyAssertionRequest
import com.latenighthack.social.login.v2.BeginPasskeyRegistrationRequest
import com.latenighthack.social.login.v2.BindOperation
import com.latenighthack.social.login.v2.BindRequest
import com.latenighthack.social.login.v2.CreateAccountOperation
import com.latenighthack.social.login.v2.CreateAccountRequest
import com.latenighthack.social.login.v2.FinishPasskeyAssertionRequest
import com.latenighthack.social.login.v2.FinishPasskeyRegistrationRequest
import com.latenighthack.social.login.v2.GetWrappedKeyringOperation
import com.latenighthack.social.login.v2.GetWrappedKeyringRequest
import com.latenighthack.social.login.v2.Keyring
import com.latenighthack.social.login.v2.KeyringEnvelope
import com.latenighthack.social.login.v2.ListMethodsOperation
import com.latenighthack.social.login.v2.ListMethodsRequest
import com.latenighthack.social.login.v2.ListMethodsResponse
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.LoginService
import com.latenighthack.social.login.v2.MethodInfo
import com.latenighthack.social.login.v2.MethodKind
import com.latenighthack.social.login.v2.NoncePurpose
import com.latenighthack.social.login.v2.PutWrappedKeyringOperation
import com.latenighthack.social.login.v2.PutWrappedKeyringRequest
import com.latenighthack.social.login.v2.RecoverWithCodeRequest
import com.latenighthack.social.login.v2.RemoveMethodOperation
import com.latenighthack.social.login.v2.RemoveMethodRequest
import com.latenighthack.social.login.v2.RequestNonceRequest
import com.latenighthack.social.login.v2.RootWrapper
import com.latenighthack.social.login.v2.SetRecoveryCodeOperation
import com.latenighthack.social.login.v2.SetRecoveryCodeRequest
import com.latenighthack.social.login.v2.StartPhoneCodeRequest
import com.latenighthack.social.login.v2.UnlockKind
import com.latenighthack.social.login.v2.VerifyPhoneCodeRequest
import com.latenighthack.social.login.v2.WrappedKeyring
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Authentication
import com.latenighthack.social.login.v2.domain.LoginV2Manager.BindTicket
import com.latenighthack.social.login.v2.domain.LoginV2Manager.Enrollment
import com.latenighthack.social.login.v2.domain.LoginV2Manager.KeyringResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.RecoveryCodeResult
import com.latenighthack.social.login.v2.domain.LoginV2Manager.State
import com.latenighthack.social.login.v2.fromByteArray
import com.latenighthack.social.login.v2.platform.LoginPlatform
import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.PrfOutput
import com.latenighthack.social.login.v2.toByteArray
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlin.time.Clock

/** An opened keyring: the root and everything needed to re-seal and sign for its account. */
internal class Session(
    val accountId: ByteArray,
    val root: ByteArray,
    val wrapped: WrappedKeyring,
    val keyring: Keyring,
) {
    val envelope: KeyringEnvelope get() = checkNotNull(wrapped.keyring)
    val revision: Long get() = envelope.revision
    val rootGeneration: Int get() = envelope.rootGeneration

    override fun toString(): String = "Session(revision=$revision)"
}

/**
 * [LoginV2Manager] over the generated login.v2 [LoginService] stub. [audience] is the server's
 * configured login audience, bound into every account-key authorization. [keyValueStore] holds this
 * device's [WrappedKeyring] (ciphertext only); the root and platform secrets live in [platform]'s
 * OS-protected storage.
 */
class LoginV2ManagerImpl(
    private val login: LoginService,
    private val platform: LoginPlatform,
    private val keyValueStore: KeyValueStore,
    private val audience: String,
) : LoginV2Manager {
    private val mutex = Mutex()
    private val mutableState = MutableStateFlow<State>(State.NoAccount)
    override val state: StateFlow<State> = mutableState.asStateFlow()
    internal var session: Session? = null
        private set

    override suspend fun prepare() = mutex.withLock {
        val stored = keyValueStore.get(WRAPPED_KEYRING_KEY, WrappedKeyring.Companion::fromByteArray)
        if (stored == null) {
            publish(null, null)
            return@withLock
        }
        val local = localRoot(stored)?.let { root -> open(stored, root) } ?: unlock(stored, prf = null, passkey = null)
        if (local != null) saveRoot(local)
        publish(local, stored)
    }

    override fun start(lockers: LockersClient) = Unit

    override fun stop() = Unit

    override suspend fun requestSocialNonce(): String? {
        val response = login.requestNonce(RequestNonceRequest(purpose = NoncePurpose.NONCE_PURPOSE_OIDC))
        return response.nonce.takeIf { response.result == LoginResult.LOGIN_RESULT_OK && it.isNotEmpty() }
    }

    override suspend fun authenticateSocial(kind: MethodKind, idToken: String, nonce: String): Authentication =
        authenticated(login.authenticateSocial(AuthenticateSocialRequest(kind = kind, idToken = idToken, nonce = nonce)), prf = null)

    override suspend fun startPhoneCode(phoneNumber: String, defaultRegion: String): LoginResult =
        login.startPhoneCode(StartPhoneCodeRequest(phoneNumber = phoneNumber, defaultRegion = defaultRegion)).result

    override suspend fun verifyPhoneCode(phoneNumber: String, defaultRegion: String, code: String): Authentication =
        authenticated(
            login.verifyPhoneCode(VerifyPhoneCodeRequest(phoneNumber = phoneNumber, defaultRegion = defaultRegion, code = code)),
            prf = null,
        )

    override suspend fun registerPasskey(displayName: String): Authentication {
        val begin = login.beginPasskeyRegistration(BeginPasskeyRegistrationRequest(displayName = displayName))
        if (begin.result != LoginResult.LOGIN_RESULT_OK) return Authentication.Failed(begin.result)
        val credential = platform.registerPasskey(begin.optionsJson, passkeyPrfInput())
        val response = login.finishPasskeyRegistration(
            FinishPasskeyRegistrationRequest(ceremonyId = begin.ceremonyId, credentialJson = sendable(credential)),
        )
        return authenticated(response, credential.prf)
    }

    override suspend fun assertPasskey(): Authentication {
        val begin = login.beginPasskeyAssertion(BeginPasskeyAssertionRequest())
        if (begin.result != LoginResult.LOGIN_RESULT_OK) return Authentication.Failed(begin.result)
        val credential = platform.assertPasskey(begin.optionsJson, passkeyPrfInput())
        val response = login.finishPasskeyAssertion(
            FinishPasskeyAssertionRequest(ceremonyId = begin.ceremonyId, credentialJson = sendable(credential)),
        )
        return authenticated(response, credential.prf)
    }

    override suspend fun recoverWithCode(code: String): Authentication {
        val secret = decodeRecoveryCode(code) ?: return Authentication.Failed(LoginResult.LOGIN_RESULT_INVALID)
        try {
            val response = login.recoverWithCode(RecoverWithCodeRequest(lookupId = recoveryLookupId(secret)))
            return authenticated(response, prf = null, recovery = secret)
        } finally {
            secret.fill(0)
        }
    }

    override suspend fun adopt(unlocked: Authentication.Unlocked) = mutex.withLock {
        val current = session?.accountId ?: (mutableState.value as? State.Locked)?.accountId
        check(current == null || current.contentEquals(unlocked.accountId)) { "another account is enrolled on this device" }
        commit(unlocked.session)
    }

    override suspend fun createAccount(ticket: BindTicket, accountPrivateKey: ByteArray): Enrollment = mutex.withLock {
        val keyPair = Secp256r1KeyPair.fromPrivateKey(accountPrivateKey)
            ?: return@withLock Enrollment.Failed(LoginResult.LOGIN_RESULT_INVALID)
        val accountId = keyPair.publicKey.encode()
        check(session.let { it == null || it.accountId.contentEquals(accountId) }) { "another account is enrolled on this device" }
        val root = RNG.randomBytes(ROOT_SIZE)
        val keyring = Keyring(accountPrivateKey = accountPrivateKey, secrets = SECRET_PURPOSES.map { newSecret(it, 1) })
        val envelope = sealKeyring(root, accountId, revision = 1, rootGeneration = 1, keyring)
        val platformWrapper = newPlatformSecretWrapper(accountId, root, rootGeneration = 1)
        val passkeyWrapper = ticket.prf?.let { passkeyWrapper(it, accountId, ticket.method, root, rootGeneration = 1) }
        val wrappers = listOfNotNull(platformWrapper?.first, passkeyWrapper)
        val authorization = AccountAuthorization(
            audience = audience,
            accountId = accountId,
            bindTicketHash = SHA256.digest(ticket.raw),
            operation = AccountAuthorization.OneOfOperation.createAccount(CreateAccountOperation(keyring = envelope, wrappers = wrappers)),
        )
        val response = login.createAccount(
            CreateAccountRequest(bindTicket = ticket.raw, authorization = sign(keyPair, AUTHORIZATION_LABEL, authorization.toByteArray())),
        )
        val method = response.method
        if (response.result != LoginResult.LOGIN_RESULT_OK || method == null) {
            platformWrapper?.let { platform.deleteSecret(platformSecretName(it.first.kekHint)) }
            return@withLock Enrollment.Failed(response.result)
        }
        commit(Session(accountId, root, WrappedKeyring(accountId = accountId, keyring = envelope, wrappers = wrappers), keyring))
        enrolled(ticket, method, passkeyWrapper != null)
    }

    override suspend fun bind(ticket: BindTicket): Enrollment = mutex.withLock {
        var current = checkNotNull(session) { "bind needs an unlocked account" }
        repeat(CAS_ATTEMPTS) {
            val passkeyWrapper = ticket.prf?.let { passkeyWrapper(it, current.accountId, ticket.method, current.root, current.rootGeneration) }
            val wrappers = listOfNotNull(passkeyWrapper)
            val authorization = AccountAuthorization(
                audience = audience,
                accountId = current.accountId,
                bindTicketHash = SHA256.digest(ticket.raw),
                operation = AccountAuthorization.OneOfOperation.bind(
                    BindOperation(wrappers = wrappers, expectedRevision = if (wrappers.isEmpty()) 0 else current.revision),
                ),
            )
            val response = login.bind(BindRequest(bindTicket = ticket.raw, authorization = signAs(current, authorization)))
            val method = response.method
            when {
                response.result == LoginResult.LOGIN_RESULT_OK && method != null -> {
                    val prf = ticket.prf
                    if (passkeyWrapper == null || prf == null) return@withLock enrolled(ticket, method, unlock = false)
                    val unlocks = if (method.methodId.contentEquals(ticket.method.methodId)) {
                        commit(current.withWrappers(wrappers))
                        true
                    } else {
                        // Already linked to this account under its earlier method id: the server ignored
                        // the wrapper, so write it for the existing method instead.
                        putWrappers(listOf(passkeyWrapper(prf, current.accountId, method, current.root, current.rootGeneration)))
                    }
                    return@withLock enrolled(ticket, method, unlocks)
                }
                response.result == LoginResult.LOGIN_RESULT_REVISION_CONFLICT -> current = refresh() ?: return@withLock Enrollment.Failed(response.result)
                else -> return@withLock Enrollment.Failed(response.result)
            }
        }
        Enrollment.Failed(LoginResult.LOGIN_RESULT_REVISION_CONFLICT)
    }

    override suspend fun listMethods(): ListMethodsResponse = mutex.withLock {
        val current = checkNotNull(session) { "listing methods needs an unlocked account" }
        val authorization = authorize(current, AccountAuthorization.OneOfOperation.listMethods(ListMethodsOperation()))
            ?: return@withLock ListMethodsResponse(result = LoginResult.LOGIN_RESULT_INVALID)
        login.listMethods(ListMethodsRequest(authorization = authorization))
    }

    override suspend fun createRecoveryCode(): RecoveryCodeResult = mutex.withLock {
        var current = checkNotNull(session) { "creating a recovery code needs an unlocked account" }
        val secret = RNG.randomBytes(RECOVERY_SECRET_SIZE)
        try {
            val lookupId = recoveryLookupId(secret)
            val unlockId = RNG.randomBytes(ID_SIZE)
            repeat(CAS_ATTEMPTS) {
                val kek = recoveryCodeKek(secret, current.accountId, unlockId, current.rootGeneration)
                val wrapper = wrapRoot(kek, current.accountId, unlockId, UnlockKind.UNLOCK_KIND_RECOVERY_CODE, current.rootGeneration, current.root)
                val operation = SetRecoveryCodeOperation(lookupId = lookupId, wrapper = wrapper, expectedRevision = current.revision)
                val authorization = authorize(current, AccountAuthorization.OneOfOperation.setRecoveryCode(operation))
                    ?: return@withLock RecoveryCodeResult.Failed(LoginResult.LOGIN_RESULT_INVALID)
                val response = login.setRecoveryCode(SetRecoveryCodeRequest(authorization = authorization))
                val method = response.method
                when {
                    response.result == LoginResult.LOGIN_RESULT_OK && method != null -> {
                        // The server dropped the previous code's wrapper in the same write.
                        val kept = current.wrapped.wrappers.filterNot { it.kind == UnlockKind.UNLOCK_KIND_RECOVERY_CODE }
                        commit(current.withWrappers(kept + wrapper, replace = true))
                        return@withLock RecoveryCodeResult.Created(encodeRecoveryCode(secret), method)
                    }
                    response.result == LoginResult.LOGIN_RESULT_REVISION_CONFLICT ->
                        current = refresh() ?: return@withLock RecoveryCodeResult.Failed(response.result)
                    else -> return@withLock RecoveryCodeResult.Failed(response.result)
                }
            }
            RecoveryCodeResult.Failed(LoginResult.LOGIN_RESULT_REVISION_CONFLICT)
        } finally {
            secret.fill(0)
        }
    }

    override suspend fun removeRecoveryCode(): LoginResult = mutex.withLock {
        val current = checkNotNull(session) { "removing the recovery code needs an unlocked account" }
        val authorization = authorize(current, AccountAuthorization.OneOfOperation.listMethods(ListMethodsOperation()))
            ?: return@withLock LoginResult.LOGIN_RESULT_INVALID
        val listed = login.listMethods(ListMethodsRequest(authorization = authorization))
        if (listed.result != LoginResult.LOGIN_RESULT_OK) return@withLock listed.result
        val method = listed.methods.firstOrNull { it.kind == MethodKind.METHOD_KIND_RECOVERY_CODE }
            ?: return@withLock LoginResult.LOGIN_RESULT_NOT_FOUND
        remove(current, method.methodId)
    }

    override suspend fun removeMethod(methodId: ByteArray): LoginResult = mutex.withLock {
        remove(checkNotNull(session) { "removing a method needs an unlocked account" }, methodId)
    }

    /** RemoveMethod, refused locally when [methodId]'s wrapper is the last route that unwraps the root here. */
    private suspend fun remove(current: Session, methodId: ByteArray): LoginResult {
        val routes = current.wrapped.wrappers.filter { it.rootGeneration == current.rootGeneration }
        if (routes.any { it.unlockId.contentEquals(methodId) } && !unlocksWithout(current, methodId)) {
            return LoginResult.LOGIN_RESULT_LAST_UNLOCK_ROUTE
        }
        val authorization = authorize(current, AccountAuthorization.OneOfOperation.removeMethod(RemoveMethodOperation(methodId = methodId)))
            ?: return LoginResult.LOGIN_RESULT_INVALID
        val result = login.removeMethod(RemoveMethodRequest(authorization = authorization)).result
        if (result == LoginResult.LOGIN_RESULT_OK) {
            commit(current.withWrappers(current.wrapped.wrappers.filterNot { it.unlockId.contentEquals(methodId) }, replace = true))
        }
        return result
    }

    override suspend fun getKeyring(): KeyringResult = mutex.withLock {
        checkNotNull(session) { "reading the keyring needs an unlocked account" }
        val current = refresh() ?: return@withLock KeyringResult.Failed(LoginResult.LOGIN_RESULT_INVALID)
        KeyringResult.Current(current.revision, current.keyring)
    }

    override suspend fun putKeyring(keyring: Keyring): KeyringResult = mutex.withLock {
        var current = checkNotNull(session) { "writing the keyring needs an unlocked account" }
        var proposed = keyring
        require(proposed.accountPrivateKey.contentEquals(current.keyring.accountPrivateKey)) { "the keyring's account key cannot change" }
        repeat(CAS_ATTEMPTS) {
            val envelope = sealKeyring(current.root, current.accountId, current.revision + 1, current.rootGeneration, proposed)
            val operation = PutWrappedKeyringOperation(expectedRevision = current.revision, keyring = envelope)
            val authorization = authorize(current, AccountAuthorization.OneOfOperation.putWrappedKeyring(operation))
                ?: return@withLock KeyringResult.Failed(LoginResult.LOGIN_RESULT_INVALID)
            val response = login.putWrappedKeyring(PutWrappedKeyringRequest(authorization = authorization))
            when (response.result) {
                LoginResult.LOGIN_RESULT_OK -> {
                    commit(Session(current.accountId, current.root, current.wrapped.copyWith(envelope), proposed))
                    return@withLock KeyringResult.Current(envelope.revision, proposed)
                }
                LoginResult.LOGIN_RESULT_REVISION_CONFLICT -> {
                    current = refresh() ?: return@withLock KeyringResult.Failed(response.result)
                    proposed = merge(current.keyring, proposed)
                }
                else -> return@withLock KeyringResult.Failed(response.result)
            }
        }
        KeyringResult.Failed(LoginResult.LOGIN_RESULT_REVISION_CONFLICT)
    }

    override suspend fun forget() = mutex.withLock {
        val accountId = session?.accountId ?: (mutableState.value as? State.Locked)?.accountId
        if (accountId != null) platform.deleteSecret(rootName(accountId))
        keyValueStore.delete<WrappedKeyring>(WRAPPED_KEYRING_KEY)
        session?.root?.fill(0)
        publish(null, null)
    }

    // --- authentication -------------------------------------------------------------------------

    /**
     * Map a proof's response, unwrapping locally on OK. [prf] is wiped unless a ticket keeps it;
     * [recovery] (a recovery code's secret) is the caller's to wipe.
     */
    private suspend fun authenticated(response: AuthenticateResponse, prf: PrfOutput?, recovery: ByteArray? = null): Authentication {
        val method = response.method
        val wrapped = response.keyring
        return when {
            response.result == LoginResult.LOGIN_RESULT_NEEDS_BINDING && method != null && response.bindTicket.isNotEmpty() ->
                Authentication.NeedsBinding(BindTicket(response.bindTicket, method, prf, boundAccountId = null), response.prefill)

            response.result == LoginResult.LOGIN_RESULT_OK && method != null && wrapped?.keyring != null -> try {
                val ticket = response.bindTicket.takeIf { it.isNotEmpty() }?.let { BindTicket(it, method, null, wrapped.accountId) }
                if (isRollback(wrapped)) return Authentication.Failed(LoginResult.LOGIN_RESULT_INVALID)
                val opened = unlock(wrapped, prf, method, recovery)
                if (opened == null) Authentication.Locked(wrapped.accountId, method, ticket)
                else Authentication.Unlocked(wrapped.accountId, method, ticket, opened)
            } finally {
                prf?.wipe()
            }

            else -> {
                prf?.wipe()
                Authentication.Failed(if (response.result == LoginResult.LOGIN_RESULT_OK) LoginResult.LOGIN_RESULT_INVALID else response.result)
            }
        }
    }

    /** A credential JSON that still carries PRF output is an adapter bug: refuse to send it. */
    private fun sendable(credential: LoginPlatform.PasskeyCredential): String {
        check(!credential.credentialJson.contains("\"results\"")) { "passkey response still carries PRF results" }
        return credential.credentialJson
    }

    /**
     * Try every current-generation wrapper this device can open: platform secrets found by their hint,
     * the proven passkey's PRF wrapper, and the recovery-code wrapper when [recovery] (the code's
     * secret) is given. Null when nothing unwraps (a locked account).
     */
    private suspend fun unlock(wrapped: WrappedKeyring, prf: PrfOutput?, passkey: MethodInfo?, recovery: ByteArray? = null): Session? {
        val envelope = wrapped.keyring ?: return null
        for (wrapper in wrapped.wrappers.filter { it.rootGeneration == envelope.rootGeneration }) {
            val kek = kek(wrapped.accountId, wrapper, prf, passkey, recovery) ?: continue
            val root = unwrapRoot(kek, wrapped.accountId, wrapper) ?: continue
            open(wrapped, root)?.let { return it }
        }
        return null
    }

    /** The KEK for [wrapper] from what this device holds, or null if it holds nothing for that route. */
    private suspend fun kek(
        accountId: ByteArray,
        wrapper: RootWrapper,
        prf: PrfOutput?,
        passkey: MethodInfo?,
        recovery: ByteArray?,
    ): AESSymmetricKey? = when (wrapper.kind) {
        UnlockKind.UNLOCK_KIND_PLATFORM_SECRET -> platform.readSecret(platformSecretName(wrapper.kekHint))?.let { secret ->
            platformSecretKek(secret, accountId, wrapper.unlockId, wrapper.rootGeneration).also { secret.fill(0) }
        }
        UnlockKind.UNLOCK_KIND_PASSKEY_PRF -> {
            val credentialId = passkey?.passkey?.credentialId
            if (prf == null || credentialId == null || !wrapper.unlockId.contentEquals(passkey.methodId)) null
            else passkeyPrfKek(prf, accountId, credentialId, wrapper.unlockId, wrapper.rootGeneration)
        }
        UnlockKind.UNLOCK_KIND_RECOVERY_CODE -> recovery?.let { recoveryCodeKek(it, accountId, wrapper.unlockId, wrapper.rootGeneration) }
        else -> null
    }

    /** Open [wrapped]'s keyring with [root], and check that its account key really is the account's. */
    private suspend fun open(wrapped: WrappedKeyring, root: ByteArray): Session? {
        val envelope = wrapped.keyring ?: return null
        val keyring = openKeyring(root, wrapped.accountId, envelope) ?: return null
        val publicKey = Secp256r1KeyPair.fromPrivateKey(keyring.accountPrivateKey)?.publicKey?.encode() ?: return null
        return if (publicKey.contentEquals(wrapped.accountId)) Session(wrapped.accountId, root, wrapped, keyring) else null
    }

    private fun isRollback(wrapped: WrappedKeyring): Boolean {
        val local = session ?: return false
        return local.accountId.contentEquals(wrapped.accountId) && checkNotNull(wrapped.keyring).revision < local.revision
    }

    // --- enrollment -----------------------------------------------------------------------------

    private suspend fun enrolled(ticket: BindTicket, method: MethodInfo, unlock: Boolean): Enrollment.Enrolled {
        ticket.prf?.wipe()
        val accountId = checkNotNull(session).accountId
        val passkeyUnlock = if (method.kind != MethodKind.METHOD_KIND_PASSKEY) null else unlock || enablePasskeyUnlock(method)
        val moved = ticket.boundAccountId?.let { !it.contentEquals(accountId) } ?: false
        return Enrollment.Enrolled(method, passkeyUnlock, moved)
    }

    /**
     * Registration gave no PRF output: run a targeted assertion on the new credential and, if PRF works
     * there, add its wrapper. Otherwise the passkey stays login-only.
     */
    private suspend fun enablePasskeyUnlock(method: MethodInfo): Boolean {
        val current = checkNotNull(session)
        val credentialId = method.passkey?.credentialId ?: return false
        val begin = login.beginPasskeyAssertion(BeginPasskeyAssertionRequest(credentialIds = listOf(credentialId)))
        if (begin.result != LoginResult.LOGIN_RESULT_OK) return false
        val credential = platform.assertPasskey(begin.optionsJson, passkeyPrfInput())
        val prf = credential.prf
        try {
            val response = login.finishPasskeyAssertion(FinishPasskeyAssertionRequest(ceremonyId = begin.ceremonyId, credentialJson = sendable(credential)))
            val sameAccount = response.keyring?.accountId?.contentEquals(current.accountId) == true
            val sameMethod = response.method?.methodId?.contentEquals(method.methodId) == true
            if (prf == null || response.result != LoginResult.LOGIN_RESULT_OK || !sameAccount || !sameMethod) return false
            return putWrappers(listOf(passkeyWrapper(prf, current.accountId, method, current.root, current.rootGeneration)))
        } finally {
            prf?.wipe()
        }
    }

    /** A new random platform secret in OS storage (recoverable where possible) and its wrapper; null if none can be stored. */
    private suspend fun newPlatformSecretWrapper(accountId: ByteArray, root: ByteArray, rootGeneration: Int): Pair<RootWrapper, SecretStorage>? {
        val secret = RNG.randomBytes(SECRET_SIZE)
        val hint = RNG.randomBytes(ID_SIZE)
        val storage = platform.writeSecret(platformSecretName(hint), secret, SecretStorage.RECOVERABLE) ?: return null
        val unlockId = RNG.randomBytes(ID_SIZE)
        val kek = platformSecretKek(secret, accountId, unlockId, rootGeneration)
        secret.fill(0)
        return wrapRoot(kek, accountId, unlockId, UnlockKind.UNLOCK_KIND_PLATFORM_SECRET, rootGeneration, root, hint) to storage
    }

    private suspend fun passkeyWrapper(prf: PrfOutput, accountId: ByteArray, method: MethodInfo, root: ByteArray, rootGeneration: Int): RootWrapper {
        val credentialId = checkNotNull(method.passkey?.credentialId) { "not a passkey method" }
        val kek = passkeyPrfKek(prf, accountId, credentialId, method.methodId, rootGeneration)
        return wrapRoot(kek, accountId, method.methodId, UnlockKind.UNLOCK_KIND_PASSKEY_PRF, rootGeneration, root)
    }

    // --- keyring writes -------------------------------------------------------------------------

    /** Upsert wrappers without changing the keyring (compare-and-swap on the revision). */
    private suspend fun putWrappers(wrappers: List<RootWrapper>): Boolean {
        var current = checkNotNull(session)
        repeat(CAS_ATTEMPTS) {
            val operation = PutWrappedKeyringOperation(expectedRevision = current.revision, putWrappers = wrappers)
            val authorization = authorize(current, AccountAuthorization.OneOfOperation.putWrappedKeyring(operation)) ?: return false
            when (login.putWrappedKeyring(PutWrappedKeyringRequest(authorization = authorization)).result) {
                LoginResult.LOGIN_RESULT_OK -> {
                    commit(current.withWrappers(wrappers))
                    return true
                }
                LoginResult.LOGIN_RESULT_REVISION_CONFLICT -> current = refresh() ?: return false
                else -> return false
            }
        }
        return false
    }

    /**
     * GetWrappedKeyring, refusing a rollback and anything whose AAD fails. Opens with the current root,
     * or (after a rotation elsewhere) with any route this device holds. Commits and returns the result.
     */
    private suspend fun refresh(): Session? {
        val current = checkNotNull(session)
        val authorization = authorize(current, AccountAuthorization.OneOfOperation.getWrappedKeyring(GetWrappedKeyringOperation())) ?: return null
        val response = login.getWrappedKeyring(GetWrappedKeyringRequest(authorization = authorization))
        val wrapped = response.keyring
        if (response.result != LoginResult.LOGIN_RESULT_OK || wrapped?.keyring == null) return null
        if (!wrapped.accountId.contentEquals(current.accountId) || isRollback(wrapped)) return null
        val opened = (if (checkNotNull(wrapped.keyring).rootGeneration == current.rootGeneration) open(wrapped, current.root) else null)
            ?: unlock(wrapped, prf = null, passkey = null)
            ?: return null
        commit(opened)
        return opened
    }

    /** Whether a current-generation route other than [unlockId] unwraps the root on this device. */
    private suspend fun unlocksWithout(current: Session, unlockId: ByteArray): Boolean {
        val others = current.wrapped.wrappers.filterNot { it.unlockId.contentEquals(unlockId) }
        return unlock(current.wrapped.copy(wrappers = others), prf = null, passkey = null) != null
    }

    // --- signing --------------------------------------------------------------------------------

    /** Sign [operation] for a nonce-guarded RPC; null if no nonce could be obtained. */
    private suspend fun authorize(current: Session, operation: AccountAuthorization.OneOfOperation): SignedContent? {
        val nonce = login.requestNonce(RequestNonceRequest(purpose = NoncePurpose.NONCE_PURPOSE_ACCOUNT_PROOF))
        if (nonce.result != LoginResult.LOGIN_RESULT_OK || nonce.nonce.isEmpty()) return null
        return signAs(current, AccountAuthorization(audience = audience, accountId = current.accountId, challenge = nonce.nonce, operation = operation))
    }

    private suspend fun signAs(current: Session, authorization: AccountAuthorization): SignedContent {
        val keyPair = checkNotNull(Secp256r1KeyPair.fromPrivateKey(current.keyring.accountPrivateKey)) { "invalid account key" }
        return sign(keyPair, AUTHORIZATION_LABEL, authorization.toByteArray())
    }

    // --- local state ----------------------------------------------------------------------------

    private suspend fun commit(opened: Session) {
        keyValueStore.save(WRAPPED_KEYRING_KEY, opened.wrapped, WrappedKeyring::toByteArray)
        saveRoot(opened)
        publish(opened, opened.wrapped)
    }

    private fun publish(opened: Session?, stored: WrappedKeyring?) {
        session = opened
        mutableState.value = when {
            opened != null -> State.Unlocked(opened.accountId, opened.revision, opened.keyring, hasRecoveryCode(opened))
            stored != null -> State.Locked(stored.accountId)
            else -> State.NoAccount
        }
    }

    private fun hasRecoveryCode(opened: Session) =
        opened.wrapped.wrappers.any { it.kind == UnlockKind.UNLOCK_KIND_RECOVERY_CODE && it.rootGeneration == opened.rootGeneration }

    /** The root in device-only storage: root generation (8 bytes) ‖ root. */
    private suspend fun saveRoot(opened: Session) {
        platform.writeSecret(rootName(opened.accountId), i64(opened.rootGeneration.toLong()) + opened.root, SecretStorage.DEVICE_ONLY)
    }

    private suspend fun localRoot(stored: WrappedKeyring): ByteArray? {
        val value = platform.readSecret(rootName(stored.accountId)) ?: return null
        if (value.size != 8 + ROOT_SIZE || !value.copyOf(8).contentEquals(i64(checkNotNull(stored.keyring).rootGeneration.toLong()))) return null
        return value.copyOfRange(8, value.size)
    }

    private suspend fun newSecret(purpose: String, generation: Int) = Keyring.KeyringSecret(
        purpose = purpose,
        generation = generation,
        secret = RNG.randomBytes(SECRET_SIZE),
        createdAtMillis = Clock.System.now().toEpochMilliseconds(),
    )

    internal companion object {
        /** Signed-content label 7: login.v2 account authorization (docs/keyspaces.md). */
        const val AUTHORIZATION_LABEL = 7L
        const val WRAPPED_KEYRING_KEY = "login_v2_wrapped_keyring"
        const val SECRET_SIZE = 32
        const val ID_SIZE = 16
        const val CAS_ATTEMPTS = 3

        /** The separate secrets a new keyring starts with, each at generation 1. */
        val SECRET_PURPOSES = listOf("mailbox", "archive", "private-state")

        fun platformSecretName(kekHint: ByteArray) = "login.v2.platform-secret." + kekHint.toHex()

        fun rootName(accountId: ByteArray) = "login.v2.root." + accountId.toHex()

        private fun ByteArray.toHex() = joinToString("") { (it.toInt() and 0xff).toString(16).padStart(2, '0') }
    }
}

/** Union of secrets by (purpose, generation); the stored copy wins, and retired is sticky. */
internal fun merge(stored: Keyring, proposed: Keyring): Keyring {
    val byKey = LinkedHashMap<Pair<String, Int>, Keyring.KeyringSecret>()
    for (secret in stored.secrets) byKey[secret.purpose to secret.generation] = secret
    for (secret in proposed.secrets) {
        val key = secret.purpose to secret.generation
        val existing = byKey[key]
        byKey[key] = if (existing == null) secret else existing.copy(retired = existing.retired || secret.retired)
    }
    return stored.copy(secrets = byKey.values.toList())
}

private fun WrappedKeyring.copyWith(envelope: KeyringEnvelope) = copy(keyring = envelope)

private fun Session.withWrappers(added: List<RootWrapper>, replace: Boolean = false): Session {
    val kept = if (replace) added else wrapped.wrappers.filterNot { old -> added.any { it.unlockId.contentEquals(old.unlockId) } } + added
    return Session(accountId, root, wrapped.copy(wrappers = kept), keyring)
}

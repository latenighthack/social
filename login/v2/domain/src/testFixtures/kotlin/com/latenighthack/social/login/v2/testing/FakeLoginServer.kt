package com.latenighthack.social.login.v2.testing

import com.latenighthack.ktcrypto.RNG
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.Secp256r1PublicKey
import com.latenighthack.ktcrypto.decode
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.randomBytes
import com.latenighthack.social.common.domain.verify
import com.latenighthack.social.common.v1.SignedContent
import com.latenighthack.social.login.v2.AccountAuthorization
import com.latenighthack.social.login.v2.AuthenticateResponse
import com.latenighthack.social.login.v2.AuthenticateSocialRequest
import com.latenighthack.social.login.v2.BeginPasskeyAssertionRequest
import com.latenighthack.social.login.v2.BeginPasskeyAssertionResponse
import com.latenighthack.social.login.v2.BeginPasskeyRegistrationRequest
import com.latenighthack.social.login.v2.BeginPasskeyRegistrationResponse
import com.latenighthack.social.login.v2.BindRequest
import com.latenighthack.social.login.v2.BindResponse
import com.latenighthack.social.login.v2.CreateAccountRequest
import com.latenighthack.social.login.v2.CreateAccountResponse
import com.latenighthack.social.login.v2.FinishPasskeyAssertionRequest
import com.latenighthack.social.login.v2.FinishPasskeyRegistrationRequest
import com.latenighthack.social.login.v2.GetWrappedKeyringRequest
import com.latenighthack.social.login.v2.GetWrappedKeyringResponse
import com.latenighthack.social.login.v2.KeyringEnvelope
import com.latenighthack.social.login.v2.ListMethodsRequest
import com.latenighthack.social.login.v2.ListMethodsResponse
import com.latenighthack.social.login.v2.LoginResult
import com.latenighthack.social.login.v2.LoginService
import com.latenighthack.social.login.v2.MethodInfo
import com.latenighthack.social.login.v2.MethodKind
import com.latenighthack.social.login.v2.NoncePurpose
import com.latenighthack.social.login.v2.PasskeyInfo
import com.latenighthack.social.login.v2.PutWrappedKeyringRequest
import com.latenighthack.social.login.v2.PutWrappedKeyringResponse
import com.latenighthack.social.login.v2.RecoverWithCodeRequest
import com.latenighthack.social.login.v2.RemoveMethodRequest
import com.latenighthack.social.login.v2.RemoveMethodResponse
import com.latenighthack.social.login.v2.RequestNonceRequest
import com.latenighthack.social.login.v2.RequestNonceResponse
import com.latenighthack.social.login.v2.RootWrapper
import com.latenighthack.social.login.v2.SetRecoveryCodeRequest
import com.latenighthack.social.login.v2.SetRecoveryCodeResponse
import com.latenighthack.social.login.v2.StartPhoneCodeRequest
import com.latenighthack.social.login.v2.StartPhoneCodeResponse
import com.latenighthack.social.login.v2.UnlockKind
import com.latenighthack.social.login.v2.VerifyPhoneCodeRequest
import com.latenighthack.social.login.v2.WrappedKeyring
import com.latenighthack.social.login.v2.fromByteArray
import com.latenighthack.social.login.v2.toByteArray
import kotlin.io.encoding.Base64
import kotlin.io.encoding.ExperimentalEncodingApi

private typealias R = LoginResult

/**
 * An in-memory login.v2 server following docs/go/login-v2.md closely enough to drive the client:
 * nonces, tickets, label-7 authorizations (verified with the real signature check), CAS keyring
 * writes, wrapper validation, last-route protection and the phone move. A social id token is its
 * subject, the phone code is [PHONE_CODE], a passkey is identified by the `id` in its JSON, and a
 * recovery code by its lookup id (one per account; replacing it drops the old one).
 * Every request is kept in [requests] so tests can check what the client sent.
 */
class FakeLoginServer(val audience: String = "login.v2:test") : LoginService {
    val requests = mutableListOf<Any>()

    private class Method(var info: MethodInfo, var accountId: String, val kind: MethodKind, val subject: String)
    private class Account(var envelope: KeyringEnvelope, val wrappers: MutableMap<String, RootWrapper> = linkedMapOf())
    private class Ticket(val kind: MethodKind, val subject: String, val pending: MethodInfo, var consumedBy: String? = null)

    private val nonces = mutableMapOf<String, NoncePurpose>()
    private val methods = mutableListOf<Method>()
    private val accounts = mutableMapOf<String, Account>()
    private val tickets = mutableMapOf<String, Ticket>()
    private val ceremonies = mutableSetOf<String>()

    /** Serve this instead of the stored envelope (a server rolling an account back). */
    var servedEnvelope: KeyringEnvelope? = null

    fun envelope(accountId: ByteArray): KeyringEnvelope? = accounts[accountId.hex()]?.envelope

    fun wrappers(accountId: ByteArray): List<RootWrapper> = accounts[accountId.hex()]?.wrappers?.values?.toList().orEmpty()

    fun ownerOf(kind: MethodKind, subject: String): String? = methods.firstOrNull { it.kind == kind && it.subject == subject }?.accountId

    override suspend fun requestNonce(request: RequestNonceRequest): RequestNonceResponse {
        requests += request
        val nonce = token()
        nonces[nonce] = request.purpose
        return RequestNonceResponse(result = R.LOGIN_RESULT_OK, nonce = nonce, expiresInSeconds = 300)
    }

    override suspend fun authenticateSocial(request: AuthenticateSocialRequest): AuthenticateResponse {
        requests += request
        if (nonces.remove(request.nonce) != NoncePurpose.NONCE_PURPOSE_OIDC) return AuthenticateResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        return proven(request.kind, request.idToken, if (request.kind == MethodKind.METHOD_KIND_APPLE) "Apple" else "Google")
    }

    override suspend fun startPhoneCode(request: StartPhoneCodeRequest): StartPhoneCodeResponse {
        requests += request
        return StartPhoneCodeResponse(result = R.LOGIN_RESULT_OK, expiresInSeconds = 600)
    }

    override suspend fun verifyPhoneCode(request: VerifyPhoneCodeRequest): AuthenticateResponse {
        requests += request
        if (request.code != PHONE_CODE) return AuthenticateResponse(result = R.LOGIN_RESULT_INVALID)
        return proven(MethodKind.METHOD_KIND_PHONE, request.phoneNumber, "•••• " + request.phoneNumber.takeLast(2))
    }

    override suspend fun beginPasskeyRegistration(request: BeginPasskeyRegistrationRequest): BeginPasskeyRegistrationResponse {
        requests += request
        val ceremony = RNG.randomBytes(32)
        ceremonies += ceremony.hex()
        return BeginPasskeyRegistrationResponse(result = R.LOGIN_RESULT_OK, ceremonyId = ceremony, optionsJson = """{"user":{"name":"${request.displayName}"}}""")
    }

    override suspend fun finishPasskeyRegistration(request: FinishPasskeyRegistrationRequest): AuthenticateResponse {
        requests += request
        if (!ceremonies.remove(request.ceremonyId.hex()) || request.credentialJson.contains("\"results\"")) {
            return AuthenticateResponse(result = R.LOGIN_RESULT_INVALID)
        }
        val credentialId = credentialId(request.credentialJson)
        if (ownerOf(MethodKind.METHOD_KIND_PASSKEY, credentialId.hex()) != null) return AuthenticateResponse(result = R.LOGIN_RESULT_ALREADY_BOUND)
        val name = Regex("\"name\":\"([^\"]*)\"").find(request.credentialJson)?.groupValues?.get(1) ?: "Passkey"
        return proven(MethodKind.METHOD_KIND_PASSKEY, credentialId.hex(), name, credentialId)
    }

    override suspend fun beginPasskeyAssertion(request: BeginPasskeyAssertionRequest): BeginPasskeyAssertionResponse {
        requests += request
        val ceremony = RNG.randomBytes(32)
        ceremonies += ceremony.hex()
        val allow = request.credentialIds.joinToString(",") { "\"${base64Url(it)}\"" }
        return BeginPasskeyAssertionResponse(result = R.LOGIN_RESULT_OK, ceremonyId = ceremony, optionsJson = """{"allowCredentials":[$allow]}""")
    }

    override suspend fun finishPasskeyAssertion(request: FinishPasskeyAssertionRequest): AuthenticateResponse {
        requests += request
        if (!ceremonies.remove(request.ceremonyId.hex()) || request.credentialJson.contains("\"results\"")) {
            return AuthenticateResponse(result = R.LOGIN_RESULT_INVALID)
        }
        val subject = credentialId(request.credentialJson).hex()
        if (ownerOf(MethodKind.METHOD_KIND_PASSKEY, subject) == null) return AuthenticateResponse(result = R.LOGIN_RESULT_INVALID)
        return proven(MethodKind.METHOD_KIND_PASSKEY, subject, "")
    }

    override suspend fun createAccount(request: CreateAccountRequest): CreateAccountResponse {
        requests += request
        val authorization = verified(request.authorization, request.bindTicket) ?: return CreateAccountResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        val operation = authorization.operation?.getCreateAccount() ?: return CreateAccountResponse(result = R.LOGIN_RESULT_INVALID)
        val accountId = authorization.accountId.hex()
        val ticket = tickets[request.bindTicket.sha256Hex()] ?: return CreateAccountResponse(result = R.LOGIN_RESULT_INVALID)
        if (ticket.consumedBy != null) return CreateAccountResponse(result = R.LOGIN_RESULT_INVALID)
        if (accounts.containsKey(accountId)) return CreateAccountResponse(result = R.LOGIN_RESULT_ACCOUNT_EXISTS)
        val keyring = operation.keyring ?: return CreateAccountResponse(result = R.LOGIN_RESULT_INVALID)
        val firstEnvelope = keyring.revision == 1L && keyring.rootGeneration == 1 && keyring.formatVersion == 1
        if (!firstEnvelope || !validWrappers(operation.wrappers, 1, setOf(ticket.pending.methodId.hex()))) {
            return CreateAccountResponse(result = R.LOGIN_RESULT_INVALID)
        }
        val existing = methods.firstOrNull { it.kind == ticket.kind && it.subject == ticket.subject }
        if (existing != null && ticket.kind != MethodKind.METHOD_KIND_PHONE) return CreateAccountResponse(result = R.LOGIN_RESULT_ALREADY_BOUND)
        existing?.let { methods.remove(it) }
        accounts[accountId] = Account(keyring).also { account -> operation.wrappers.forEach { account.wrappers[it.unlockId.hex()] = it } }
        methods += Method(ticket.pending, accountId, ticket.kind, ticket.subject)
        ticket.consumedBy = accountId
        return CreateAccountResponse(result = R.LOGIN_RESULT_OK, method = info(methods.last()))
    }

    override suspend fun bind(request: BindRequest): BindResponse {
        requests += request
        val authorization = verified(request.authorization, request.bindTicket) ?: return BindResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        val operation = authorization.operation?.getBind() ?: return BindResponse(result = R.LOGIN_RESULT_INVALID)
        val accountId = authorization.accountId.hex()
        val ticket = tickets[request.bindTicket.sha256Hex()] ?: return BindResponse(result = R.LOGIN_RESULT_INVALID)
        if (ticket.consumedBy != null) return BindResponse(result = R.LOGIN_RESULT_INVALID)
        val account = accounts[accountId] ?: return BindResponse(result = R.LOGIN_RESULT_UNKNOWN_ACCOUNT)
        if (operation.wrappers.isNotEmpty()) {
            if (operation.expectedRevision != account.envelope.revision) return BindResponse(result = R.LOGIN_RESULT_REVISION_CONFLICT)
            if (!validWrappers(operation.wrappers, account.envelope.rootGeneration, setOf(ticket.pending.methodId.hex()))) {
                return BindResponse(result = R.LOGIN_RESULT_INVALID)
            }
        }
        val existing = methods.firstOrNull { it.kind == ticket.kind && it.subject == ticket.subject }
        if (existing != null && existing.accountId == accountId) {
            ticket.consumedBy = accountId
            return BindResponse(result = R.LOGIN_RESULT_OK, method = info(existing))
        }
        if (existing != null && ticket.kind != MethodKind.METHOD_KIND_PHONE) return BindResponse(result = R.LOGIN_RESULT_ALREADY_BOUND)
        existing?.let { methods.remove(it) }
        methods += Method(ticket.pending, accountId, ticket.kind, ticket.subject)
        operation.wrappers.forEach { account.wrappers[it.unlockId.hex()] = it }
        ticket.consumedBy = accountId
        return BindResponse(result = R.LOGIN_RESULT_OK, method = info(methods.last()))
    }

    override suspend fun listMethods(request: ListMethodsRequest): ListMethodsResponse {
        requests += request
        val authorization = signed(request.authorization) ?: return ListMethodsResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        if (authorization.operation?.getListMethods() == null) return ListMethodsResponse(result = R.LOGIN_RESULT_INVALID)
        val accountId = authorization.accountId.hex()
        val account = accounts[accountId] ?: return ListMethodsResponse(result = R.LOGIN_RESULT_UNKNOWN_ACCOUNT)
        val current = account.wrappers.values.filter { it.rootGeneration == account.envelope.rootGeneration }
        return ListMethodsResponse(
            result = R.LOGIN_RESULT_OK,
            methods = methods.filter { it.accountId == accountId }.map(::info),
            keyringRevision = account.envelope.revision,
            platformSecretWrappers = current.count { it.kind == UnlockKind.UNLOCK_KIND_PLATFORM_SECRET },
            passkeyPrfWrappers = current.count { it.kind == UnlockKind.UNLOCK_KIND_PASSKEY_PRF },
            recoveryCodeWrappers = current.count { it.kind == UnlockKind.UNLOCK_KIND_RECOVERY_CODE },
        )
    }

    override suspend fun removeMethod(request: RemoveMethodRequest): RemoveMethodResponse {
        requests += request
        val authorization = signed(request.authorization) ?: return RemoveMethodResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        val operation = authorization.operation?.getRemoveMethod() ?: return RemoveMethodResponse(result = R.LOGIN_RESULT_INVALID)
        val accountId = authorization.accountId.hex()
        val account = accounts[accountId] ?: return RemoveMethodResponse(result = R.LOGIN_RESULT_UNKNOWN_ACCOUNT)
        val owned = methods.filter { it.accountId == accountId }
        val method = owned.firstOrNull { it.info.methodId.contentEquals(operation.methodId) } ?: return RemoveMethodResponse(result = R.LOGIN_RESULT_NOT_FOUND)
        if (owned.size == 1) return RemoveMethodResponse(result = R.LOGIN_RESULT_LAST_METHOD)
        val current = account.wrappers.values.filter { it.rootGeneration == account.envelope.rootGeneration }
        if (current.size == 1 && current.single().unlockId.contentEquals(operation.methodId)) return RemoveMethodResponse(result = R.LOGIN_RESULT_LAST_UNLOCK_ROUTE)
        methods.remove(method)
        account.wrappers.remove(operation.methodId.hex())
        return RemoveMethodResponse(result = R.LOGIN_RESULT_OK)
    }

    override suspend fun putWrappedKeyring(request: PutWrappedKeyringRequest): PutWrappedKeyringResponse {
        requests += request
        val authorization = signed(request.authorization) ?: return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        val operation = authorization.operation?.getPutWrappedKeyring() ?: return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_INVALID)
        val account = accounts[authorization.accountId.hex()] ?: return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_UNKNOWN_ACCOUNT)
        if (operation.expectedRevision != account.envelope.revision) {
            return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_REVISION_CONFLICT, revision = account.envelope.revision)
        }
        val keyring = operation.keyring
        if (keyring != null && (keyring.revision != operation.expectedRevision + 1 || keyring.rootGeneration != account.envelope.rootGeneration)) {
            return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_INVALID)
        }
        val owned = methods.filter { it.accountId == authorization.accountId.hex() }.map { it.info.methodId.hex() }.toSet()
        if (!validWrappers(operation.putWrappers, account.envelope.rootGeneration, owned)) return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_INVALID)
        val before = account.wrappers.size
        val wrappers = LinkedHashMap(account.wrappers)
        operation.deleteUnlockIds.forEach { wrappers.remove(it.hex()) }
        operation.putWrappers.forEach { wrappers[it.unlockId.hex()] = it }
        if (before > 0 && wrappers.isEmpty()) return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_LAST_UNLOCK_ROUTE)
        account.wrappers.clear()
        account.wrappers.putAll(wrappers)
        keyring?.let { account.envelope = it }
        return PutWrappedKeyringResponse(result = R.LOGIN_RESULT_OK, revision = account.envelope.revision)
    }

    override suspend fun getWrappedKeyring(request: GetWrappedKeyringRequest): GetWrappedKeyringResponse {
        requests += request
        val authorization = signed(request.authorization) ?: return GetWrappedKeyringResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        if (authorization.operation?.getGetWrappedKeyring() == null) return GetWrappedKeyringResponse(result = R.LOGIN_RESULT_INVALID)
        val accountId = authorization.accountId.hex()
        accounts[accountId] ?: return GetWrappedKeyringResponse(result = R.LOGIN_RESULT_UNKNOWN_ACCOUNT)
        return GetWrappedKeyringResponse(result = R.LOGIN_RESULT_OK, keyring = wrapped(accountId))
    }

    override suspend fun setRecoveryCode(request: SetRecoveryCodeRequest): SetRecoveryCodeResponse {
        requests += request
        val authorization = signed(request.authorization) ?: return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_UNAUTHORIZED)
        val operation = authorization.operation?.getSetRecoveryCode() ?: return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_INVALID)
        val accountId = authorization.accountId.hex()
        val account = accounts[accountId] ?: return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_UNKNOWN_ACCOUNT)
        val wrapper = operation.wrapper
        val recoveryWrapper = wrapper != null && wrapper.kind == UnlockKind.UNLOCK_KIND_RECOVERY_CODE &&
            validWrappers(listOf(wrapper), account.envelope.rootGeneration, setOf(wrapper.unlockId.hex()))
        if (operation.lookupId.size != 32 || !recoveryWrapper) return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_INVALID)
        if (operation.expectedRevision != account.envelope.revision) return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_REVISION_CONFLICT)
        if (ownerOf(MethodKind.METHOD_KIND_RECOVERY_CODE, operation.lookupId.hex()).let { it != null && it != accountId }) {
            return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_INVALID)
        }
        methods.filter { it.accountId == accountId && it.kind == MethodKind.METHOD_KIND_RECOVERY_CODE }.forEach {
            methods.remove(it)
            account.wrappers.remove(it.info.methodId.hex())
        }
        val method = Method(MethodInfo(methodId = wrapper.unlockId, kind = MethodKind.METHOD_KIND_RECOVERY_CODE, label = "Recovery code"), accountId,
            MethodKind.METHOD_KIND_RECOVERY_CODE, operation.lookupId.hex())
        methods += method
        account.wrappers[wrapper.unlockId.hex()] = wrapper
        return SetRecoveryCodeResponse(result = R.LOGIN_RESULT_OK, method = info(method))
    }

    override suspend fun recoverWithCode(request: RecoverWithCodeRequest): AuthenticateResponse {
        requests += request
        val bound = methods.firstOrNull { it.kind == MethodKind.METHOD_KIND_RECOVERY_CODE && it.subject == request.lookupId.hex() }
            ?: return AuthenticateResponse(result = R.LOGIN_RESULT_INVALID)
        return AuthenticateResponse(result = R.LOGIN_RESULT_OK, method = info(bound), keyring = wrapped(bound.accountId))
    }

    private suspend fun proven(kind: MethodKind, subject: String, label: String, credentialId: ByteArray? = null): AuthenticateResponse {
        val bound = methods.firstOrNull { it.kind == kind && it.subject == subject }
        if (bound != null) {
            // A bound phone number also gets a ticket: redeeming it elsewhere moves the number.
            val ticket = if (kind == MethodKind.METHOD_KIND_PHONE) newTicket(kind, subject, bound.info) else ByteArray(0)
            return AuthenticateResponse(result = R.LOGIN_RESULT_OK, method = info(bound), keyring = wrapped(bound.accountId), bindTicket = ticket)
        }
        val pending = MethodInfo(
            methodId = RNG.randomBytes(16),
            kind = kind,
            label = label,
            passkey = credentialId?.let { PasskeyInfo(credentialId = it) },
        )
        return AuthenticateResponse(result = R.LOGIN_RESULT_NEEDS_BINDING, bindTicket = newTicket(kind, subject, pending), bindTicketExpiresInSeconds = 600, method = pending)
    }

    private suspend fun newTicket(kind: MethodKind, subject: String, pending: MethodInfo): ByteArray {
        val raw = RNG.randomBytes(32)
        tickets[raw.sha256Hex()] = Ticket(kind, subject, pending.copy(methodId = RNG.randomBytes(16).takeIf { pending.methodId.isEmpty() } ?: pending.methodId))
        return raw
    }

    private fun wrapped(accountId: String): WrappedKeyring {
        val account = checkNotNull(accounts[accountId])
        val envelope = servedEnvelope ?: account.envelope
        return WrappedKeyring(
            accountId = accountId.unhex(),
            keyring = envelope,
            wrappers = account.wrappers.values.filter { it.rootGeneration == envelope.rootGeneration },
        )
    }

    private fun info(method: Method): MethodInfo {
        val passkey = method.info.passkey ?: return method.info
        val hasUnlock = accounts[method.accountId]?.wrappers?.containsKey(method.info.methodId.hex()) == true
        return method.info.copy(passkey = passkey.copy(hasUnlock = hasUnlock))
    }

    /** [ownedIds]: method ids a PASSKEY_PRF or RECOVERY_CODE wrapper may name (the kinds are not cross-checked here). */
    private fun validWrappers(wrappers: List<RootWrapper>, generation: Int, ownedIds: Set<String>): Boolean = wrappers.all {
        it.unlockId.size == 16 && it.rootGeneration == generation && it.formatVersion == 1 && it.ciphertext.size == 60 &&
            when (it.kind) {
                UnlockKind.UNLOCK_KIND_PLATFORM_SECRET -> it.kekHint.size <= 32
                UnlockKind.UNLOCK_KIND_PASSKEY_PRF, UnlockKind.UNLOCK_KIND_RECOVERY_CODE -> it.kekHint.isEmpty() && it.unlockId.hex() in ownedIds
                else -> false
            }
    }

    /** §3.1 for CreateAccount and Bind: signature by the payload's own key, audience, ticket hash. */
    private suspend fun verified(signed: SignedContent?, bindTicket: ByteArray): AccountAuthorization? {
        val authorization = checked(signed) ?: return null
        if (authorization.challenge.isNotEmpty() || !authorization.bindTicketHash.contentEquals(SHA256.digest(bindTicket))) return null
        return authorization
    }

    /** §3.1 for the nonce-guarded RPCs. */
    private suspend fun signed(signed: SignedContent?): AccountAuthorization? {
        val authorization = checked(signed) ?: return null
        if (authorization.bindTicketHash.isNotEmpty() || nonces.remove(authorization.challenge) != NoncePurpose.NONCE_PURPOSE_ACCOUNT_PROOF) return null
        return authorization
    }

    private suspend fun checked(signed: SignedContent?): AccountAuthorization? {
        if (signed == null) return null
        val authorization = AccountAuthorization.fromByteArray(signed.content)
        if (authorization.audience != audience || authorization.accountId.size != 33) return null
        val key = Secp256r1PublicKey.decode(authorization.accountId)
        return authorization.takeIf { verify(signed, 7L, key) }
    }

    private suspend fun token(): String = base64Url(RNG.randomBytes(32))

    companion object {
        const val PHONE_CODE = "123456"

        @OptIn(ExperimentalEncodingApi::class)
        fun base64Url(bytes: ByteArray): String = Base64.UrlSafe.encode(bytes).trimEnd('=')

        @OptIn(ExperimentalEncodingApi::class)
        fun credentialId(json: String): ByteArray {
            val id = Regex("\"id\":\"([^\"]+)\"").find(json)?.groupValues?.get(1) ?: error("no credential id")
            return Base64.UrlSafe.withPadding(Base64.PaddingOption.ABSENT_OPTIONAL).decode(id)
        }
    }
}

internal fun ByteArray.hex(): String = joinToString("") { (it.toInt() and 0xff).toString(16).padStart(2, '0') }

private fun String.unhex(): ByteArray = ByteArray(length / 2) { substring(2 * it, 2 * it + 2).toInt(16).toByte() }

private suspend fun ByteArray.sha256Hex(): String = SHA256.digest(this).hex()

package com.latenighthack.social.profiles.domain

import com.latenighthack.social.observability.*

import kotlinx.coroutines.flow.asStateFlow

import com.latenighthack.social.runtime.withAccount
import com.latenighthack.social.runtime.requireOperationOwner

import com.latenighthack.ktcrypto.ECDH
import com.latenighthack.ktcrypto.Secp256r1
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.Secp256r1PublicKey
import com.latenighthack.ktcrypto.decode
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.fromPrivateKey
import com.latenighthack.ktcrypto.generate
import com.latenighthack.lockers.common.RoomKeying
import com.latenighthack.lockers.common.v1.LockScope
import com.latenighthack.lockers.common.v1.LockScopeKind
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.connector.TypedLockerClient
import com.latenighthack.lockers.connector.TypedLockerUpdate
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.common.domain.sign as signContent
import com.latenighthack.social.common.v1.SignedContent
import com.latenighthack.social.runtime.DomainLifecycle
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileBuilder
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.ProfileSource
import com.latenighthack.social.profiles.v1.copy
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.profiles.v1.toByteArray
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import com.latenighthack.social.runtime.TaskHealth
import com.latenighthack.social.runtime.recoverTask
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.coroutineScope

/**
 * Owns the user's profile key pairs (kept in memory, sourced from the account room) and drives
 * profile writes: it stores each `(id, private key)` as a [ProfileSource] locker in the account
 * room and writes signed [Profile] disclosures to each profile's own key-locked room. Its key
 * material is handed to the client through a [ProfileKeySource] wrapping this manager.
 */
class MyProfilesManagerImpl(
    private val account: AccountManager,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Default),
) : MyProfilesManager, DomainLifecycle, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    override fun start(lockers: LockersClient) = run { socialTelemetry.event("profiles", "start"); (run observedOperation@ {
        runner.start(lockers) {
        _isLoaded.value = false
             recoverTask(mutableTaskHealth) { run() } }

        }) }
    override fun stop() = run { socialTelemetry.event("profiles", "stop"); (run observedOperation@ {
        runner.stop()
        _isLoaded.value = false

        }) }
    override fun watchProfile(id: ProfileId): Flow<Profile?>  = (combine(_profiles, account.owner, loadedOwner, account.generation, loadedGeneration) { profiles, current, loaded, epoch, loadedEpoch ->
            if (current != null && current == loaded && epoch == loadedEpoch) profiles[id] else null
        }.distinctUntilChanged()).socialObserved(socialTelemetry, "profiles")
    override fun watchProfiles(ids: List<ProfileId>): Flow<List<Profile?>>  = (combine(_profiles, account.owner, loadedOwner, account.generation, loadedGeneration) { profiles, current, loaded, epoch, loadedEpoch ->
            ids.map { if (current != null && current == loaded && epoch == loadedEpoch) profiles[it] else null }
        }.distinctUntilChanged()).socialObserved(socialTelemetry, "profiles")
    override suspend fun createProfile(displayName: String): ProfileId = socialTelemetry.measure("profiles", "createProfile") { (account.withAccount { runner.command { createProfileOwned(displayName) } }) }
    override suspend fun updateProfile(profileId: ProfileId, builder: ProfileBuilder.() -> Unit): Unit = socialTelemetry.measure("profiles", "updateProfile") { (account.withAccount { runner.command { updateProfileOwned(profileId, builder) } }) }


    // In-memory profile keys (immutable-swap for consistent reads from writeKey).
    private val keyPairs = MutableStateFlow<Map<ProfileId, Secp256r1KeyPair>>(emptyMap())

    private val _profiles = MutableStateFlow<Map<ProfileId, Profile>>(emptyMap())
    private val _isLoaded = MutableStateFlow(false)
    private val loadedOwner = MutableStateFlow<String?>(null)
    private val loadedGeneration = MutableStateFlow(-1L)
    private fun ownsKeys() = account.owner.value != null && account.owner.value == loadedOwner.value &&
        account.generation.value == loadedGeneration.value

    private val mutableTaskHealth = kotlinx.coroutines.flow.MutableStateFlow<TaskHealth>(TaskHealth.Idle)
    override val taskHealth = mutableTaskHealth.asStateFlow()
    private val runner = com.latenighthack.social.runtime.ManagerRunner(scope)
    private val lockers: LockersClient? get() = runner.token as? LockersClient

    override val isLoaded: StateFlow<Boolean> = _isLoaded.asStateFlow()


    override suspend fun stopAndJoin() {
        runner.stopAndJoin()
    }

    override suspend fun deriveSharedSecret(profileId: ProfileId, peerPublicKey: ByteArray): ByteArray? {
        if (!ownsKeys()) return null
        val keyPair = keyPairs.value[profileId] ?: return null
        val peer = Secp256r1PublicKey.decode(peerPublicKey)
        val secret = Secp256r1.ECDH.sharedSecret(keyPair.privateKey, peer)
        return secret.takeIf { ownsKeys() }
    }

    override suspend fun sign(profileId: ProfileId, label: Long, content: ByteArray): SignedContent? =
        if (!ownsKeys()) null else keyPairs.value[profileId]?.let {
            signContent(it, label, content).takeIf { ownsKeys() }
        }

    override fun getProfileList(): Flow<List<ProfileId>> =
        combine(_profiles, account.owner, loadedOwner, account.generation, loadedGeneration) { profiles, current, loaded, epoch, loadedEpoch ->
            if (current != null && current == loaded && epoch == loadedEpoch) profiles.keys.toList() else emptyList()
        }.distinctUntilChanged()

    override fun watchLoadedProfiles(): Flow<List<ProfileId>?> =
        // Any change re-reads every state flow's current value, so the result is one snapshot. The
        // writers keep it consistent: the list is complete before [_isLoaded] turns true, and
        // [_isLoaded] turns false before the list is reset.
        combine(_profiles, _isLoaded, account.owner, account.generation, loadedOwner) { _, _, _, _, _ -> loadedProfilesSnapshot() }
            .combine(loadedGeneration) { _, _ -> loadedProfilesSnapshot() }
            .distinctUntilChanged()

    private fun loadedProfilesSnapshot(): List<ProfileId>? {
        val current = account.owner.value
        val consistent = current != null && current == loadedOwner.value && account.generation.value == loadedGeneration.value
        return if (consistent && _isLoaded.value) _profiles.value.keys.toList() else null
    }

    override suspend fun hasProfileCached(): Boolean {
        val lockers = lockers ?: return false
        val accountRoom = account.localAccountRoom() ?: return false
        return lockers.getAllKnownLockers().any { update ->
            update.roomId.rawValue.contentEquals(accountRoom.rawValue) &&
                update.lockerId.keyspace?.value == ProfileKeyspaces.PROFILE_SOURCE.value
        }
    }

    override fun getProfile(id: ProfileId): Profile? = if (ownsKeys()) _profiles.value[id] else null


    override fun getProfiles(ids: List<ProfileId>): List<Profile?> =
        ids.map { getProfile(it) }


    /** The write key for a profile room whose authority matches one of our profiles. */
    internal fun writeKey(roomId: RoomId, lockerId: LockerId): Secp256r1KeyPair? {
        if (!ownsKeys()) return null
        val authority = RoomKeying.authorityKey(roomId) ?: return null
        return keyPairs.value[ProfileId { rawValue = authority }]
    }

    private suspend fun run() {
        combine(account.lifecycle, account.generation) { state, epoch -> (state as? AccountManager.Lifecycle.Ready) to epoch }
                    .distinctUntilChanged { old, new ->
                        old.first?.accountId?.toList() == new.first?.accountId?.toList() && old.second == new.second
                    }.collectLatest { (ready, epoch) ->
                val accountRoom = ready?.privateRoom
                _isLoaded.value = false
                keyPairs.value = emptyMap()
                _profiles.value = emptyMap()
                loadedOwner.value = ready?.accountId?.joinToString("") { (it.toInt() and 255).toString(16).padStart(2, '0') }
                        loadedGeneration.value = epoch
                        if (loadedOwner.value != account.owner.value || epoch != account.generation.value) return@collectLatest
                if (accountRoom == null) return@collectLatest
                val client = lockers ?: return@collectLatest
                coroutineScope {
                    val observers = mutableMapOf<ProfileId, Job>()
                    var previous = emptySet<ProfileId>()
                    // The confirmation behind [isLoaded], as in contacts: the connector confirms a
                    // subscription only once it has applied the room's server snapshot to the cache.
                    // Offline it never returns, and cached sources keep loading through watchAll.
                    val confirmed = MutableStateFlow(false)
                    launch {
                        sourceClient(client).subscribeToRoom(accountRoom, waitForSubscription = true)
                        confirmed.value = true
                    }
                    var confirmedApplied = false
                    combine(sourceClient(client).watchAll(accountRoom), confirmed) { sources, ok -> sources to ok }.collect { (cachedSources, ok) ->
                        // Once confirmed, re-read the cache: it holds the server snapshot, which
                        // [cachedSources] may predate.
                        val sources = if (ok) sourceClient(client).watchAll(accountRoom).first() else cachedSources
                        val ids = sources.values.mapNotNull { it.profileId }.toSet()
                        val removed = previous - ids
                        removed.forEach { observers.remove(it)?.cancel() }
                        keyPairs.update { it - removed }
                        _profiles.update { it - removed }
                        loadProfiles(accountRoom, sources.values, confirm = ok && !confirmedApplied)
                        for (id in ids) if (id !in observers) {
                            observers[id] = launch {
                                profileClient(client).watch(id.toRoomId(), id.toProfileLockerId()).collect { value ->
                                    val profile = when (value) {
                                        is TypedLockerUpdate.Present -> value.value
                                        is TypedLockerUpdate.Deleted -> Profile { }
                                    }
                                    _profiles.update { it + (id to profile) }
                                }
                            }
                        }
                        previous = ids
                        if (ok) {
                            confirmedApplied = true
                            _isLoaded.value = true
                        }
                    }
                }
            }
    }

    /**
     * Loads [sources]' keys and cached profiles. With [confirm], each profile room's server snapshot
     * is applied first, so every profile the server holds is in [_profiles] when this returns.
     */
    private suspend fun loadProfiles(accountRoom: RoomId, sources: Collection<ProfileSource>, confirm: Boolean) {
        val lockers = lockers ?: return
        val sourceClient = sourceClient(lockers)
        val profileClient = profileClient(lockers)
        // no ACK wait: offline, cached profile sources must still load (reconnect reconciles the sub)
        sourceClient.subscribeToRoom(accountRoom, waitForSubscription = false)

        for (source in sources) {
            val profileId = source.profileId ?: continue
            val privateBytes = if (source.encryptedPrivateKey.isNotEmpty()) {
                account.unprotectSecret("profile/${profileId.rawValue.toList()}", source.encryptedPrivateKey)
            } else source.privateKey
            val keyPair = Secp256r1KeyPair.fromPrivateKey(privateBytes) ?: continue
            account.requireOperationOwner()
        keyPairs.update { it + (profileId to keyPair) }
            profileClient.subscribeToRoom(profileId.toRoomId(), waitForSubscription = confirm)
            val cached = profileClient.watch(profileId.toRoomId(), profileId.toProfileLockerId()).first()
            if (cached is TypedLockerUpdate.Present) {
                _profiles.update { it + (profileId to cached.value) }
            }
            if (source.encryptedPrivateKey.isEmpty() && source.privateKey.isNotEmpty()) {
                CoroutineScope(currentCoroutineContext()).launch {
                    val encrypted = account.protectSecret("profile/${profileId.rawValue.toList()}", privateBytes)
                    sourceClient.updateLocker(accountRoom, profileId.toSourceLockerId()) {
                        it.copy { privateKey = ByteArray(0); encryptedPrivateKey = encrypted }
                    }
                }
            }
        }
    }


    private suspend fun createProfileOwned(displayName: String): ProfileId {
        val lockers = lockers ?: error("createProfile requires start(lockers) first")
        val accountRoom = (account.lifecycle.value as? AccountManager.Lifecycle.Ready)?.privateRoom
            ?: error("account must be Ready to create a profile")

        val owner = account.owner.value
        val commandGeneration = account.generation.value
        combine(loadedOwner, _isLoaded, account.generation, loadedGeneration) { loaded, ready, epoch, loadedEpoch -> loaded == owner && ready && epoch == loadedEpoch }.first { it }
        val keyPair = Secp256r1KeyPair.generate()
        val publicKey = keyPair.publicKey.encode()
        val privateKeyBytes = keyPair.privateKey.encode()
        val profileId = ProfileId { rawValue = publicKey }
        account.requireOperationOwner()
        keyPairs.update { it + (profileId to keyPair) }

        val encrypted = account.protectSecret("profile/${profileId.rawValue.toList()}", privateKeyBytes)
        // The account room lock authenticates writes; encryption provides confidentiality.
        val sourceClient = sourceClient(lockers)
        sourceClient.subscribeToRoom(accountRoom)
        sourceClient.updateLocker(accountRoom, profileId.toSourceLockerId()) {
            check(account.owner.value == owner && account.generation.value == commandGeneration)
            it.copy {
                this.profileId = profileId
                privateKey = ByteArray(0)
                encryptedPrivateKey = encrypted
            }
        }

        // Lock the profile's own room and write the initial signed disclosure.
        val profileClient = profileClient(lockers)
        ensureProfileRoom(profileClient, profileId, keyPair)
        val disclosure = Disclosures.sign(keyPair, profileId, displayNamePayload(displayName))
        val profile = profileClient.updateLocker(profileId.toRoomId(), profileId.toProfileLockerId()) {
            it.copy { disclosures = listOf(disclosure) }
        } ?: Profile { disclosures = listOf(disclosure) }
        check(account.owner.value == owner) { "account changed during profile creation" }
        _profiles.update { it + (profileId to profile) }

        return profileId
    }


    private suspend fun updateProfileOwned(profileId: ProfileId, builder: ProfileBuilder.() -> Unit) {
        val lockers = lockers ?: error("updateProfile requires start(lockers) first")
        check(ownsKeys()) { "account is signed out" }
        val keyPair = keyPairs.value[profileId] ?: error("unknown profile")

        val client = profileClient(lockers)
        val stored = com.latenighthack.social.runtime.rebasedUpdate(
            client.getLocker(profileId.toRoomId(), profileId.toProfileLockerId()) ?: Profile { },
            prepare = { current ->
                val built = current.copy(builder)
                val signed = built.disclosures.map {
                    Disclosures.sign(keyPair, profileId, Profile.DisclosurePayload.fromByteArray(it.content))
                }
                built.copy { disclosures = signed }
            },
            commit = { transform -> client.updateLocker(profileId.toRoomId(), profileId.toProfileLockerId(), builder = transform) },
        )
        account.requireOperationOwner()
        _profiles.update { it + (profileId to stored) }
    }

    private suspend fun ensureProfileRoom(
        profileClient: TypedLockerClient<Profile>,
        profileId: ProfileId,
        keyPair: Secp256r1KeyPair,
    ) {
        val roomId = profileId.toRoomId()
        profileClient.subscribeToRoom(roomId)
        // Lock only the profile-content keyspace to the profile key (grant signed by the room
        // authority — the same profile key — so it is accepted on a public-keyed room without a
        // room-scope lock). Leaving the room otherwise open lets others drop sealed invites into
        // the unlocked inbox keyspace; a re-lock is a no-op.
        profileClient.lockLocker(
            roomId,
            LockScope(kind = LockScopeKind.LOCK_SCOPE_KEYSPACE, keyspace = ProfileKeyspaces.PROFILE),
            keyPair,
            parentKeyPair = keyPair,
        )
    }

    private fun displayNamePayload(name: String) = Profile.DisclosurePayload(
        content = Profile.DisclosurePayload.OneOfContent.displayName(
            Profile.DisclosurePayload.DisplayName(value = name),
        ),
    )

    private fun sourceClient(lockers: LockersClient): TypedLockerClient<ProfileSource> =
        lockers.typed(ProfileKeyspaces.PROFILE_SOURCE, ProfileSource::toByteArray, ProfileSource.Companion::fromByteArray)

    private fun profileClient(lockers: LockersClient): TypedLockerClient<Profile> =
        lockers.typed(ProfileKeyspaces.PROFILE, Profile::toByteArray, Profile.Companion::fromByteArray)
}

// Manager recovery / untrusted input boundaries catch transport-specific failures; cancellation escapes.
@file:Suppress("TooGenericExceptionCaught")

package com.latenighthack.social.profiles.domain

import com.latenighthack.social.observability.*

import kotlinx.coroutines.flow.asStateFlow

import com.latenighthack.ktcrypto.Secp256r1PublicKey
import com.latenighthack.ktcrypto.decode
import com.latenighthack.ktstore.Database
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.connector.TypedLockerClient
import com.latenighthack.lockers.connector.TypedLockerUpdate
import com.latenighthack.social.runtime.DomainLifecycle
import com.latenighthack.social.profiles.v1.LocalProfile
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.copy
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.profiles.v1.toByteArray
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import com.latenighthack.social.runtime.TaskHealth
import com.latenighthack.social.runtime.recoverTask
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch

/**
 * Observes profile lockers and mirrors them into memory + a persistent [ProfileStore]. Profiles
 * are loaded from the cache proactively at start, then each cached or observed profile is followed
 * through the connector's snapshot watch; updates are parsed and stored verbatim (verification
 * deferred).
 */
class ProfilesManagerImpl(
    private val database: Database,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Default),
) : ProfilesManager, DomainLifecycle, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    override suspend fun prepare() = socialTelemetry.measure("profiles", "prepare") { (run observedOperation@ {
        store.prepare()

        }) }
    override fun start(lockers: LockersClient) = run { socialTelemetry.event("profiles", "start"); (run observedOperation@ {
        runner.start(lockers) {
             recoverTask(mutableTaskHealth) {
            if (ready.isCancelled) ready = CompletableDeferred()
            try {
            val client = profileClient(lockers)
            val cached = store.getAllProfiles()
            _profiles.value = buildMap {
                cached.forEach { local -> local.profileId?.let { put(it, local.profile ?: Profile { }) } }
            }
            if (!ready.isCompleted) ready.complete(Unit)

            // The connector restores its own subscriptions when it is created, so a change made
            // while this device was offline can be accepted before this runs. Follow each profile
            // through the connector's local snapshot rather than its live-only change stream.
            followed.update { ids -> ids + cached.mapNotNull { it.profileId } }
            val following = mutableSetOf<ProfileId>()
            followed.collect { ids ->
                ids.filter { following.add(it) }.forEach { launch { follow(client, it) } }
            }
            } catch (failure: Exception) {
                if (!ready.isCompleted) ready.completeExceptionally(failure)
                throw failure
            }
        } }

        }) }
    override fun stop() = run { socialTelemetry.event("profiles", "stop"); (run observedOperation@ {
        runner.stop()
        followed.value = emptySet()

        }) }
    override suspend fun observe(profileId: ProfileId): Unit = socialTelemetry.measure("profiles", "observe") { (runner.command { observeOwned(profileId) }) }
    override fun getProfile(id: ProfileId): Profile?  = run { socialTelemetry.event("profiles", "cache"); (_profiles.value[id]) }
    override fun watchProfile(id: ProfileId): Flow<Profile?>  = (_profiles.map { it[id] }.distinctUntilChanged()).socialObserved(socialTelemetry, "profiles")
    override fun watchProfiles(ids: List<ProfileId>): Flow<List<Profile?>>  = (_profiles.map { current -> ids.map { current[it] } }.distinctUntilChanged()).socialObserved(socialTelemetry, "profiles")


    private val store = ProfileStore(database)

    private val _profiles = MutableStateFlow<Map<ProfileId, Profile>>(emptyMap())

    // Profiles to mirror: cached at start plus observed. Each is followed once per generation.
    private val followed = MutableStateFlow<Set<ProfileId>>(emptySet())

    private val mutableTaskHealth = kotlinx.coroutines.flow.MutableStateFlow<TaskHealth>(TaskHealth.Idle)
    override val taskHealth = mutableTaskHealth.asStateFlow()
    private val runner = com.latenighthack.social.runtime.ManagerRunner(scope)
    private val lockers: LockersClient? get() = runner.token as? LockersClient
    // Completes once the cache has been loaded — gates all store access.
    private var ready = CompletableDeferred<Unit>()


    override suspend fun stopAndJoin() {
        runner.stopAndJoin()
        followed.value = emptySet()
    }


    private fun observeOwned(profileId: ProfileId) {
        lockers ?: error("observe requires start(lockers) first")
        followed.update { it + profileId }
    }

    /**
     * Mirrors one profile from the connector's local snapshot, which subscribes to its room and
     * re-reads on every accepted change, so nothing accepted before this collects is missed. No
     * ACK wait: offline, cached profiles still load. A locker that has never been present is only
     * not yet hydrated, so absence counts as a deletion only after the profile was seen.
     */
    private suspend fun follow(client: TypedLockerClient<Profile>, profileId: ProfileId) {
        var seen = false
        client.watch(profileId.toRoomId(), profileId.toProfileLockerId()).collect { update ->
            when (update) {
                is TypedLockerUpdate.Present -> { seen = true; ingest(profileId, update.value) }
                is TypedLockerUpdate.Deleted -> if (seen) {
                    ready.await()
                    _profiles.value = _profiles.value - profileId
                    store.removeProfile(profileId)
                }
            }
        }
    }


    override fun getProfiles(ids: List<ProfileId>): List<Profile?> =
        _profiles.value.let { current -> ids.map { current[it] } }


    private suspend fun ingest(profileId: ProfileId, profile: Profile) {
        ready.await()
        val verified = verifyDisclosures(profileId, profile)
        // Persist before publishing, so a profile visible in memory is already cached.
        store.saveProfile(LocalProfile {
            this.profileId = profileId
            this.profile = verified
        })
        _profiles.value = _profiles.value + (profileId to verified)
    }

    /** Keep only disclosures carrying a valid signature by the profile's own key (its id). */
    private suspend fun verifyDisclosures(profileId: ProfileId, profile: Profile): Profile = socialTelemetry.measure("profiles", "verifyDisclosures") {
        val key = Secp256r1PublicKey.decode(profileId.rawValue)
        val kept = profile.disclosures.filter { Disclosures.verify(it, key) }
        if (kept.size != profile.disclosures.size) result("invalid_signature")
        profile.copy { disclosures = kept }
    }

    private fun profileClient(lockers: LockersClient): TypedLockerClient<Profile> =
        lockers.typed(ProfileKeyspaces.PROFILE, Profile::toByteArray, Profile.Companion::fromByteArray)
}

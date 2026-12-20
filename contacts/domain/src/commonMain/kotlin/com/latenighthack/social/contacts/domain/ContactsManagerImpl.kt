// kotlin.time.Clock replaces kotlinx-datetime's (removed in datetime 0.7): stdlib-only, still
// experimental on Kotlin 2.2.x. Only .now().toEpochMilliseconds() is used.
@file:OptIn(kotlin.time.ExperimentalTime::class)

package com.latenighthack.social.contacts.domain

import com.latenighthack.social.observability.*

import kotlinx.coroutines.flow.asStateFlow

import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.connector.TypedLockerClient
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.contacts.v1.ContactRecord
import com.latenighthack.social.contacts.v1.fromByteArray
import com.latenighthack.social.contacts.v1.toByteArray
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.runtime.DomainLifecycle
import com.latenighthack.social.runtime.withAccount
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import com.latenighthack.social.runtime.TaskHealth
import com.latenighthack.social.runtime.recoverTask
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.launch
import kotlinx.coroutines.flow.flatMapLatest
import kotlinx.coroutines.flow.flowOf
import kotlin.time.Clock

/**
 * Keeps the user's friend/block list as one [ContactRecord] locker per profile in the account room,
 * keyed by profile id. Writes are authorized by the account key already in the client's key-source
 * chain (the account room is locked to that key), so contacts needs no key source of its own and the
 * records are stored unsigned. Friend and block are independent fields: a mutation reads the current
 * record and rewrites only its own field, so setting one never clears the other. Resumable: [start]
 * subscribes the account room, [stop] leaves the manager reusable.
 */
class ContactsManagerImpl(
    private val account: AccountManager,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Default),
) : ContactsManager, DomainLifecycle, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    override fun start(lockers: LockersClient) = run { socialTelemetry.event("contacts", "start"); (run observedOperation@ {
        runner.start(lockers) {
        _isLoaded.value = false
             recoverTask(mutableTaskHealth) { run(lockers) } }

        }) }
    override fun stop() = run { socialTelemetry.event("contacts", "stop"); (run observedOperation@ {
        runner.stop()
        _isLoaded.value = false

        }) }
    override suspend fun add(profileId: ProfileId): Unit = socialTelemetry.measure("contacts", "add") { (account.withAccount {
        runner.command { addOwned(profileId) }
    }) }
    override suspend fun block(profileId: ProfileId): Unit = socialTelemetry.measure("contacts", "block") { (account.withAccount {
        runner.command { blockOwned(profileId) }
    }) }


    private val mutableTaskHealth = kotlinx.coroutines.flow.MutableStateFlow<TaskHealth>(TaskHealth.Idle)
    override val taskHealth = mutableTaskHealth.asStateFlow()
    private val runner = com.latenighthack.social.runtime.ManagerRunner(scope)
    private val lockers: LockersClient? get() = runner.token as? LockersClient


    override suspend fun stopAndJoin() {
        runner.stopAndJoin()
    }

    private val _isLoaded = MutableStateFlow(false)
    override val isLoaded: StateFlow<Boolean> = _isLoaded.asStateFlow()

    // Establishes [isLoaded] for each Ready account. `subscribeToRoom(waitForSubscription = true)` is
    // the confirmation: the connector only reports a subscription confirmed after it has hydrated the
    // room, i.e. fetched the server's snapshot (paged, with tombstones) and applied it to the local
    // cache atomically, and a replacement session re-runs the same hydration before confirming. A
    // revalidated read would not do: with a non-empty cache `getAllLockers`/`getLocker` revalidate in
    // the background and return the cache immediately, and `watchAll` hydrates the same way. Once the
    // wait returns, the cache that `watchContacts` reads holds the server's contacts. Offline, the wait
    // simply doesn't return and [isLoaded] stays false while cached contacts remain watchable.
    private suspend fun run(lockers: LockersClient) {
        combine(account.lifecycle, account.generation) { state, epoch -> (state as? AccountManager.Lifecycle.Ready) to epoch }
            .distinctUntilChanged { old, new ->
                old.first?.accountId?.toList() == new.first?.accountId?.toList() && old.second == new.second
            }.collectLatest { (ready, _) ->
                _isLoaded.value = false
                if (ready == null) return@collectLatest
                contactsClient(lockers).subscribeToRoom(ready.privateRoom, waitForSubscription = true)
                _isLoaded.value = true
            }
    }


    private suspend fun addOwned(profileId: ProfileId) {
        val now = Clock.System.now().toEpochMilliseconds()
        contactsClient(requireLockers()).updateLocker(accountRoom(), lockerId(profileId)) { current ->
            ContactRecord(friend = ContactRecord.Friend(addedAtMillis = now), block = current.block)
        }
    }


    private suspend fun blockOwned(profileId: ProfileId) {
        val now = Clock.System.now().toEpochMilliseconds()
        contactsClient(requireLockers()).updateLocker(accountRoom(), lockerId(profileId)) { current ->
            ContactRecord(friend = current.friend, block = ContactRecord.Block(blockedAtMillis = now))
        }
    }

    override suspend fun unfriend(profileId: ProfileId): Unit = account.withAccount { runner.command { clearField(
        profileId,
        keep = { current -> ContactRecord(friend = null, block = current.block) },
    ) } }

    override suspend fun unblock(profileId: ProfileId): Unit = account.withAccount { runner.command { clearField(
        profileId,
        keep = { current -> ContactRecord(friend = current.friend, block = null) },
    ) } }

    @OptIn(kotlinx.coroutines.ExperimentalCoroutinesApi::class)
    override fun watchContacts(): Flow<List<Contact>> =
        account.lifecycle.flatMapLatest { state ->
            if (state !is AccountManager.Lifecycle.Ready) flowOf(emptyList())
            else contactsClient(requireLockers()).watchAll(state.privateRoom, ContactsKeyspaces.CONTACTS).map { records ->
                records.filterValues { it.friend != null || it.block != null }.map { (lockerId, record) ->
                    Contact(ProfileId { rawValue = lockerId.rawValue }, record.friend?.addedAtMillis, record.block?.blockedAtMillis)
                }
            }
        }.distinctUntilChanged()

    // Clears one field: keeps the record (rewriting via [keep]) only if the other field is still set
    // (per [otherPresent]), otherwise deletes the locker so an empty record is never stored.
    private suspend fun clearField(
        profileId: ProfileId,
        keep: (ContactRecord) -> ContactRecord,
    ) {
        val client = contactsClient(requireLockers())
        val room = accountRoom()
        val id = lockerId(profileId)
        client.updateLocker(room, id) { keep(it) }
    }

    private suspend fun accountRoom(): RoomId =
        (account.lifecycle.first { it is AccountManager.Lifecycle.Ready } as AccountManager.Lifecycle.Ready).privateRoom

    private fun requireLockers(): LockersClient = lockers ?: error("contacts requires start(lockers) first")

    private fun lockerId(profileId: ProfileId): LockerId = LockerId(profileId.rawValue, ContactsKeyspaces.CONTACTS)

    private fun contactsClient(lockers: LockersClient): TypedLockerClient<ContactRecord> =
        lockers.typed(ContactsKeyspaces.CONTACTS, ContactRecord::toByteArray, ContactRecord.Companion::fromByteArray)
}

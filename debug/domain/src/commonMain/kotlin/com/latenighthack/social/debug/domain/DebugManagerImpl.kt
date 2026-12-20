package com.latenighthack.social.debug.domain

import com.latenighthack.social.observability.*

import com.latenighthack.ktbuf.bytes.toBase64UrlString
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.connector.LockerClient
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.runtime.DomainLifecycle
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.runningFold

class DebugManagerImpl(
    private val codecs: LockerCodecs,
) : DebugManager, DomainLifecycle, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    override fun start(lockers: LockersClient) = run { socialTelemetry.event("debug", "start"); (run observedOperation@ {
        this.lockers = lockers

        }) }
    override fun stop() = run { socialTelemetry.event("debug", "stop"); (run observedOperation@ {
        lockers = null

        }) }


    private var lockers: LockersClient? = null


    override fun watchLockers(): Flow<Map<String, Any?>> = flow {
        val client = lockers ?: error("debug requires start(lockers) first")
        // Seed with the current cache, then fold each change's payload onto it. Folding the delta
        // (rather than re-reading the cache on every change) avoids depending on the ordering
        // between the connector's cache write and its change emission.
        val seed = client.getAllKnownLockers().associateBy { LockerKey(it.roomId, it.lockerId) }
        emitAll(
            client.lockerChanges
                .runningFold(seed) { acc, update -> acc.applyUpdate(update) }
                .map { it.toDump() },
        )
    }.distinctUntilChanged()

    // roomId + lockerId (which itself carries the keyspace) uniquely identify a locker; both have
    // content-based equals/hashCode, so they are safe as a map key.
    private data class LockerKey(val roomId: RoomId, val lockerId: LockerId)

    private fun Map<LockerKey, LockerClient.LockerUpdate>.applyUpdate(
        update: LockerClient.LockerUpdate,
    ): Map<LockerKey, LockerClient.LockerUpdate> {
        val key = LockerKey(update.roomId, update.lockerId)
        return if (update.deleted) this - key else this + (key to update)
    }

    private fun Map<LockerKey, LockerClient.LockerUpdate>.toDump(): Map<String, Any?> {
        val byKeyspace = values.groupBy { it.lockerId.keyspace?.value ?: 0L }
        val dump = LinkedHashMap<String, Any?>()
        for (keyspaceValue in byKeyspace.keys.sorted()) {
            val updates = byKeyspace.getValue(keyspaceValue)
            val entry = codecs.entryFor(LockerKeyspace { value = keyspaceValue })
            val label = entry?.let { "$keyspaceValue (${it.name})" } ?: "$keyspaceValue"
            dump[label] = updates.map { it.toEntry(entry?.codec) }
        }
        return dump
    }

    private fun LockerClient.LockerUpdate.toEntry(codec: LockerCodec?): Map<String, Any?> {
        val value = if ((lockerId.keyspace?.value ?: 0L) in PRIVATE_KEYSPACES) {
            REDACTED
        } else {
            codec?.let { runCatching { it.decode(payload) }.getOrNull() }
                ?: mapOf("raw" to payload.toBase64UrlString())
        }
        return mapOf(
            "room" to roomId.rawValue.toBase64UrlString(),
            "key" to lockerId.rawValue.toBase64UrlString(),
            "value" to value,
        )
    }

    private companion object {
        // The account room's private keyspaces (docs/keyspaces.md, owner-only on the Go server):
        // account state, profile secrets, account rooms, contacts and Slowpost mail state. They hold
        // private keys and other secrets, so the dump lists them but never shows their contents.
        val PRIVATE_KEYSPACES = setOf(1L, 2L, 8L, 10L, 40L)
        val REDACTED: Map<String, Any?> = mapOf("redacted" to true)
    }
}

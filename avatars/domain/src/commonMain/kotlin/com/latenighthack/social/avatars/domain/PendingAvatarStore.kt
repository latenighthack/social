package com.latenighthack.social.avatars.domain

import com.latenighthack.ktstore.*
import com.latenighthack.social.profiles.v1.LocalPendingAvatar
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.profiles.v1.toByteArray

/** Avatar revisions still uploading, one per profile, kept until they are published. */
internal class PendingAvatarStore(database: Database) : Store<LocalPendingAvatar>(database, PendingAvatarStoreDefinitionV1) {
    private val profileIdKey = PendingAvatarStoreDefinitionV1.profileIdKey

    suspend fun getAllPending(): List<LocalPendingAvatar> = getAll()

    suspend fun getPending(profileId: ProfileId): LocalPendingAvatar? = get(profileIdKey.eq(profileId.toByteArray()))

    suspend fun savePending(pending: LocalPendingAvatar) = save(pending)

    suspend fun deletePending(profileId: ProfileId) = delete(profileIdKey.eq(profileId.toByteArray()))
}

private val LocalPendingAvatar.profileIdKeyStorage: ByteArray get() = requireNotNull(profileId).toByteArray()

object PendingAvatarStoreDefinitionV1 : StoreDefinition<LocalPendingAvatar>(
    StoreName("pending_avatars"), "LocalPendingAvatar-protobuf-v1", LocalPendingAvatar.Companion::fromByteArray, LocalPendingAvatar::toByteArray,
) {
    val profileIdKey = bytesIndex(IndexName("profileIdtoByteArray"), LocalPendingAvatar::profileIdKeyStorage, "toByteArray-v1").also { primaryKey(it) }
}

/** Complete schemas must be composed before any shared handle is opened. */
object AvatarsStorage {
    val definitions: List<StoreDefinition<*>> = listOf(PendingAvatarStoreDefinitionV1)

    /**
     * Adds the avatars store to a host configuration that already exists on devices, as one new
     * schema version that creates it (an unchanged version with a different schema fails to open).
     */
    fun upgrade(previous: DatabaseConfiguration): DatabaseConfiguration {
        val names = definitions.map { it.storeName }.toSet()
        require(previous.stores.none { it.name in names }) { "avatars stores are already part of this configuration" }
        val target = previous.stores + definitions.map { it.declaration }
        val migration = DatabaseMigration.configured(previous.version, previous.version + 1, previous.stores, target) {
            for (definition in definitions) createStore(definition.declaration)
        }
        return previous.copy(version = previous.version + 1, stores = target, migrations = previous.migrations + migration)
    }
}

package com.latenighthack.social.remotecontent.domain

import com.latenighthack.ktstore.*

/** Complete schemas must be composed before any shared handle is opened. */
object RemoteContentStorage {
    val definitions: List<StoreDefinition<*>> = listOf(
        com.latenighthack.social.remotecontent.domain.PendingUploadStoreDefinitionV1,
        com.latenighthack.social.remotecontent.domain.PendingAssetUploadStoreDefinitionV1,
    )

    /** Stores added after the legacy upload queue shipped: the RemoteAssets upload queue. */
    private val added: List<StoreDefinition<*>> = listOf(PendingAssetUploadStoreDefinitionV1)

    /**
     * Adds the RemoteAssets upload queue to a host configuration that already exists on devices with
     * the legacy queue, as one new schema version that creates it. A host must use this rather than
     * composing the grown [definitions] into an already-shipped configuration: an unchanged version
     * with a different schema fails to open. Append to the host's existing version.
     */
    fun upgrade(previous: DatabaseConfiguration): DatabaseConfiguration {
        val names = added.map { it.storeName }.toSet()
        require(previous.stores.none { it.name in names }) { "the asset upload store is already part of this configuration" }
        val target = previous.stores + added.map { it.declaration }
        val migration = DatabaseMigration.configured(previous.version, previous.version + 1, previous.stores, target) {
            for (definition in added) createStore(definition.declaration)
        }
        return previous.copy(version = previous.version + 1, stores = target, migrations = previous.migrations + migration)
    }

    fun configuration(identity: String, additional: List<StoreDefinition<*>> = emptyList()) =
        definitionDatabaseConfiguration(identity, definitions + additional)
    fun inMemory(identity: String = "RemoteContentStorage-test") =
        Database(configuration(identity), InMemoryStoreDelegate())
}

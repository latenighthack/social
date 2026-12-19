package com.latenighthack.social.remotecontent.domain

import com.latenighthack.ktstore.createDatabase
import com.latenighthack.ktstore.definitionDatabaseConfiguration
import com.latenighthack.social.remotecontent.v1.ContentId
import com.latenighthack.social.remotecontent.v1.PendingAssetUpload
import com.latenighthack.social.remotecontent.v1.PendingUpload
import kotlinx.coroutines.runBlocking
import java.io.File
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals

class RemoteContentStorageUpgradeTest {
    @Test fun `a host database with the legacy queue gains the asset queue and keeps its rows`() = runBlocking {
        val file = File.createTempFile("remotecontent-upgrade", ".db")
        try {
            // A host database already on a device, created when only the legacy queue existed.
            val previous = definitionDatabaseConfiguration(file.name, listOf(PendingUploadStoreDefinitionV1))
            createDatabase(previous, file.absolutePath).also { database ->
                database.open()
                PendingUploadStore(database).also { it.prepare() }
                    .savePending(PendingUpload { contentId = ContentId { rawValue = byteArrayOf(1) }; bytes = byteArrayOf(9) })
            }.close()

            val upgraded = RemoteContentStorage.upgrade(previous)
            assertEquals(previous.version + 1, upgraded.version)
            for (attempt in 1..2) {
                val database = createDatabase(upgraded, file.absolutePath)
                try {
                    database.open()
                    val legacy = PendingUploadStore(database).also { it.prepare() }
                    val assets = PendingAssetUploadStore(database).also { it.prepare() }
                    assertContentEquals(byteArrayOf(9), legacy.getAllPending().single().bytes)
                    if (attempt == 1) assets.savePending(PendingAssetUpload { assetId = "a"; variant = "thumb"; bytes = byteArrayOf(4) })
                    assertContentEquals(byteArrayOf(4), assets.getPending("a", "thumb")?.bytes)
                } finally { database.close() }
            }
        } finally { file.delete() }
    }
}

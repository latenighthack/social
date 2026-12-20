package com.latenighthack.social.remotecontent.domain

import assertk.assertThat
import assertk.assertions.isEmpty
import assertk.assertions.isEqualTo
import assertk.assertions.isNotNull
import assertk.assertions.hasSize
import com.latenighthack.ktstore.Database
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.social.remotecontent.v1.ContentId
import com.latenighthack.social.remotecontent.v1.FinalizeAssetResponse
import com.latenighthack.social.remotecontent.v1.PendingAssetUpload
import com.latenighthack.social.remotecontent.v1.ReserveAssetResponse
import com.latenighthack.social.remotecontent.v1.ResolveAssetResponse
import com.latenighthack.social.remotecontent.v1.UploadCapability
import com.latenighthack.social.remotecontent.v1.copy
import java.util.concurrent.ConcurrentHashMap
import kotlinx.coroutines.async
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlin.test.Test
import kotlin.test.assertContentEquals

class RemoteContentUploaderTest {

    @Test fun aNewGenerationRestoresCommittedFailureInsteadOfKeepingItsOldQueuedProjection() = runBlocking {
        val database = RemoteContentStorage.inMemory("upload-epoch"); database.open()
        val session = object : com.latenighthack.social.runtime.AccountSession {
            override val owner = kotlinx.coroutines.flow.MutableStateFlow<String?>("alice")
            override val generation = kotlinx.coroutines.flow.MutableStateFlow(0L)
        }
        val fake = FakeRemoteContentClient()
        val uploader = RemoteContentUploaderImpl(fake, database, session = session)
        try {
            uploader.prepare()
            val upload = uploader.enqueue(byteArrayOf(1), "image/png")
            val store = PendingUploadStore(database)
            val row = store.getAllPending().single()
            // Model interruption after the durable failure commit but before the status projection.
            store.savePending(row.copy(attempts = 1, failureReason = UploadFailure.INVALID_CONTENT.name))
            session.generation.value++
            uploader.start()
            awaitUntil { uploader.watchUpload(upload.contentId).first()?.status == UploadStatus.Failed(UploadFailure.INVALID_CONTENT) }
            kotlin.test.assertTrue(fake.uploaded.isEmpty())
        } finally { uploader.stopAndJoin(); database.close() }
    }

    @Test fun exhaustedUploadsRemainObservableAcrossRestartAndCanBeExplicitlyRetried() = runBlocking {
        val database = RemoteContentStorage.inMemory("failed-upload"); database.open()
        val fake = FakeRemoteContentClient(failuresBeforeSuccess = 8)
        val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 1)
        try {
            uploader.prepare(); uploader.start()
            val upload = uploader.enqueue(byteArrayOf(1, 2), "image/png")
            awaitUntil { uploader.watchUpload(upload.contentId).first()?.status is UploadStatus.Failed }
            uploader.stopAndJoin()
            val retained = PendingUploadStore(database).getAllPending().single()
            kotlin.test.assertEquals(8L, retained.attempts)
            assertContentEquals(byteArrayOf(1, 2), retained.bytes)
            val resumed = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 1)
            try {
                resumed.prepare(); resumed.start()
                awaitUntil { resumed.watchUpload(upload.contentId).first()?.status is UploadStatus.Failed }
                delay(30)
                kotlin.test.assertEquals(8L, PendingUploadStore(database).getAllPending().single().attempts)
                resumed.retry(upload.contentId)
                awaitUntil { resumed.watchUpload(upload.contentId).first()?.status == UploadStatus.Completed }
                kotlin.test.assertTrue(PendingUploadStore(database).getAllPending().isEmpty())
            } finally { resumed.stopAndJoin() }
        } finally { uploader.stopAndJoin(); database.close() }
    }

    @Test fun legacyQueuesAdoptOrDiscardThroughPagesWithoutLoadingEveryPayload() = runBlocking {
        for (adopt in listOf(false, true)) {
            val base = com.latenighthack.ktstore.InMemoryStoreDelegate()
            val delegate = object : com.latenighthack.ktstore.LifecycleStoreDelegate by base,
                com.latenighthack.ktstore.IndexedQueryDelegate, com.latenighthack.ktstore.ScopedStoreDelegate {
                override suspend fun <T> transaction(stores: Set<String>, mode: com.latenighthack.ktstore.TransactionMode, block: suspend () -> T): T = base.transaction(stores, mode, block)
                override suspend fun <T> transaction(block: suspend () -> T): T = base.transaction(block)
                override suspend fun <T> transaction(lockKey: String, block: suspend () -> T): T = base.transaction(lockKey, block)
                override suspend fun query(tableName: String, query: com.latenighthack.ktstore.IndexedQuery, identity: String, version: Int) = base.query(tableName, query, identity, version)
                override suspend fun count(tableName: String, query: com.latenighthack.ktstore.IndexedQuery) = base.count(tableName, query)
                override suspend fun deleteBatch(tableName: String, query: com.latenighthack.ktstore.IndexedQuery, identity: String, version: Int) = base.deleteBatch(tableName, query, identity, version)
                override suspend fun getAll(tableName: String, relation: com.latenighthack.ktstore.StoreRelation?): List<Any> = error("unbounded upload payload read")
            }
            val database = Database(RemoteContentStorage.configuration("legacy-pages-$adopt"), delegate)
            database.open()
            val store = PendingUploadStore(database)
            repeat(20) { index -> store.savePending(com.latenighthack.social.remotecontent.v1.PendingUpload {
                contentId = ContentId { rawValue = byteArrayOf(index.toByte()) }
                uploadUrl = "legacy/$index"; downloadUrl = "download/$index"; bytes = byteArrayOf(1)
            }) }
            val session = object : com.latenighthack.social.runtime.AccountSession {
                override val owner = kotlinx.coroutines.flow.MutableStateFlow<String?>("committed-account")
                override val mayAdoptLegacyStorage = adopt
            }
            val fake = FakeRemoteContentClient()
            val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 10, session = session)
            try {
                uploader.prepare(); uploader.start()
                awaitUntil {
                    var remaining = 0
                    store.pages().collect { remaining += it.size }
                    remaining == 0
                }
                kotlin.test.assertEquals(if (adopt) 20 else 0, fake.uploaded.size)
            } finally { uploader.stopAndJoin(); database.close() }
        }
    }

    @Test fun pausedUploaderKeepsABoundedProjectionWithoutDroppingDurableWork() = runBlocking {
        val database = RemoteContentStorage.inMemory("paused-upload-projection")
        database.open()
        val uploader = RemoteContentUploaderImpl(FakeRemoteContentClient(), database)
        try {
            uploader.prepare()
            repeat(1100) { uploader.enqueue(byteArrayOf(1), "image/png") }
            kotlin.test.assertEquals(1024, uploader.watchUploads().first().size)
            kotlin.test.assertEquals(1100, PendingUploadStore(database).getAllPending().size)
        } finally { uploader.stopAndJoin(); database.close() }
    }

    /**
     * A [RemoteContentClient] that mints deterministic ids/URLs and records each PUT, optionally
     * failing the first [failuresBeforeSuccess] attempts per URL to exercise retry.
     */
    private class FakeRemoteContentClient(
        private val failuresBeforeSuccess: Int = 0,
    ) : RemoteContentClient {
        val uploaded = ConcurrentHashMap<String, ByteArray>()
        private val attempts = ConcurrentHashMap<String, Int>()
        private var counter = 0

        override suspend fun createContent(mimeType: String?): CreatedContent {
            val n = counter++
            return CreatedContent(
                contentId = ContentId { rawValue = byteArrayOf((n ushr 24).toByte(), (n ushr 16).toByte(), (n ushr 8).toByte(), n.toByte()) },
                uploadUrl = "upload/$n",
                downloadUrl = "download/$n",
            )
        }

        override suspend fun upload(uploadUrl: String, bytes: ByteArray) {
            val attempt = attempts.merge(uploadUrl, 1, Int::plus)!!
            if (attempt <= failuresBeforeSuccess) throw RuntimeException("transient failure")
            uploaded[uploadUrl] = bytes
        }

        override suspend fun download(downloadUrl: String): DownloadedContent = error("unused")
        override suspend fun upload(bytes: ByteArray, mimeType: String?): CreatedContent = error("unused")
        override fun watchUpload(uploadUrl: String): Flow<TransferProgress?> = flowOf(null)
        override fun watchDownload(downloadUrl: String): Flow<TransferProgress?> = flowOf(null)

        // RemoteAssets: staged PUTs by URL, finalized digests by "asset/variant". A finalize of a
        // missing staged object fails like the server does (FAILED_PRECONDITION).
        val puts = java.util.concurrent.CopyOnWriteArrayList<String>()
        val finalizes = java.util.concurrent.CopyOnWriteArrayList<String>()
        val staged = ConcurrentHashMap<String, ByteArray>()

        override suspend fun reserveAsset(mediaClass: String, variant: String, sizeBytes: Long, secret: RemoteContentClient.UploadSecret, assetId: String?) =
            ReserveAssetResponse {
                this.assetId = assetId ?: "asset${counter++}"
                this.variant = variant
                upload = UploadCapability { url = "put/${this@ReserveAssetResponse.assetId}/$variant"; method = "PUT"; maxBytes = sizeBytes }
            }

        override suspend fun putAsset(upload: UploadCapability, bytes: ByteArray) {
            val attempt = attempts.merge(upload.url, 1, Int::plus)!!
            if (attempt <= failuresBeforeSuccess) throw RuntimeException("transient failure")
            puts += upload.url
            staged[upload.url] = bytes
        }

        // Upload secrets by asset id, as presented at finalize.
        val secrets = ConcurrentHashMap<String, List<Byte>>()

        override suspend fun finalizeAsset(assetId: String, variant: String, sha256: ByteArray, secret: RemoteContentClient.UploadSecret): FinalizeAssetResponse {
            secrets[assetId] = secret.bytes.toList()
            if (staged["put/$assetId/$variant"] == null) throw RpcResponseException("test", "POST", Codes.FAILED_PRECONDITION, "upload is not complete")
            finalizes += "$assetId/$variant"
            return FinalizeAssetResponse { this.assetId = assetId; this.variant = variant; this.sha256 = sha256 }
        }

        override suspend fun resolveAsset(assetId: String, variant: String): ResolveAssetResponse = error("unused")
    }

    @Test fun anAssetVariantIsPutThenFinalizedAndLeavesTheQueue() = runBlocking {
        val database = RemoteContentStorage.inMemory("asset-upload"); database.open()
        val fake = FakeRemoteContentClient()
        val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 10)
        try {
            uploader.prepare(); uploader.start()
            val secret = RemoteContentClient.UploadSecret.generate()
            val reservation = fake.reserveAsset("avatar", "original", 3, secret)
            val upload = uploader.enqueueAsset(reservation, secret, byteArrayOf(1, 2, 3), byteArrayOf(9))
            awaitUntil { uploader.watchAssetUpload(upload.assetId, "original").first()?.status == UploadStatus.Completed }
            kotlin.test.assertEquals(listOf("put/asset0/original"), fake.puts.toList())
            kotlin.test.assertEquals(listOf("asset0/original"), fake.finalizes.toList())
            kotlin.test.assertEquals(secret.bytes.toList(), fake.secrets["asset0"], "finalize must present the asset's secret")
            kotlin.test.assertEquals("UploadSecret(redacted)", secret.toString())
            kotlin.test.assertNull(PendingAssetUploadStore(database).getPending("asset0", "original"))
        } finally { uploader.stopAndJoin(); database.close() }
    }

    @Test fun aResumedVariantWhoseBytesWereAcceptedGoesStraightToFinalize() = runBlocking {
        val database = RemoteContentStorage.inMemory("asset-resume"); database.open()
        val fake = FakeRemoteContentClient()
        val secret = RemoteContentClient.UploadSecret.generate()
        val reservation = fake.reserveAsset("avatar", "thumb", 1, secret)
        fake.staged[reservation.upload!!.url] = byteArrayOf(4)
        val store = PendingAssetUploadStore(database)
        val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 10)
        try {
            uploader.prepare()
            // A previous process had the PUT accepted, then died before finalizing.
            store.savePending(PendingAssetUpload { assetId = reservation.assetId; variant = "thumb"; upload = reservation.upload; bytes = byteArrayOf(4); uploaded = true; uploadSecret = secret.bytes })
            uploader.start()
            awaitUntil { uploader.watchAssetUpload(reservation.assetId, "thumb").first()?.status == UploadStatus.Completed }
            kotlin.test.assertTrue(fake.puts.isEmpty(), "accepted bytes were PUT again")
            kotlin.test.assertEquals(listOf("${reservation.assetId}/thumb"), fake.finalizes.toList())
            kotlin.test.assertEquals(secret.bytes.toList(), fake.secrets[reservation.assetId], "a resumed finalize must present the persisted secret")
        } finally { uploader.stopAndJoin(); database.close() }
    }

    @Test fun aFinalizeThatFindsNoStagedBytesPutsAgain() = runBlocking {
        val database = RemoteContentStorage.inMemory("asset-reput"); database.open()
        val fake = FakeRemoteContentClient()
        val reservation = fake.reserveAsset("avatar", "original", 1, RemoteContentClient.UploadSecret.generate())
        val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 10)
        try {
            uploader.prepare()
            // Marked uploaded, but the server lost the staged bytes (for example an interrupted PUT).
            PendingAssetUploadStore(database).savePending(PendingAssetUpload { assetId = reservation.assetId; variant = "original"; upload = reservation.upload; bytes = byteArrayOf(5); uploaded = true })
            uploader.start()
            awaitUntil { uploader.watchAssetUpload(reservation.assetId, "original").first()?.status == UploadStatus.Completed }
            kotlin.test.assertEquals(listOf(reservation.upload!!.url), fake.puts.toList())
        } finally { uploader.stopAndJoin(); database.close() }
    }

    private suspend fun awaitUntil(condition: suspend () -> Boolean) =
        withTimeout(10_000) { while (!condition()) delay(10) }

    @Test
    fun `a new account cannot resume another account's upload queue`() = runBlocking {
        val owner = kotlinx.coroutines.flow.MutableStateFlow<String?>("alice")
        val session = object : com.latenighthack.social.runtime.AccountSession { override val owner = owner }
        val database = Database(RemoteContentStorage.configuration("owner-isolation"), com.latenighthack.ktstore.InMemoryStoreDelegate())
        database.open()
        val fake = FakeRemoteContentClient()
        val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 10, session = session)
        uploader.prepare()
        val upload = uploader.enqueue(byteArrayOf(1), "image/png")
        owner.value = "bob"
        uploader.start()
        try {
            delay(100)
            kotlin.test.assertTrue(fake.uploaded.isEmpty())
            kotlin.test.assertNull(uploader.watchUpload(upload.contentId).first())
            owner.value = "alice"
            awaitUntil { uploader.watchUpload(upload.contentId).first()?.status == UploadStatus.Completed }
        } finally { uploader.stop() }
    }

    @Test
    fun `review queue registration must not overwrite a completed upload`() = runBlocking {
        val base = com.latenighthack.ktstore.InMemoryStoreDelegate()
        val saved = kotlinx.coroutines.CompletableDeferred<Unit>()
        val finishSave = kotlinx.coroutines.CompletableDeferred<Unit>()
        val delegate = object : com.latenighthack.ktstore.LifecycleStoreDelegate by base, com.latenighthack.ktstore.IndexedQueryDelegate, com.latenighthack.ktstore.ScopedStoreDelegate {
            override suspend fun <T> transaction(stores: Set<String>, mode: com.latenighthack.ktstore.TransactionMode, block: suspend () -> T): T = base.transaction(stores, mode, block)
            override suspend fun <T> transaction(block: suspend () -> T): T = base.transaction(block)
            override suspend fun <T> transaction(lockKey: String, block: suspend () -> T): T = base.transaction(lockKey, block)
            override suspend fun query(tableName: String, query: com.latenighthack.ktstore.IndexedQuery, identity: String, version: Int) = base.query(tableName, query, identity, version)
            override suspend fun count(tableName: String, query: com.latenighthack.ktstore.IndexedQuery) = base.count(tableName, query)
            override suspend fun deleteBatch(tableName: String, query: com.latenighthack.ktstore.IndexedQuery, identity: String, version: Int) = base.deleteBatch(tableName, query, identity, version)
            override suspend fun save(tableName: String, data: Any, keys: List<com.latenighthack.ktstore.BoundStoreKey>) {
                base.save(tableName, data, keys)
                saved.complete(Unit)
                finishSave.await()
            }
        }
        val database = Database(RemoteContentStorage.configuration("review-upload-race"), delegate)
        database.open()
        val fake = FakeRemoteContentClient()
        val uploader = RemoteContentUploaderImpl(fake, database, retryIntervalMillis = 1)
        uploader.prepare()
        uploader.start()
        try {
            kotlinx.coroutines.coroutineScope {
                val task = async { uploader.enqueue(byteArrayOf(1, 2), "image/png") }
                saved.await()
                delay(25)
                kotlin.test.assertTrue(fake.uploaded.isEmpty(), "worker ran before queue registration committed")
                finishSave.complete(Unit)
                val upload = task.await()
                awaitUntil { uploader.watchUpload(upload.contentId).first()?.status == UploadStatus.Completed }
                kotlin.test.assertEquals(UploadStatus.Completed, uploader.watchUpload(upload.contentId).first()?.status,
                    "durable row is gone but late queue registration replaced completion with Queued")
            }
        } finally { finishSave.complete(Unit); uploader.stop() }
    }

    @Test
    fun `enqueue returns the download URL immediately and durably queues the bytes before transfer`() =
        runBlocking {
            val delegate: Database = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", com.latenighthack.social.remotecontent.domain.RemoteContentStorage.definitions), com.latenighthack.ktstore.InMemoryStoreDelegate())
            val fake = FakeRemoteContentClient()
            // Not started: no drain loop runs, so the bytes stay queued and are never PUT.
            val uploader = RemoteContentUploaderImpl(fake, delegate)
            uploader.prepare()
            delegate.open()

            val upload = uploader.enqueue(byteArrayOf(1, 2, 3), "image/png")

            assertThat(upload.downloadUrl).isEqualTo("download/0")
            assertThat(upload.status).isEqualTo(UploadStatus.Queued)
            assertThat(fake.uploaded.keys.toList()).isEmpty()
            // The freshly enqueued upload is observable as queued.
            assertThat(uploader.watchUpload(upload.contentId).first()?.status).isEqualTo(UploadStatus.Queued)
            val pending = PendingUploadStore(delegate).getAllPending()
            assertThat(pending).hasSize(1)
            assertThat(pending.single().uploadUrl).isEqualTo("upload/0")
            assertContentEquals(byteArrayOf(1, 2, 3), pending.single().bytes)
        }

    @Test
    fun `a started uploader transfers the bytes, drains the queue, and reports completion`() = runBlocking {
        val delegate = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", com.latenighthack.social.remotecontent.domain.RemoteContentStorage.definitions), com.latenighthack.ktstore.InMemoryStoreDelegate())
        val fake = FakeRemoteContentClient()
        val uploader = RemoteContentUploaderImpl(fake, delegate)
        uploader.prepare()
        delegate.open()
        uploader.start()

        val upload = uploader.enqueue(byteArrayOf(9, 8, 7), "image/jpeg")

        awaitUntil { fake.uploaded.containsKey("upload/0") }
        assertContentEquals(byteArrayOf(9, 8, 7), fake.uploaded["upload/0"])
        awaitUntil { PendingUploadStore(delegate).getAllPending().isEmpty() }
        // The upload is observable as completed once the transfer lands.
        awaitUntil { uploader.watchUpload(upload.contentId).first()?.status == UploadStatus.Completed }

        uploader.stop()
    }

    @Test
    fun `a transient PUT failure is retried until it succeeds`() = runBlocking {
        val delegate = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", com.latenighthack.social.remotecontent.domain.RemoteContentStorage.definitions), com.latenighthack.ktstore.InMemoryStoreDelegate())
        val fake = FakeRemoteContentClient(failuresBeforeSuccess = 2)
        // Short retry interval so the two failed attempts are re-driven quickly.
        val uploader = RemoteContentUploaderImpl(fake, delegate, retryIntervalMillis = 50)
        uploader.prepare()
        delegate.open()
        uploader.start()

        val upload = uploader.enqueue(byteArrayOf(4, 2), "image/png")

        awaitUntil { fake.uploaded.containsKey("upload/0") }
        assertContentEquals(byteArrayOf(4, 2), fake.uploaded["upload/0"])
        awaitUntil { PendingUploadStore(delegate).getAllPending().isEmpty() }
        awaitUntil { uploader.watchUpload(upload.contentId).first()?.status == UploadStatus.Completed }

        uploader.stop()
    }

    @Test
    fun `a persistently failing upload stays durably queued and observable as not completed`() = runBlocking {
        val delegate = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", com.latenighthack.social.remotecontent.domain.RemoteContentStorage.definitions), com.latenighthack.ktstore.InMemoryStoreDelegate())
        val fake = FakeRemoteContentClient(failuresBeforeSuccess = Int.MAX_VALUE)
        val uploader = RemoteContentUploaderImpl(fake, delegate, retryIntervalMillis = 50)
        uploader.prepare()
        delegate.open()
        uploader.start()

        val upload = uploader.enqueue(byteArrayOf(5, 5, 5), "image/png")

        // Let the loop attempt (and fail) a few times, then confirm the entry survives — the durable
        // queue is what lets a real restart resume the transfer.
        delay(300)
        assertThat(fake.uploaded.keys.toList()).isEmpty()
        val pending = PendingUploadStore(delegate).getAllPending()
        assertThat(pending).hasSize(1)
        assertContentEquals(byteArrayOf(5, 5, 5), pending.single().bytes)
        // Still tracked, and never completed while it keeps failing (queued or mid-attempt).
        val observed = uploader.watchUpload(upload.contentId).first()
        assertThat(observed).isNotNull()
        assertThat(observed!!.status == UploadStatus.Completed).isEqualTo(false)

        uploader.stop()
    }
}

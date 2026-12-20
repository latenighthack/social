package com.latenighthack.social.remotecontent.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.ktstore.Database
import com.latenighthack.social.largetest.ContentAdapter
import com.latenighthack.social.largetest.ContentFixture
import com.latenighthack.social.largetest.SecretLeakGuard
import com.latenighthack.social.largetest.runContentServerTest
import com.latenighthack.social.observability.NoopSocialTelemetry
import com.latenighthack.social.observability.SocialTelemetry
import com.latenighthack.social.observability.observedBy
import com.latenighthack.social.remotecontent.v1.UploadCapability
import io.ktor.client.HttpClient
import io.ktor.client.engine.cio.CIO
import io.ktor.client.request.header
import io.ktor.client.request.request
import io.ktor.client.request.setBody
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.content.OutgoingContent
import io.ktor.utils.io.ByteWriteChannel
import io.ktor.utils.io.writeFully
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import org.junit.runner.RunWith
import org.junit.runners.Parameterized
import java.security.MessageDigest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

/**
 * S3 content large tests: the KMP RemoteAssets client and durable uploader against socialtestd on
 * each content adapter (filesystem, S3-compatible with presigned upload, S3 behind a CDN base URL),
 * plus the legacy CreateContent flow an old client uses. Go only: skipped under `jvmTest`.
 */
@RunWith(Parameterized::class)
class RemoteAssetsLargeTest(private val adapter: ContentAdapter) {
    companion object {
        @JvmStatic
        @Parameterized.Parameters(name = "{0}")
        fun adapters() = ContentAdapter.entries.toList()
    }

    private class Client(rpc: RpcClient, telemetry: SocialTelemetry = NoopSocialTelemetry) {
        val http = HttpClient(CIO)
        val content = RemoteContentClientImpl(rpc, http).observedBy(telemetry)
    }

    private fun sha256(bytes: ByteArray): ByteArray = MessageDigest.getInstance("SHA-256").digest(bytes)

    private fun database(name: String): Database = RemoteContentStorage.inMemory("$name-${kotlin.random.Random.nextLong()}")

    private suspend fun awaitUntil(condition: suspend () -> Boolean) =
        withContext(Dispatchers.Default) { withTimeout(30_000) { while (!condition()) delay(20) } }

    private suspend fun RemoteContentUploader.finalized(assetId: String, variant: String) =
        awaitUntil { watchAssetUpload(assetId, variant).first()?.status == UploadStatus.Completed }

    /** Resolves and downloads a finalized variant; checks the CDN served it when there is one. */
    private suspend fun fetch(client: RemoteContentClient, fixture: ContentFixture, assetId: String, variant: String): ByteArray {
        val before = fixture.cdnRequests
        val resolved = client.resolveAsset(assetId, variant)
        val bytes = client.download(resolved.url).bytes
        if (adapter == ContentAdapter.CDN) assertTrue(fixture.cdnRequests > before, "the download did not go through the CDN")
        assertContentEquals(sha256(bytes), resolved.sha256)
        return bytes
    }

    @Test(timeout = 90_000)
    fun `an old client's CreateContent upload and download still work`() = runContentServerTest(adapter) { server, _ ->
        val client = Client(server.rpcClient)
        val bytes = ByteArray(4096) { (it * 7).toByte() }
        val created = client.content.upload(bytes, "image/png")
        assertTrue(created.downloadUrl.startsWith("http"), created.downloadUrl)
        val downloaded = client.content.download(created.downloadUrl)
        assertContentEquals(bytes, downloaded.bytes)
        assertEquals("image/png", downloaded.mimeType)

        // The durable legacy queue is unchanged too.
        val db = database("legacy").also { it.open() }
        val uploader = RemoteContentUploaderImpl(client.content, db, retryIntervalMillis = 100)
        try {
            uploader.prepare(); uploader.start()
            val upload = uploader.enqueue(byteArrayOf(1, 2, 3), "image/jpeg")
            awaitUntil { uploader.watchUpload(upload.contentId).first()?.status == UploadStatus.Completed }
            assertContentEquals(byteArrayOf(1, 2, 3), client.content.download(upload.downloadUrl).bytes)
        } finally { uploader.stopAndJoin(); db.close(); client.http.close() }
    }

    @Test(timeout = 90_000)
    fun `reserve, upload, finalize and resolve, then a duplicate finalize succeeds and an overwrite after finalize is rejected`() =
        runContentServerTest(adapter) { server, fixture ->
            val client = Client(server.rpcClient)
            val db = database("assets").also { it.open() }
            var uploader = RemoteContentUploaderImpl(client.content, db, retryIntervalMillis = 100)
            try {
                uploader.prepare(); uploader.start()
                val ciphertext = ByteArray(10_000) { (it * 31).toByte() }
                val digest = sha256(ciphertext)
                val secret = RemoteContentClient.UploadSecret.generate()
                val original = client.content.reserveAsset("avatar", "original", ciphertext.size.toLong(), secret)
                // A second variant of the same asset.
                val thumb = client.content.reserveAsset("avatar", "thumb", 3, secret, original.assetId)
                assertEquals(original.assetId, thumb.assetId)
                // Not resolvable while pending.
                assertEquals(Codes.NOT_FOUND, kotlin.runCatching { client.content.resolveAsset(original.assetId, "original") }
                    .exceptionOrNull().let { (it as RpcResponseException).code })

                uploader.enqueueAsset(original, secret, ciphertext, digest)
                uploader.enqueueAsset(thumb, secret, byteArrayOf(1, 2, 3), sha256(byteArrayOf(1, 2, 3)))
                uploader.finalized(original.assetId, "original")
                uploader.finalized(thumb.assetId, "thumb")
                assertContentEquals(ciphertext, fetch(client.content, fixture, original.assetId, "original"))
                assertContentEquals(byteArrayOf(1, 2, 3), fetch(client.content, fixture, thumb.assetId, "thumb"))
                assertTrue(PendingAssetUploadStore(db).pages().first().isEmpty())

                // Duplicate finalize: explicitly, and as a restarted uploader replaying a variant it had
                // already finalized (its row survived a crash after finalize).
                assertContentEquals(digest, client.content.finalizeAsset(original.assetId, "original", digest, secret).sha256)
                uploader.stopAndJoin()
                PendingAssetUploadStore(db).savePending(com.latenighthack.social.remotecontent.v1.PendingAssetUpload {
                    assetId = original.assetId; variant = "original"; upload = original.upload; bytes = ciphertext; sha256 = digest
                    uploadSecret = secret.bytes
                })
                uploader = RemoteContentUploaderImpl(client.content, db, retryIntervalMillis = 100)
                uploader.prepare(); uploader.start()
                uploader.finalized(original.assetId, "original")
                assertTrue(PendingAssetUploadStore(db).pages().first().isEmpty())

                // Overwrite after finalize: the capability is still unexpired, but the accepted bytes
                // never change. The service refuses the PUT outright; a presigned PUT can only reach
                // staging, and finalizing other bytes is refused.
                val other = ByteArray(ciphertext.size) { 0x55 }
                val put = kotlin.runCatching { client.content.putAsset(original.upload!!, other) }
                if (adapter == ContentAdapter.FILESYSTEM) {
                    assertEquals(409, (put.exceptionOrNull() as TransferRejectedException).status)
                }
                val refinalize = kotlin.runCatching { client.content.finalizeAsset(original.assetId, "original", sha256(other), secret) }
                assertEquals(Codes.FAILED_PRECONDITION, (refinalize.exceptionOrNull() as RpcResponseException).code)
                assertContentEquals(ciphertext, fetch(client.content, fixture, original.assetId, "original"))
            } finally { uploader.stopAndJoin(); db.close(); client.http.close() }
        }

    @Test(timeout = 90_000)
    fun `upload and download, including failures, keep capability URLs out of telemetry, output and error text`() =
        runContentServerTest(adapter) { server, fixture ->
            val guard = SecretLeakGuard()
            val client = Client(server.rpcClient, guard.telemetry)
            val db = database("leak").also { it.open() }
            val uploader = RemoteContentUploaderImpl(client.content, db, retryIntervalMillis = 100).observedBy(guard.telemetry)
            try {
                uploader.prepare(); uploader.start()
                val ciphertext = ByteArray(10_000) { (it * 31).toByte() }
                val uploadSecret = RemoteContentClient.UploadSecret.generate()
                guard.secret("upload secret", uploadSecret.bytes)
                guard.observe(uploadSecret)
                val reservation = guard.run { client.content.reserveAsset("avatar", "original", ciphertext.size.toLong(), uploadSecret) }
                val capability = reservation.upload!!
                guard.secret("upload capability URL", capability.url)
                capability.headers.filter { it.value.length >= 8 }.forEach { guard.secret("upload header ${it.name}", it.value) }
                guard.run {
                    uploader.enqueueAsset(reservation, uploadSecret, ciphertext, sha256(ciphertext))
                    uploader.finalized(reservation.assetId, "original")
                    fetch(client.content, fixture, reservation.assetId, "original")
                }

                // The transfer failures a caller can see must not carry the URL they were sent to.
                val resolved = client.content.resolveAsset(reservation.assetId, "original")
                if ('?' in resolved.url) guard.secret("signed download URL", resolved.url)
                guard.attempt { client.content.putAsset(capability.copy(url = capability.url + "0"), ciphertext) }
                guard.attempt { client.content.download(resolved.url + "0") }
                val legacy = client.content.createContent("image/png")
                guard.secret("legacy upload URL", legacy.uploadUrl.substringAfter('?', legacy.uploadUrl))
                guard.attempt { client.content.upload(legacy.uploadUrl + "0", byteArrayOf(1, 2, 3)) }
                // Refused RPCs that carried the upload secret must not echo it.
                guard.failure { client.content.reserveAsset("avatar", "original", 1, uploadSecret, reservation.assetId) }
                guard.failure { client.content.finalizeAsset(reservation.assetId, "missing", sha256(ciphertext), uploadSecret) }

                guard.assertClean()
            } finally { uploader.stopAndJoin(); db.close(); client.http.close() }
        }

    @Test(timeout = 90_000)
    fun `a second client that knows the asset id but not its upload secret can neither finalize nor extend it`() =
        runContentServerTest(adapter) { server, fixture ->
            val owner = Client(server.rpcClient)
            val other = Client(server.rpcClient)
            try {
                val ciphertext = ByteArray(4096) { (it * 13).toByte() }
                val digest = sha256(ciphertext)
                val secret = RemoteContentClient.UploadSecret.generate()
                val reservation = owner.content.reserveAsset("avatar", "original", ciphertext.size.toLong(), secret)
                owner.content.putAsset(reservation.upload!!, ciphertext)

                suspend fun rejected(what: String, call: suspend () -> Unit) {
                    val failure = kotlin.runCatching { call() }.exceptionOrNull()
                    assertEquals(Codes.NOT_FOUND, (failure as? RpcResponseException)?.code, "$what: $failure")
                }
                // Before and after the owner finalizes, the other client is told the asset does not exist.
                suspend fun otherIsRejected() {
                    rejected("finalize") { other.content.finalizeAsset(reservation.assetId, "original", digest, RemoteContentClient.UploadSecret.generate()) }
                    rejected("extend") { other.content.reserveAsset("avatar", "thumb", 3, RemoteContentClient.UploadSecret.generate(), reservation.assetId) }
                    rejected("extend an existing variant") {
                        other.content.reserveAsset("avatar", "original", 3, RemoteContentClient.UploadSecret.generate(), reservation.assetId)
                    }
                }
                otherIsRejected()
                assertEquals(Codes.NOT_FOUND, (kotlin.runCatching { other.content.resolveAsset(reservation.assetId, "original") }
                    .exceptionOrNull() as RpcResponseException).code, "the other client's attempts must not finalize the asset")

                assertContentEquals(digest, owner.content.finalizeAsset(reservation.assetId, "original", digest, secret).sha256)
                otherIsRejected()
                // The owner can still extend it; reading stays open to anyone with the id.
                owner.content.reserveAsset("avatar", "thumb", 3, secret, reservation.assetId)
                assertContentEquals(ciphertext, fetch(other.content, fixture, reservation.assetId, "original"))
            } finally { owner.http.close(); other.http.close() }
        }

    /** Sends half the body, then hangs until cancelled, as a process killed mid-PUT would. */
    private class KilledMidPut(private val real: RemoteContentClient, private val http: HttpClient) : RemoteContentClient by real {
        val halfSent = CompletableDeferred<Unit>()

        override suspend fun putAsset(upload: UploadCapability, bytes: ByteArray) {
            http.request(upload.url) {
                method = HttpMethod.parse(upload.method)
                upload.headers.filterNot { it.name.equals(HttpHeaders.Host, true) || it.name.equals(HttpHeaders.ContentLength, true) }
                    .forEach { header(it.name, it.value) }
                setBody(object : OutgoingContent.WriteChannelContent() {
                    override val contentLength = bytes.size.toLong()
                    override suspend fun writeTo(channel: ByteWriteChannel) {
                        channel.writeFully(bytes.copyOf(bytes.size / 2))
                        channel.flush()
                        halfSent.complete(Unit)
                        awaitCancellation()
                    }
                })
            }
        }
    }

    @Test(timeout = 90_000)
    fun `an upload killed mid-PUT resumes after a restart and finalizes`() = runContentServerTest(adapter) { server, fixture ->
        val client = Client(server.rpcClient)
        val db = database("interrupted").also { it.open() }
        val killed = KilledMidPut(client.content, client.http)
        val first = RemoteContentUploaderImpl(killed, db, retryIntervalMillis = 100)
        try {
            first.prepare(); first.start()
            val ciphertext = ByteArray(256 * 1024) { (it % 251).toByte() }
            val secret = RemoteContentClient.UploadSecret.generate()
            val reservation = client.content.reserveAsset("avatar", "original", ciphertext.size.toLong(), secret)
            first.enqueueAsset(reservation, secret, ciphertext, sha256(ciphertext))
            withContext(Dispatchers.Default) { withTimeout(30_000) { killed.halfSent.await() } }
            first.stopAndJoin() // the process dies with the PUT half sent

            val row = PendingAssetUploadStore(db).getPending(reservation.assetId, "original")
            assertNotNull(row, "the queued upload did not survive")
            assertFalse(row.uploaded)
            assertContentEquals(secret.bytes, row.uploadSecret, "the upload secret did not survive")
            assertEquals(Codes.NOT_FOUND, (kotlin.runCatching { client.content.resolveAsset(reservation.assetId, "original") }
                .exceptionOrNull() as RpcResponseException).code)

            val restarted = RemoteContentUploaderImpl(client.content, db, retryIntervalMillis = 100)
            try {
                restarted.prepare(); restarted.start()
                restarted.finalized(reservation.assetId, "original")
                assertNull(PendingAssetUploadStore(db).getPending(reservation.assetId, "original"))
                assertContentEquals(ciphertext, fetch(client.content, fixture, reservation.assetId, "original"))
            } finally { restarted.stopAndJoin() }
        } finally { first.stopAndJoin(); db.close(); client.http.close() }
    }
}

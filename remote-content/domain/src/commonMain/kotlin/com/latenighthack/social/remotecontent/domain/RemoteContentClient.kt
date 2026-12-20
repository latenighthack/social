package com.latenighthack.social.remotecontent.domain

import com.latenighthack.social.runtime.OperationsObserver
import com.latenighthack.social.runtime.record
import com.latenighthack.social.runtime.measure

import com.latenighthack.social.observability.*

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktcrypto.RNG
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.randomBytes
import com.latenighthack.social.remotecontent.v1.ContentId
import com.latenighthack.social.remotecontent.v1.CreateContentRequest
import com.latenighthack.social.remotecontent.v1.FinalizeAssetRequest
import com.latenighthack.social.remotecontent.v1.FinalizeAssetResponse
import com.latenighthack.social.remotecontent.v1.RemoteAssetsServiceRpc
import com.latenighthack.social.remotecontent.v1.RemoteContentServiceRpc
import com.latenighthack.social.remotecontent.v1.ReserveAssetRequest
import com.latenighthack.social.remotecontent.v1.ReserveAssetResponse
import com.latenighthack.social.remotecontent.v1.ResolveAssetRequest
import com.latenighthack.social.remotecontent.v1.ResolveAssetResponse
import com.latenighthack.social.remotecontent.v1.UploadCapability
import io.ktor.client.plugins.ResponseException
import io.ktor.client.plugins.expectSuccess
import io.ktor.client.HttpClient
import io.ktor.client.call.body
import io.ktor.client.plugins.onDownload
import io.ktor.client.plugins.onUpload
import io.ktor.client.request.prepareGet
import io.ktor.client.request.header
import io.ktor.client.request.put
import io.ktor.client.request.request
import io.ktor.client.request.setBody
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.utils.io.ByteReadChannel
import io.ktor.utils.io.readRemaining
import kotlinx.io.readByteArray
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.sync.Semaphore
import kotlinx.coroutines.sync.withPermit
import io.ktor.http.contentType
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.update

/**
 * An HTTP transfer was answered with a non-success [status]. Ktor's own response exceptions put the
 * request URL in their message, and these URLs are capabilities (upload tokens, presigned and signed
 * links), so the client throws this instead and the URL never reaches a log or an error text. Like
 * Ktor's, it is an [IllegalStateException].
 */
class TransferRejectedException(val status: Int) : IllegalStateException("transfer rejected: HTTP $status")

/** A created content handle: its id and the URLs its bytes are uploaded to / served from. */
class CreatedContent(
    val contentId: ContentId,
    val uploadUrl: String,
    val downloadUrl: String,
)

/** Downloaded content: the raw bytes and the MIME type the server served them with. */
class DownloadedContent(
    val bytes: ByteArray,
    val mimeType: String?,
)

/** Progress of a transfer (upload or download): the bytes moved so far out of the total. */
data class TransferProgress(
    val bytesTransferred: Long,
    val totalBytes: Long,
)

/**
 * Client-side helper for the remote-content service. It makes the CreateContent gRPC call and
 * performs the raw HTTP upload/download, so a caller gets the whole flow without wiring the HTTP
 * itself. Transfer progress is not reported through callbacks: it is tracked per URL and observed via
 * [watchUpload] / [watchDownload]. Uploads and downloads are tracked separately — a URL can be
 * uploaded and later downloaded, and each is its own observable transfer.
 */
interface RemoteContentClient {
    suspend fun createContent(mimeType: String?): CreatedContent

    suspend fun upload(uploadUrl: String, bytes: ByteArray)

    suspend fun download(downloadUrl: String): DownloadedContent

    /** Convenience: create then upload in one call; returns the id and download URL. */
    suspend fun upload(bytes: ByteArray, mimeType: String?): CreatedContent

    /**
     * An asset's upload secret: the per-asset pseudonym its uploads are bound to instead of the
     * account. Reserving a new asset sends only a commitment to it; finalizing a variant and reserving
     * a further variant present the secret, and the service answers anyone without it as if the asset
     * did not exist. [generate] a new one for every asset, so two assets cannot be linked, and keep it
     * until every variant is finalized. Never log it: [toString] is redacted.
     */
    class UploadSecret internal constructor(internal val bytes: ByteArray) {
        override fun toString(): String = "UploadSecret(redacted)"

        companion object {
            /** A fresh random secret for one asset. */
            suspend fun generate(): UploadSecret = UploadSecret(RNG.randomBytes(UPLOAD_SECRET_BYTES))
        }
    }

    /**
     * RemoteAssets: reserves [variant] of an asset in [mediaClass] for exactly [sizeBytes] bytes and
     * returns its opaque id with a scoped, expiring upload capability. Without [assetId] this reserves
     * a new asset bound to [secret]; with it, it adds a variant to that asset, which needs the
     * asset's [secret]. No MIME type is sent: the bytes are opaque ciphertext.
     */
    suspend fun reserveAsset(mediaClass: String, variant: String, sizeBytes: Long, secret: UploadSecret, assetId: String? = null): ReserveAssetResponse

    /**
     * Sends [bytes] to a reserved capability (a service URL or a presigned store URL) with the
     * method and headers it names. Progress is observable with [watchUpload] on its URL.
     */
    suspend fun putAsset(upload: UploadCapability, bytes: ByteArray)

    /**
     * Verifies and pins the uploaded bytes against [sha256], proving the reservation with the
     * asset's [secret]. Idempotent for the same digest.
     */
    suspend fun finalizeAsset(assetId: String, variant: String, sha256: ByteArray, secret: UploadSecret): FinalizeAssetResponse

    /** The delivery URL of a finalized variant (application, CDN or signed URL) and its digest. */
    suspend fun resolveAsset(assetId: String, variant: String): ResolveAssetResponse

    /**
     * Live progress of the upload to [uploadUrl]: emits as bytes move and retains the latest value.
     * Null until an upload to [uploadUrl] has started.
     */
    fun watchUpload(uploadUrl: String): Flow<TransferProgress?>

    /**
     * Live progress of the download from [downloadUrl]: emits as bytes move and retains the latest
     * value. Null until a download from [downloadUrl] has started.
     */
    fun watchDownload(downloadUrl: String): Flow<TransferProgress?>
}

class RemoteContentClientImpl(
    rpcClient: RpcClient,
    private val httpClient: HttpClient,
    private val observer: OperationsObserver = OperationsObserver.NONE,
) : RemoteContentClient, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    override suspend fun createContent(mimeType: String?): CreatedContent = socialTelemetry.measure("remote_content", "createContent") { (run observedOperation@ {
        val mime = mimeType.orEmpty()
        val response = rpc.createContent(CreateContentRequest { this.mimeType = mime })
        return@observedOperation CreatedContent(
            contentId = response.contentId ?: ContentId { rawValue = ByteArray(0) },
            uploadUrl = response.uploadUrl,
            downloadUrl = response.downloadUrl,
        )

        }) }
    override suspend fun upload(uploadUrl: String, bytes: ByteArray): Unit = socialTelemetry.measure("remote_content", "upload") { observer.measure("content_upload", bytes.size.toLong()) { (run observedOperation@ {
        require(bytes.size <= MAX_TRANSFER_BYTES) { "upload exceeds 16 MiB" }
        withTimeout(30_000) { transfers.withPermit { withoutUrlInFailure {
        httpClient.put(uploadUrl) {
            expectSuccess = true
            setBody(bytes)
            onUpload { sent, total ->
                uploads.update { (it + (uploadUrl to TransferProgress(sent, total ?: bytes.size.toLong()))).entries.toList().takeLast(256).associate { it.toPair() } }
            }
        }
        } } }

        }) } }
    override suspend fun download(downloadUrl: String): DownloadedContent = socialTelemetry.measure("remote_content", "download") { observer.measure("content_download") { (run observedOperation@ {
        val started = kotlin.time.TimeSource.Monotonic.markNow()
        var firstByte = false
        return@observedOperation withTimeout(30_000) {
        transfers.withPermit { withoutUrlInFailure {
            httpClient.prepareGet(downloadUrl) {
                expectSuccess = true
                onDownload { received, total ->
                    if (received > 0 && !firstByte) {
                        firstByte = true
                        observer.record("content_first_byte", seconds = started.elapsedNow().inWholeNanoseconds / 1e9, bytes = total ?: 0)
                    }
                    downloads.update { (it + (downloadUrl to TransferProgress(received, total ?: 0L))).entries.toList().takeLast(256).associate { it.toPair() } }
                }
            }.execute { response ->
                val bytes = response.body<ByteReadChannel>().readRemaining(MAX_TRANSFER_BYTES + 1L).readByteArray()
                require(bytes.size <= MAX_TRANSFER_BYTES) { "download exceeds 16 MiB" }
                DownloadedContent(bytes, response.contentType()?.toString())
            }
        } }
    }


        }) } }
    override suspend fun upload(bytes: ByteArray, mimeType: String?): CreatedContent = socialTelemetry.measure("remote_content", "upload") { (run observedOperation@ {
        val created = createContent(mimeType)
        upload(created.uploadUrl, bytes)
        return@observedOperation created

        }) }


    override suspend fun reserveAsset(
        mediaClass: String,
        variant: String,
        sizeBytes: Long,
        secret: RemoteContentClient.UploadSecret,
        assetId: String?,
    ): ReserveAssetResponse =
        socialTelemetry.measure("remote_content", "reserveAsset") {
            // A new asset is bound to the commitment; a further variant proves the secret itself.
            val commitment = if (assetId == null) SHA256.digest(UPLOAD_COMMITMENT_LABEL.encodeToByteArray() + secret.bytes) else null
            assets.reserveAsset(ReserveAssetRequest {
                this.mediaClass = mediaClass
                this.variant = variant
                this.sizeBytes = sizeBytes
                if (commitment != null) uploadCommitment = commitment
                if (assetId != null) {
                    this.assetId = assetId
                    uploadSecret = secret.bytes
                }
            })
        }

    override suspend fun putAsset(upload: UploadCapability, bytes: ByteArray): Unit =
        socialTelemetry.measure("remote_content", "putAsset") { observer.measure("content_upload", bytes.size.toLong()) {
            require(bytes.size <= MAX_TRANSFER_BYTES) { "upload exceeds 16 MiB" }
            withTimeout(30_000) { transfers.withPermit { withoutUrlInFailure {
                httpClient.request(upload.url) {
                    method = HttpMethod.parse(upload.method.ifEmpty { "PUT" })
                    expectSuccess = true
                    // The engine derives Host and Content-Length from the URL and the body.
                    upload.headers.filterNot { it.name.equals(HttpHeaders.Host, true) || it.name.equals(HttpHeaders.ContentLength, true) }
                        .forEach { header(it.name, it.value) }
                    setBody(bytes)
                    onUpload { sent, total ->
                        uploads.update { (it + (upload.url to TransferProgress(sent, total ?: bytes.size.toLong()))).entries.toList().takeLast(256).associate { it.toPair() } }
                    }
                }
            } } }
            Unit
        } }

    override suspend fun finalizeAsset(
        assetId: String,
        variant: String,
        sha256: ByteArray,
        secret: RemoteContentClient.UploadSecret,
    ): FinalizeAssetResponse =
        socialTelemetry.measure("remote_content", "finalizeAsset") {
            assets.finalizeAsset(FinalizeAssetRequest {
                this.assetId = assetId
                this.variant = variant
                this.sha256 = sha256
                uploadSecret = secret.bytes
            })
        }

    override suspend fun resolveAsset(assetId: String, variant: String): ResolveAssetResponse =
        socialTelemetry.measure("remote_content", "resolveAsset") {
            assets.resolveAsset(ResolveAssetRequest {
                this.assetId = assetId
                this.variant = variant
            })
        }

    private val rpc = RemoteContentServiceRpc(rpcClient)
    private val assets = RemoteAssetsServiceRpc(rpcClient)

    private val uploads = MutableStateFlow<Map<String, TransferProgress>>(emptyMap())
    private val downloads = MutableStateFlow<Map<String, TransferProgress>>(emptyMap())


    private val transfers = Semaphore(4)

    @Suppress("SwallowedException") // The cause is dropped on purpose: its message carries the URL.
    private suspend fun <T> withoutUrlInFailure(transfer: suspend () -> T): T =
        try { transfer() } catch (rejected: ResponseException) { throw TransferRejectedException(rejected.response.status.value) }


    override fun watchUpload(uploadUrl: String): Flow<TransferProgress?> =
        uploads.map { it[uploadUrl] }.distinctUntilChanged()

    override fun watchDownload(downloadUrl: String): Flow<TransferProgress?> =
        downloads.map { it[downloadUrl] }.distinctUntilChanged()
}

private const val MAX_TRANSFER_BYTES = 16 * 1024 * 1024
private const val UPLOAD_SECRET_BYTES = 32

// Domain label of the commitment to an upload secret; the service computes the same value.
private const val UPLOAD_COMMITMENT_LABEL = "social.remote-content.upload-secret.v1"

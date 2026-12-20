// kotlin.time.Clock replaces kotlinx-datetime's (removed in datetime 0.7): stdlib-only, still
// experimental on Kotlin 2.2.x. Only .now().toEpochMilliseconds() is used.
@file:OptIn(kotlin.time.ExperimentalTime::class)

package com.latenighthack.social.remotecontent.domain

import com.latenighthack.social.runtime.OperationsObserver
import com.latenighthack.social.runtime.record
import com.latenighthack.social.runtime.measure

import com.latenighthack.social.observability.*

import kotlinx.coroutines.flow.asStateFlow

import com.latenighthack.ktstore.Database
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.social.remotecontent.v1.ContentId
import com.latenighthack.social.remotecontent.v1.PendingAssetUpload
import com.latenighthack.social.remotecontent.v1.PendingUpload
import com.latenighthack.social.remotecontent.v1.ReserveAssetResponse
import com.latenighthack.social.runtime.*
import com.latenighthack.social.remotecontent.v1.copy
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.Job
import com.latenighthack.social.runtime.TaskHealth
import com.latenighthack.social.runtime.recoverTask
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withTimeoutOrNull
import kotlin.time.Clock

/**
 * Where an upload is in its lifecycle, from enqueued through the background transfer to done. This is
 * the durable-queue state; byte-level transfer progress is observed separately via
 * [RemoteContentClient.watchUpload].
 */
/** Stable failure categories; never expose capability URLs or raw transport exception messages. */
enum class UploadFailure { AUTHORIZATION_REJECTED, INVALID_CONTENT, PERMANENT_REJECTION, RETRIES_EXHAUSTED }

sealed interface UploadStatus {
    /** Enqueued and waiting — either not yet attempted, or between retries after a failed attempt. */
    data object Queued : UploadStatus

    /** The HTTP PUT is in flight. */
    data object Uploading : UploadStatus

    /**
     * The bytes have been fully uploaded and are being served from the download URL; for an asset
     * variant, they have been finalized.
     */
    data object Completed : UploadStatus

    /** Bytes are retained durably; background retry is paused until the host chooses an action. */
    data class Failed(val reason: UploadFailure) : UploadStatus
}

/** An observable upload: its content id, the URL it is served from, and its current [status]. */
data class Upload(
    val contentId: ContentId,
    val downloadUrl: String,
    val status: UploadStatus,
)

/** An observable asset-variant upload (RemoteAssets), keyed by its server-minted id and variant. */
data class AssetUpload(
    val assetId: String,
    val variant: String,
    val status: UploadStatus,
)

/**
 * Durable, set-and-forget uploads. [enqueue] mints the content id + URL synchronously (so the caller
 * gets a usable download URL immediately), durably queues the bytes, and returns — it does NOT wait
 * for the transfer, which happens in the background and is retried up to eight attempts, surviving restarts. Permanent or exhausted failures retain their bytes and are exposed as [UploadStatus.Failed].
 * The returned download URL is valid from the moment it is returned, though it 404s until the bytes
 * have been uploaded, so consumers must treat it as eventually consistent. [watchUploads] /
 * [watchUpload] expose each upload's progress and status so a UI can reflect the background transfer.
 */
interface RemoteContentUploader {
    /**
     * Mints the URL, durably queues the bytes, and returns an [Upload] handle (status [UploadStatus.Queued])
     * without waiting for the transfer. Use its `downloadUrl` immediately; observe its progress with
     * [watchUpload].
     */
    suspend fun enqueue(bytes: ByteArray, mimeType: String?): Upload

    /** Retry a failed upload using the same authorization. Expired authorization requires reattachment. */
    suspend fun retry(contentId: ContentId): Unit = throw UnsupportedOperationException("retry is unavailable")

    /** Delete the retained bytes of a failed upload. */
    suspend fun discardFailed(contentId: ContentId): Unit = throw UnsupportedOperationException("discard is unavailable")

    /** The uploads known this session (in-flight, retrying, or recently completed). */
    fun watchUploads(): Flow<List<Upload>>

    /** A single upload's progress and status, or null if it is unknown to this session. */
    fun watchUpload(contentId: ContentId): Flow<Upload?>

    /**
     * RemoteAssets: durably queues [bytes] for a variant reserved with
     * [RemoteContentClient.reserveAsset] under [secret] and returns without waiting. The background
     * loop PUTs them to the reservation's capability, then finalizes with [sha256] and [secret]. The
     * secret is persisted with the queued bytes so it survives a restart: it PUTs again while the
     * server has not accepted the bytes, and an already finalized variant (a duplicate finalize)
     * counts as success. [UploadStatus.Completed] means finalized.
     */
    suspend fun enqueueAsset(
        reservation: ReserveAssetResponse,
        secret: RemoteContentClient.UploadSecret,
        bytes: ByteArray,
        sha256: ByteArray,
    ): AssetUpload

    /** A single asset variant's status, or null if it is unknown to this session. */
    fun watchAssetUpload(assetId: String, variant: String): Flow<AssetUpload?>
}

/**
 * Backs [RemoteContentUploader] with a [PendingUploadStore] and a resumable background drain loop.
 * The real lifecycle is the no-arg [start]/[stop] — this uploader drives off the
 * [RemoteContentClient] transport, not lockers. It also satisfies [DomainLifecycle] (whose [start]
 * ignores its [LockersClient] and just delegates) so the app boots and stops it through the same
 * `Set<DomainLifecycle>` as every other manager. Resumable: [stop] cancels the loop and leaves the
 * queue intact for a later [start] to resume.
 */
class RemoteContentUploaderImpl(
    private val client: RemoteContentClient,
    private val database: Database,
    private val retryIntervalMillis: Long = DEFAULT_RETRY_INTERVAL_MILLIS,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Default),
    private val session: AccountSession? = null,
    private val observer: OperationsObserver = OperationsObserver.NONE,
) : RemoteContentUploader, DomainLifecycle, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    override suspend fun prepare() = socialTelemetry.measure("remote_content", "prepare") { (run observedOperation@ {
        store.prepare()
        assetStore.prepare()

        }) }
    override fun stop() = run { socialTelemetry.event("remote_content", "stop"); (run observedOperation@ {
        runner.stop()

        }) }
    override suspend fun enqueue(bytes: ByteArray, mimeType: String?): Upload = socialTelemetry.measure("remote_content", "enqueue") { (withSession { enqueueOwned(bytes, mimeType) }) }


    private var loadedOwner: String? = null
    private var loadedGeneration = -1L
    private val store = PendingUploadStore(database)
    private val assetStore = PendingAssetUploadStore(database)
    private val stateMutex = Mutex()

    // Observable status per upload, keyed by content id bytes. Completed entries are retained (bytes
    // already dropped from the durable store, so this is metadata only) so observers see completion.
    private val uploads = MutableStateFlow<Map<List<Byte>, Upload>>(emptyMap())
    // Asset variants by "assetId/variant", with the same retention as [uploads].
    private val assetUploads = MutableStateFlow<Map<String, AssetUpload>>(emptyMap())

    // Nudges the drain loop to attempt immediately when a new upload is enqueued, instead of waiting
    // out the retry interval. Conflated: coalesced nudges are fine since the loop drains everything.
    private val wake = Channel<Unit>(Channel.CONFLATED)

    private val mutableTaskHealth = kotlinx.coroutines.flow.MutableStateFlow<TaskHealth>(TaskHealth.Idle)
    override val taskHealth = mutableTaskHealth.asStateFlow()
    private val runner = com.latenighthack.social.runtime.ManagerRunner(scope)


    /** Launches the background drain loop. Idempotent; resumes a queue left by a prior [stop]. */
    fun start() {
        socialTelemetry.event("remote_content", "start")
        runner.start { recoverTask(mutableTaskHealth) { run() } }
    }

    /** [DomainLifecycle] entry point; the [lockers] client is unused (see the class doc). */
    override fun start(lockers: LockersClient) = start()


    override suspend fun stopAndJoin() {
        runner.stopAndJoin()
    }


    private suspend fun <T> withSession(block: suspend () -> T): T = if (session == null) block() else session.withAccount(block)

    private suspend fun enqueueOwned(bytes: ByteArray, mimeType: String?): Upload {
        // Mint the id + URLs up front; this is the only step that needs the server to be reachable,
        // and it hands back the download URL before the bytes are transferred.
        require(bytes.size <= 16 * 1024 * 1024) { "upload exceeds 16 MiB" }
        val owner = session.currentOwner()
        val created = client.createContent(mimeType)
        session?.requireOperationOwner()
        val upload = Upload(created.contentId, created.downloadUrl, UploadStatus.Queued)
        stateMutex.withLock {
        check(session.currentOwner() == owner) { "account changed during upload creation" }
        resetProjectionFor(owner)
        store.savePending(PendingUpload {
            contentId = created.contentId
            ownerAccountId = owner
            uploadUrl = created.uploadUrl
            downloadUrl = created.downloadUrl
            this.bytes = bytes
            createdAtMillis = Clock.System.now().toEpochMilliseconds()
        })
        uploads.update { (it + (created.contentId.rawValue.toList() to upload)).entries.toList().takeLast(1024).associate { it.toPair() } }
        }
        wake.trySend(Unit)
        return upload
    }

    private fun resetProjectionFor(owner: String) {
        if (loadedOwner != owner || loadedGeneration != (session?.generation?.value ?: 0L)) {
            uploads.value = emptyMap(); assetUploads.value = emptyMap()
            loadedOwner = owner; loadedGeneration = session?.generation?.value ?: 0L
        }
    }

    override suspend fun enqueueAsset(
        reservation: ReserveAssetResponse,
        secret: RemoteContentClient.UploadSecret,
        bytes: ByteArray,
        sha256: ByteArray,
    ): AssetUpload =
        socialTelemetry.measure("remote_content", "enqueueAsset") { withSession {
            val capability = requireNotNull(reservation.upload) { "reservation has no upload capability" }
            require(capability.maxBytes <= 0 || bytes.size <= capability.maxBytes) { "upload exceeds the reserved size" }
            val owner = session.currentOwner()
            val upload = AssetUpload(reservation.assetId, reservation.variant, UploadStatus.Queued)
            stateMutex.withLock {
                check(session.currentOwner() == owner) { "account changed during upload creation" }
                resetProjectionFor(owner)
                assetStore.savePending(PendingAssetUpload {
                    assetId = reservation.assetId
                    variant = reservation.variant
                    this.upload = capability
                    this.bytes = bytes
                    this.sha256 = sha256
                    // Persisted so a resumed upload can still finalize. Never interpolate this row.
                    uploadSecret = secret.bytes
                    ownerAccountId = owner
                    createdAtMillis = Clock.System.now().toEpochMilliseconds()
                })
                assetUploads.update { (it + (assetKey(upload.assetId, upload.variant) to upload)).bounded() }
            }
            wake.trySend(Unit)
            upload
        } }

    override fun watchAssetUpload(assetId: String, variant: String): Flow<AssetUpload?> =
        combine(assetUploads, session.ownerChanges()) { map, owner -> if (owner != null && owner == loadedOwner && loadedGeneration == (session?.generation?.value ?: 0L)) map[assetKey(assetId, variant)] else null }.distinctUntilChanged()

    override suspend fun retry(contentId: ContentId): Unit = withSession {
        stateMutex.withLock {
            val pending = store.getPending(contentId) ?: return@withLock
            check(session.owns(pending.ownerAccountId) && pending.failureReason.isNotEmpty()) { "upload is not an owned failure" }
            store.savePending(pending.copy(attempts = 0, failureReason = ""))
            uploads.update { (it + (contentId.rawValue.toList() to Upload(contentId, pending.downloadUrl, UploadStatus.Queued))).entries.toList().takeLast(1024).associate { entry -> entry.toPair() } }
        }
        wake.trySend(Unit)
        Unit
    }

    override suspend fun discardFailed(contentId: ContentId): Unit = withSession {
        stateMutex.withLock {
            val pending = store.getPending(contentId) ?: return@withLock
            check(session.owns(pending.ownerAccountId) && pending.failureReason.isNotEmpty()) { "upload is not an owned failure" }
            store.deletePending(contentId)
            uploads.update { it - setOf(contentId.rawValue.toList()) }
        }
    }

    override fun watchUploads(): Flow<List<Upload>> =
        combine(uploads, session.ownerChanges()) { map, owner -> if (owner != null && owner == loadedOwner && loadedGeneration == (session?.generation?.value ?: 0L)) map.values.toList() else emptyList() }.distinctUntilChanged()

    override fun watchUpload(contentId: ContentId): Flow<Upload?> =
        combine(uploads, session.ownerChanges()) { map, owner -> if (owner != null && owner == loadedOwner && loadedGeneration == (session?.generation?.value ?: 0L)) map[contentId.rawValue.toList()] else null }.distinctUntilChanged()

    private suspend fun run() {
        session.ownerChanges().collectLatest { owner ->
            stateMutex.withLock {
                val generation = session?.generation?.value ?: 0L
                if (loadedOwner != owner || loadedGeneration != generation) { uploads.value = emptyMap(); assetUploads.value = emptyMap() }
                loadedOwner = owner; loadedGeneration = generation
            }
            if (owner != null && session != null) store.pages().collect { page ->
                stateMutex.withLock {
                    check(session.currentOwner() == owner)
                    for (row in page) {
                        if (row.ownerAccountId.isNotEmpty()) continue
                        if (session.owns("")) store.savePending(row.copy(ownerAccountId = owner))
                        else row.contentId?.let { store.deletePending(it) }
                    }
                }
            }
            if (owner != null) withSession {
                if (session.currentOwner() != owner) throw CancellationException("account changed")
                runForOwner()
            }
        }
    }

    private suspend fun runForOwner() {
        // Re-surface uploads that survived a restart as queued, so observers see them resume. Anything
        // already tracked in memory (freshly enqueued) wins over the persisted snapshot.
        store.pages().collect { page ->
            val resumed = page.filter { session.owns(it.ownerAccountId) }.mapNotNull { pending ->
                val id = pending.contentId ?: return@mapNotNull null
                id.rawValue.toList() to Upload(id, pending.downloadUrl, failureStatus(pending) ?: UploadStatus.Queued)
            }.toMap()
            stateMutex.withLock { uploads.update { (resumed + it).entries.toList().takeLast(1024).associate { it.toPair() } } }
        }
        assetStore.pages().collect { page ->
            val resumed = page.filter { session.owns(it.ownerAccountId) }.associate { pending ->
                assetKey(pending.assetId, pending.variant) to
                    AssetUpload(pending.assetId, pending.variant, failureStatus(pending.failureReason) ?: UploadStatus.Queued)
            }
            stateMutex.withLock { assetUploads.update { (resumed + it).bounded() } }
        }
        while (true) {
            drainOnce()
            // Wait for a freshly enqueued upload, or fall through after the interval to retry
            // whatever failed last pass.
            withTimeoutOrNull(retryIntervalMillis) { wake.receive() }
        }
    }

    private suspend fun drainOnce() {
        var queueDepth = 0
        var unknownAge = 0
        var oldestAge = 0.0
        val now = Clock.System.now().toEpochMilliseconds()
        store.pages().collect { page ->
            val own = page.filter { session.owns(it.ownerAccountId) && it.failureReason.isEmpty() }
            queueDepth += own.size
            unknownAge += own.count { it.createdAtMillis <= 0 }
            oldestAge = maxOf(oldestAge, own.filter { it.createdAtMillis > 0 }.maxOfOrNull { (now - it.createdAtMillis).coerceAtLeast(0) / 1000.0 } ?: 0.0)
            for (batch in page.filter { session.owns(it.ownerAccountId) && it.failureReason.isEmpty() }.chunked(4)) kotlinx.coroutines.coroutineScope {
                batch.map { pending -> launch { transfer(pending) } }.forEach { it.join() }
            }
        }
        assetStore.pages().collect { page ->
            val own = page.filter { session.owns(it.ownerAccountId) && it.failureReason.isEmpty() }
            queueDepth += own.size
            oldestAge = maxOf(oldestAge, own.filter { it.createdAtMillis > 0 }.maxOfOrNull { (now - it.createdAtMillis).coerceAtLeast(0) / 1000.0 } ?: 0.0)
            for (batch in own.chunked(4)) kotlinx.coroutines.coroutineScope {
                batch.map { pending -> launch { transferAsset(pending) } }.forEach { it.join() }
            }
        }
        observer.record("content_queue", seconds = oldestAge, depth = queueDepth)
        observer.record("content_unknown_age", depth = unknownAge)
        socialTelemetry.event("remote_content", "queue", kind = "queue_depth", value = queueDepth.toDouble())
        socialTelemetry.event("remote_content", "queue", kind = "queue_age", value = oldestAge)
    }

    // Transport adapters may throw platform-specific failures; cancellation is handled first.
    @Suppress("TooGenericExceptionCaught")
    private suspend fun transfer(pending: com.latenighthack.social.remotecontent.v1.PendingUpload) {
        observer.measure("content_processing", pending.bytes.size.toLong()) {
            if (pending.createdAtMillis > 0) observer.record("content_wait", seconds = (Clock.System.now().toEpochMilliseconds() - pending.createdAtMillis).coerceAtLeast(0) / 1000.0)
            (run observedOperation@ {
        val contentId = pending.contentId ?: return@observedOperation
        val key = contentId.rawValue.toList()
        session?.requireOperationOwner()
        setStatus(key, UploadStatus.Uploading)
        try {
            kotlinx.coroutines.withTimeout(30_000) { client.upload(pending.uploadUrl, pending.bytes) }
            session?.requireOperationOwner()
            store.deletePending(contentId)
            setStatus(key, UploadStatus.Completed)
        } catch (_: kotlinx.coroutines.TimeoutCancellationException) {
            kotlinx.coroutines.currentCoroutineContext().ensureActive()
            recordFailure(pending, null)
        } catch (e: CancellationException) {
            throw e
        } catch (_: IllegalArgumentException) {
            recordFailure(pending, UploadFailure.INVALID_CONTENT)
        } catch (failure: TransferRejectedException) {
            recordFailure(pending, permanentFailure(failure.status, 408, 429))
        } catch (_: Exception) {
            recordFailure(pending, null)
        }

        })
        }
    }


    /**
     * PUTs the ciphertext unless an earlier attempt already had it accepted, then finalizes. A 409 on
     * the PUT means the service already holds accepted bytes for the variant, so finalize decides;
     * finalize is idempotent, so a variant finalized before a crash completes here. A finalize that
     * finds the staged bytes missing or different clears `uploaded` so the next attempt PUTs again.
     */
    // Transport adapters may throw platform-specific failures; cancellation is handled first.
    @Suppress("TooGenericExceptionCaught")
    private suspend fun transferAsset(pending: PendingAssetUpload) {
        observer.measure("content_processing", pending.bytes.size.toLong()) {
            val key = assetKey(pending.assetId, pending.variant)
            val capability = pending.upload ?: return@measure recordAssetFailure(pending, UploadFailure.INVALID_CONTENT)
            session?.requireOperationOwner()
            setAssetStatus(key, UploadStatus.Uploading)
            var row = pending
            try {
                kotlinx.coroutines.withTimeout(30_000) {
                    if (!row.uploaded) {
                        try {
                            client.putAsset(capability, row.bytes)
                        } catch (conflict: TransferRejectedException) {
                            if (conflict.status != 409) throw conflict
                        }
                        session?.requireOperationOwner()
                        row = row.copy(uploaded = true)
                        assetStore.savePending(row)
                    }
                    client.finalizeAsset(row.assetId, row.variant, row.sha256, RemoteContentClient.UploadSecret(row.uploadSecret))
                }
                session?.requireOperationOwner()
                assetStore.deletePending(row.assetId, row.variant)
                setAssetStatus(key, UploadStatus.Completed)
            } catch (_: kotlinx.coroutines.TimeoutCancellationException) {
                kotlinx.coroutines.currentCoroutineContext().ensureActive()
                recordAssetFailure(row, null)
            } catch (e: CancellationException) {
                throw e
            } catch (failure: RpcResponseException) {
                val expired = capability.expiresAtMillis > 0 && Clock.System.now().toEpochMilliseconds() >= capability.expiresAtMillis
                when (failure.code) {
                    Codes.FAILED_PRECONDITION, Codes.INVALID_ARGUMENT ->
                        if (expired) recordAssetFailure(row, UploadFailure.AUTHORIZATION_REJECTED)
                        else recordAssetFailure(row.copy(uploaded = false), null)
                    Codes.NOT_FOUND, Codes.PERMISSION_DENIED, Codes.UNAUTHENTICATED -> recordAssetFailure(row, UploadFailure.AUTHORIZATION_REJECTED)
                    else -> recordAssetFailure(row, null)
                }
            } catch (_: IllegalArgumentException) {
                recordAssetFailure(row, UploadFailure.INVALID_CONTENT)
            } catch (failure: TransferRejectedException) {
                // 400 joins the retryable statuses: a short or interrupted body; nothing was staged.
                recordAssetFailure(row, permanentFailure(failure.status, 400, 408, 429))
            } catch (_: Exception) {
                recordAssetFailure(row, null)
            }
        }
    }

    /** The permanent failure for a refused transfer, or null when it is worth retrying. */
    private fun permanentFailure(status: Int, vararg retryable: Int): UploadFailure? = when {
        status == 401 || status == 403 -> UploadFailure.AUTHORIZATION_REJECTED
        status in retryable || status !in 400..499 -> null
        else -> UploadFailure.PERMANENT_REJECTION
    }

    private suspend fun recordAssetFailure(pending: PendingAssetUpload, permanent: UploadFailure?) {
        session?.requireOperationOwner()
        socialTelemetry.event("remote_content", "retry", "retry")
        val attempts = (pending.attempts + 1).coerceAtMost(MAX_ATTEMPTS)
        val reason = permanent ?: UploadFailure.RETRIES_EXHAUSTED.takeIf { attempts >= MAX_ATTEMPTS }
        assetStore.savePending(pending.copy(attempts = attempts, failureReason = reason?.name ?: ""))
        setAssetStatus(assetKey(pending.assetId, pending.variant), reason?.let { UploadStatus.Failed(it) } ?: UploadStatus.Queued)
    }

    private suspend fun setAssetStatus(key: String, status: UploadStatus) = stateMutex.withLock {
        assetUploads.update { map -> map[key]?.let { (map + (key to it.copy(status = status))).bounded() } ?: map }
    }

    private fun failureStatus(pending: PendingUpload): UploadStatus.Failed? = failureStatus(pending.failureReason)

    private fun failureStatus(reason: String): UploadStatus.Failed? = if (reason.isEmpty()) null else
        UploadStatus.Failed(UploadFailure.entries.firstOrNull { it.name == reason } ?: UploadFailure.RETRIES_EXHAUSTED)

    private suspend fun recordFailure(pending: PendingUpload, permanent: UploadFailure?) {
        session?.requireOperationOwner()
        socialTelemetry.event("remote_content", "retry", "retry")
        val attempts = (pending.attempts + 1).coerceAtMost(MAX_ATTEMPTS)
        val reason = permanent ?: UploadFailure.RETRIES_EXHAUSTED.takeIf { attempts >= MAX_ATTEMPTS }
        store.savePending(pending.copy(attempts = attempts, failureReason = reason?.name ?: ""))
        pending.contentId?.let { setStatus(it.rawValue.toList(), reason?.let { UploadStatus.Failed(it) } ?: UploadStatus.Queued) }
    }

    private suspend fun setStatus(key: List<Byte>, status: UploadStatus) = stateMutex.withLock {
        uploads.update { map -> map[key]?.let { (map + (key to it.copy(status = status))).entries.toList().takeLast(1024).associate { it.toPair() } } ?: map }
    }

    private fun assetKey(assetId: String, variant: String) = "$assetId/$variant"

    private fun <K, V> Map<K, V>.bounded(): Map<K, V> = entries.toList().takeLast(1024).associate { it.toPair() }

    private companion object {
        const val MAX_ATTEMPTS = 8L
        const val DEFAULT_RETRY_INTERVAL_MILLIS = 15_000L
    }
}

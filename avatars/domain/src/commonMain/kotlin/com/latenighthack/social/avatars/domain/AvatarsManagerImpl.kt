package com.latenighthack.social.avatars.domain

import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.ktcrypto.AES
import com.latenighthack.ktcrypto.AESSymmetricKey
import com.latenighthack.ktcrypto.RNG
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.decodeKey
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.randomBytes
import com.latenighthack.ktstore.Database
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.observability.NoopSocialTelemetry
import com.latenighthack.social.observability.SocialTelemetry
import com.latenighthack.social.observability.SocialTelemetryOwner
import com.latenighthack.social.observability.event
import com.latenighthack.social.observability.measure
import com.latenighthack.social.profiles.domain.MyProfilesManager
import com.latenighthack.social.profiles.domain.replaceDisclosure
import com.latenighthack.social.profiles.v1.LocalPendingAvatar
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.remotecontent.domain.RemoteContentClient
import com.latenighthack.social.remotecontent.domain.RemoteContentUploader
import com.latenighthack.social.remotecontent.domain.UploadStatus
import com.latenighthack.social.runtime.DomainLifecycle
import com.latenighthack.social.runtime.ManagerRunner
import com.latenighthack.social.runtime.TaskHealth
import com.latenighthack.social.runtime.recoverTask
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

/**
 * Backs [AvatarsManager]. [setAvatar] reserves, encrypts and hands the ciphertext to the durable
 * [RemoteContentUploader], then records the unpublished revision in a [PendingAvatarStore]. The
 * resumable run loop (started with [start]) publishes each recorded revision of an owned profile
 * once its variants are finalized, so a revision queued before a restart is still published.
 */
class AvatarsManagerImpl(
    private val myProfiles: MyProfilesManager,
    private val client: RemoteContentClient,
    private val uploader: RemoteContentUploader,
    database: Database,
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Default),
) : AvatarsManager, DomainLifecycle, SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    private val store = PendingAvatarStore(database)
    private val runner = ManagerRunner(scope)
    private val mutableTaskHealth = MutableStateFlow<TaskHealth>(TaskHealth.Idle)
    override val taskHealth = mutableTaskHealth.asStateFlow()

    // Bumped after a revision is recorded so the run loop picks it up.
    private val recorded = MutableStateFlow(0L)

    private val cacheMutex = Mutex()
    private val cache = linkedMapOf<String, ByteArray>()

    override suspend fun prepare() = store.prepare()

    override fun start(lockers: LockersClient) {
        socialTelemetry.event("avatars", "start")
        runner.start(lockers) { recoverTask(mutableTaskHealth) { run() } }
    }

    override fun stop() {
        socialTelemetry.event("avatars", "stop")
        runner.stop()
    }

    override suspend fun stopAndJoin() = runner.stopAndJoin()

    override suspend fun setAvatar(profileId: ProfileId, variants: List<AvatarsManager.Variant>): Long =
        socialTelemetry.measure("avatars", "setAvatar") { runner.command { setAvatarOwned(profileId, variants) } }

    override suspend fun load(profile: Profile, variant: String): ByteArray? = socialTelemetry.measure("avatars", "load") {
        val avatar = profile.encryptedAvatar() ?: return@measure null
        val disclosed = avatar.variants.firstOrNull { it.variant == variant } ?: return@measure null
        val cacheKey = "${avatar.assetId}/$variant/${avatar.revision}"
        cacheMutex.withLock { cache[cacheKey] }?.let { return@measure it }

        val resolved = client.resolveAsset(avatar.assetId, variant)
        val ciphertext = client.download(resolved.url).bytes
        check(SHA256.digest(ciphertext).contentEquals(disclosed.sha256)) { "avatar ciphertext does not match its disclosed digest" }
        val plaintext = AES.GCM.decrypt(
            AESSymmetricKey.decodeKey(disclosed.contentKey),
            ciphertext,
            aad(avatar.assetId, variant, avatar.revision),
        )
        cacheMutex.withLock {
            cache[cacheKey] = plaintext
            while (cache.size > CACHE_ENTRIES) cache.remove(cache.keys.first())
        }
        plaintext
    }

    private suspend fun setAvatarOwned(profileId: ProfileId, variants: List<AvatarsManager.Variant>): Long {
        require(variants.isNotEmpty()) { "an avatar needs at least one variant" }
        require(variants.map { it.name }.toSet().size == variants.size) { "variant names must be unique" }
        require(variants.all { VARIANT_NAME.matches(it.name) }) { "invalid variant name" }
        val profile = checkNotNull(myProfiles.getProfile(profileId)) { "unknown profile" }
        val stripped = variants.map { it.name to ImageMetadata.strip(it.mimeType, it.bytes) }
        val revision = maxOf(
            profile.encryptedAvatar()?.revision ?: 0L,
            store.getPending(profileId)?.avatar?.revision ?: 0L,
        ) + 1

        // The asset id is server-minted, so reserve before encrypting: the AAD binds it. The
        // ciphertext size is known up front (nonce ‖ ciphertext ‖ tag). The upload is bound to a
        // fresh per-asset secret, never to the account.
        val secret = RemoteContentClient.UploadSecret.generate()
        var assetId: String? = null
        val reservations = stripped.map { (name, bytes) ->
            client.reserveAsset(MEDIA_CLASS, name, (bytes.size + GCM_OVERHEAD).toLong(), secret, assetId).also { assetId = it.assetId }
        }
        val id = reservations.first().assetId
        val sealed = stripped.zip(reservations).map { (variant, reservation) ->
            val (name, bytes) = variant
            val key = RNG.randomBytes(KEY_BYTES)
            val ciphertext = AES.GCM.encrypt(AESSymmetricKey.decodeKey(key), bytes, aad(id, name, revision))
            check(ciphertext.size == bytes.size + GCM_OVERHEAD) { "unexpected AES-GCM framing" }
            val digest = SHA256.digest(ciphertext)
            uploader.enqueueAsset(reservation, secret, ciphertext, digest)
            Profile.DisclosurePayload.Avatar.EncryptedVariant(
                variant = name,
                contentKey = key,
                sha256 = digest,
                mimeType = variants.first { it.name == name }.mimeType,
            )
        }
        // Recorded after the uploads are queued: a crash in between leaves an unpublished asset,
        // never a disclosure waiting on bytes that will not arrive.
        store.savePending(LocalPendingAvatar(
            profileId = profileId,
            avatar = Profile.DisclosurePayload.Avatar(assetId = id, revision = revision, variants = sealed),
        ))
        recorded.update { it + 1 }
        return revision
    }

    private suspend fun run() {
        combine(myProfiles.getProfileList(), recorded) { ids, _ -> ids.toSet() }.collectLatest { owned ->
            coroutineScope {
                for (pending in store.getAllPending()) {
                    if (pending.profileId in owned) launch { publish(pending) }
                }
            }
        }
    }

    /** Waits for every variant to be finalized, then publishes the revision if it is newer. */
    private suspend fun publish(pending: LocalPendingAvatar) {
        val profileId = pending.profileId ?: return
        val avatar = pending.avatar ?: return
        for (variant in avatar.variants) awaitFinalized(avatar.assetId, variant.variant)
        val published = myProfiles.getProfile(profileId)?.encryptedAvatar()?.revision ?: 0L
        if (published < avatar.revision) {
            myProfiles.updateProfile(profileId) { replaceDisclosure { this.avatar = avatar } }
            socialTelemetry.event("avatars", "published")
        }
        if (store.getPending(profileId)?.avatar?.revision == avatar.revision) store.deletePending(profileId)
    }

    /**
     * Completes once the uploader reports the variant finalized. A variant this session's uploader
     * does not know (finalized before a restart) is checked with the server instead.
     */
    private suspend fun awaitFinalized(assetId: String, variant: String) {
        uploader.watchAssetUpload(assetId, variant).first { upload ->
            when {
                upload?.status == UploadStatus.Completed -> true
                upload == null -> isFinalized(assetId, variant)
                else -> false
            }
        }
    }

    // Transport failures differ by platform; any of them means "not known to be finalized yet".
    @Suppress("TooGenericExceptionCaught")
    private suspend fun isFinalized(assetId: String, variant: String): Boolean = try {
        client.resolveAsset(assetId, variant)
        true
    } catch (cancelled: CancellationException) {
        throw cancelled
    } catch (missing: RpcResponseException) {
        if (missing.code != Codes.NOT_FOUND) socialTelemetry.event("avatars", "resolve_failed")
        false
    } catch (_: Exception) {
        false
    }

    private companion object {
        const val MEDIA_CLASS = "avatar"
        const val KEY_BYTES = 32
        const val GCM_OVERHEAD = 12 + 16
        const val CACHE_ENTRIES = 64
        val VARIANT_NAME = Regex("^[a-z0-9][a-z0-9_-]{0,31}$")

        /** `PAE("social/avatars/v1", asset id, variant, revision)`: u64be(length) ‖ bytes per field. */
        fun aad(assetId: String, variant: String, revision: Long): ByteArray {
            val fields = listOf("social/avatars/v1".encodeToByteArray(), assetId.encodeToByteArray(), variant.encodeToByteArray(), i64(revision))
            return fields.fold(ByteArray(0)) { out, field -> out + i64(field.size.toLong()) + field }
        }

        fun i64(value: Long): ByteArray = ByteArray(8) { i -> (value ushr (8 * (7 - i))).toByte() }

        /** The encrypted avatar disclosed by this profile, or null if none (or only a legacy URL). */
        fun Profile.encryptedAvatar(): Profile.DisclosurePayload.Avatar? = disclosures.firstNotNullOfOrNull { signed ->
            (Profile.DisclosurePayload.fromByteArray(signed.content).content as? Profile.DisclosurePayload.OneOfContent.avatar)?.value
        }?.takeIf { it.assetId.isNotEmpty() }
    }
}

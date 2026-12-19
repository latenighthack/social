package com.latenighthack.social.remotecontent.domain

import com.latenighthack.ktstore.*
import com.latenighthack.social.remotecontent.v1.PendingAssetUpload
import com.latenighthack.social.remotecontent.v1.fromByteArray
import com.latenighthack.social.remotecontent.v1.toByteArray
import com.latenighthack.social.runtime.storePages

/**
 * Device-local durable queue of asset variants whose ciphertext has not yet been finalized. Keyed by
 * asset id and variant. Survives restarts, letting the uploader resume mid-way.
 */
internal class PendingAssetUploadStore(private val handle: Database) : Store<PendingAssetUpload>(handle, PendingAssetUploadStoreDefinitionV1) {
    private val assetKey = PendingAssetUploadStoreDefinitionV1.assetKey

    fun pages() = storePages(handle, PendingAssetUploadStoreDefinitionV1, assetKey, pageSize = 4)

    suspend fun getPending(assetId: String, variant: String): PendingAssetUpload? = get(assetKey.eq(assetStoreKey(assetId, variant)))

    suspend fun savePending(pending: PendingAssetUpload) = save(pending)

    suspend fun deletePending(assetId: String, variant: String) = delete(assetKey.eq(assetStoreKey(assetId, variant)))
}

/** Asset ids are URL-safe base64 and variants `[a-z0-9_-]`, so the separator is unambiguous. */
internal fun assetStoreKey(assetId: String, variant: String): ByteArray = "$assetId/$variant".encodeToByteArray()

private val PendingAssetUpload.assetKeyStorage: ByteArray get() = assetStoreKey(assetId, variant)

object PendingAssetUploadStoreDefinitionV1 : StoreDefinition<PendingAssetUpload>(
    StoreName("pending_asset_uploads"), "PendingAssetUpload-protobuf-v1", PendingAssetUpload.Companion::fromByteArray, PendingAssetUpload::toByteArray,
) {
    val assetKey = bytesIndex(IndexName("assetIdVariantUtf8"), PendingAssetUpload::assetKeyStorage, "utf8-v1").also { primaryKey(it) }
}

package com.latenighthack.social.avatars.domain

import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileId

/**
 * Encrypted profile avatars over RemoteAssets. Each revision is a new opaque asset whose variants
 * are encrypted on device, each under its own random AES-256-GCM key with an AAD that binds the
 * asset id, the variant and the revision. Only ciphertext reaches the server; the locators, keys
 * and digests travel inside the profile's signed avatar disclosure. A new revision is published only
 * after all of its variants are finalized. Revisions already disclosed cannot be recalled.
 */
interface AvatarsManager {
    /**
     * One rendition of the photo (for example `original` or `thumb`), already resized by platform
     * image code. [name] is the RemoteAssets variant label (`[a-z0-9][a-z0-9_-]{0,31}`); [mimeType]
     * is `image/jpeg` or `image/png`, whose metadata is stripped before encryption.
     */
    class Variant(val name: String, val mimeType: String, val bytes: ByteArray)

    fun start(lockers: LockersClient)
    fun stop()

    /**
     * Strips metadata from and encrypts [variants], reserves them as one new asset and durably
     * queues the ciphertext, then returns the new revision without waiting for the transfer. The
     * revision becomes [profileId]'s avatar disclosure once every variant is finalized, also when
     * that happens after a restart.
     */
    suspend fun setAvatar(profileId: ProfileId, variants: List<Variant>): Long

    /**
     * The decrypted [variant] of [profile]'s encrypted avatar, or null when it discloses none (or not
     * that variant). Resolves the locator, downloads the ciphertext, checks it against the disclosed
     * digest and decrypts it; results are cached in memory. Fails when the bytes or key do not match.
     */
    suspend fun load(profile: Profile, variant: String): ByteArray?
}

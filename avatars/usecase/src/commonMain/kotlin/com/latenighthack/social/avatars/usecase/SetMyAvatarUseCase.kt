package com.latenighthack.social.avatars.usecase

import com.latenighthack.social.observability.*

import com.latenighthack.social.avatars.domain.AvatarsManager
import com.latenighthack.social.profiles.domain.MyProfilesManager
import kotlinx.coroutines.flow.first

/**
 * Sets the user's profile avatar from the given renditions of one photo (for example `original`
 * and `thumb`, resized by platform image code). The variants are encrypted on device and uploaded
 * in the background; the new revision is disclosed on the profile once every variant is finalized.
 * Mono-profile for now: updates the first profile. Returns the new revision.
 */
class SetMyAvatarUseCase(
    private val avatars: AvatarsManager,
    private val myProfiles: MyProfilesManager,
) : SocialTelemetryOwner {
    override var socialTelemetry: SocialTelemetry = NoopSocialTelemetry

    suspend fun set(variants: List<AvatarsManager.Variant>): Long = socialTelemetry.measure("avatars", "setMyAvatar") {
        val profileId = myProfiles.getProfileList().first().firstOrNull()
            ?: error("a profile must exist before setting an avatar")
        avatars.setAvatar(profileId, variants)
    }
}

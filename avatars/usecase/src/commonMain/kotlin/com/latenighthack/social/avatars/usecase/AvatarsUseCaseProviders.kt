package com.latenighthack.social.avatars.usecase

import com.latenighthack.social.observability.*

import com.latenighthack.social.avatars.domain.AvatarsManager
import com.latenighthack.social.profiles.domain.MyProfilesManager
import com.latenighthack.social.remotecontent.domain.RemoteContentUploader
import com.latenighthack.social.rooms.domain.RoomsManager
import me.tatarka.inject.annotations.Provides

/**
 * kotlin-inject bindings for the avatars use cases. Requires AvatarsProviders, RemoteContentProviders,
 * ProfilesProviders and RoomsProviders in the component.
 */
interface AvatarsUseCaseProviders : SocialTelemetryProviders {
    @Provides
    fun setMyAvatarUseCase(avatars: AvatarsManager, myProfiles: MyProfilesManager): SetMyAvatarUseCase =
        SetMyAvatarUseCase(avatars, myProfiles).observedBy(socialTelemetry())

    @Provides
    fun setRoomAvatarUseCase(uploader: RemoteContentUploader, rooms: RoomsManager): SetRoomAvatarUseCase =
        SetRoomAvatarUseCase(uploader, rooms).observedBy(socialTelemetry())
}

package com.latenighthack.social.avatars.domain

import com.latenighthack.ktstore.Database
import com.latenighthack.social.observability.SocialFeatureDescriptor
import com.latenighthack.social.observability.SocialTelemetryProviders
import com.latenighthack.social.observability.observedBy
import com.latenighthack.social.profiles.domain.MyProfilesManager
import com.latenighthack.social.remotecontent.domain.RemoteContentClient
import com.latenighthack.social.remotecontent.domain.RemoteContentUploader
import com.latenighthack.social.runtime.DomainLifecycle
import com.latenighthack.social.runtime.SocialRuntimeProviders
import com.latenighthack.social.runtime.SocialScope
import com.latenighthack.social.runtime.SocialTaskScope
import me.tatarka.inject.annotations.IntoSet
import me.tatarka.inject.annotations.Provides

/**
 * kotlin-inject bindings for encrypted avatars. Requires ProfilesProviders and RemoteContentProviders
 * in the component; the app's [Database] must include [AvatarsStorage.definitions].
 */
interface AvatarsProviders : SocialRuntimeProviders, SocialTelemetryProviders {
    @Provides
    @IntoSet
    fun avatarsObservabilityFeature(): SocialFeatureDescriptor = SocialFeatureDescriptor("avatars")

    @Provides
    @SocialScope
    fun avatarsManagerImpl(
        myProfiles: MyProfilesManager,
        client: RemoteContentClient,
        uploader: RemoteContentUploader,
        database: Database,
        tasks: SocialTaskScope,
    ): AvatarsManagerImpl = AvatarsManagerImpl(myProfiles, client, uploader, database, scope = tasks.scope).observedBy(socialTelemetry())

    @Provides
    fun avatarsManager(impl: AvatarsManagerImpl): AvatarsManager = impl

    @Provides
    @IntoSet
    fun avatarsLifecycle(impl: AvatarsManagerImpl): DomainLifecycle = impl
}

package com.latenighthack.social.avatars.usecase

import assertk.assertThat
import assertk.assertions.isEqualTo
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.avatars.domain.AvatarsManager
import com.latenighthack.social.common.v1.SignedContent
import com.latenighthack.social.profiles.domain.MyProfilesManager
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileBuilder
import com.latenighthack.social.profiles.v1.ProfileId
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.runBlocking
import kotlin.test.Test

class SetMyAvatarUseCaseTest {

    private class FakeAvatars : AvatarsManager {
        var set: Pair<ProfileId, List<AvatarsManager.Variant>>? = null
        override fun start(lockers: LockersClient) = error("unused")
        override fun stop() = error("unused")
        override suspend fun setAvatar(profileId: ProfileId, variants: List<AvatarsManager.Variant>): Long {
            set = profileId to variants
            return 3
        }
        override suspend fun load(profile: Profile, variant: String): ByteArray? = error("unused")
    }

    private class FakeMyProfiles(private val profileId: ProfileId?) : MyProfilesManager {
        override fun getProfileList(): Flow<List<ProfileId>> = flowOf(listOfNotNull(profileId))
        override val isLoaded: StateFlow<Boolean> = MutableStateFlow(true)
        override fun watchLoadedProfiles(): Flow<List<ProfileId>?> = flowOf(listOfNotNull(profileId))
        override suspend fun hasProfileCached(): Boolean = profileId != null
        override suspend fun updateProfile(profileId: ProfileId, builder: ProfileBuilder.() -> Unit) = error("unused")
        override fun start(lockers: LockersClient) = error("unused")
        override fun stop() = error("unused")
        override suspend fun createProfile(displayName: String): ProfileId = error("unused")
        override suspend fun deriveSharedSecret(profileId: ProfileId, peerPublicKey: ByteArray): ByteArray? =
            error("unused")
        override suspend fun sign(profileId: ProfileId, label: Long, content: ByteArray): SignedContent? =
            error("unused")
        override fun getProfile(id: ProfileId): Profile? = error("unused")
        override fun watchProfile(id: ProfileId): Flow<Profile?> = error("unused")
        override fun getProfiles(ids: List<ProfileId>): List<Profile?> = error("unused")
        override fun watchProfiles(ids: List<ProfileId>): Flow<List<Profile?>> = error("unused")
    }

    @Test
    fun `set encrypts the variants as a new avatar revision of the first profile`() = runBlocking {
        val avatars = FakeAvatars()
        val profileId = ProfileId { rawValue = byteArrayOf(1) }
        val variants = listOf(AvatarsManager.Variant("original", "image/png", byteArrayOf(7, 7)))

        val revision = SetMyAvatarUseCase(avatars, FakeMyProfiles(profileId)).set(variants)

        assertThat(revision).isEqualTo(3L)
        assertThat(avatars.set).isEqualTo(profileId to variants)
    }

    @Test
    fun `set fails when the user has no profile yet`() {
        try {
            runBlocking { SetMyAvatarUseCase(FakeAvatars(), FakeMyProfiles(profileId = null)).set(emptyList()) }
            error("expected failure")
        } catch (e: IllegalStateException) {
            assertThat(e.message).isEqualTo("a profile must exist before setting an avatar")
        }
    }
}

package com.latenighthack.social.profiles.usecase

import com.latenighthack.social.profiles.domain.MyProfilesManager
import com.latenighthack.social.profiles.domain.replaceDisclosure
import kotlinx.coroutines.flow.first

/**
 * Sets the user's display name to [name]. Mono-profile for now: updates the first profile,
 * creating one if the user has none yet. Waits until the profile list is confirmed with the server
 * ([MyProfilesManager.isLoaded]), so a device that hasn't loaded yet never creates a duplicate.
 */
class UpdateMyDisplayNameUseCase(
    private val myProfiles: MyProfilesManager,
) {
    suspend fun update(name: String) {
        myProfiles.isLoaded.first { it }
        val existing = myProfiles.getProfileList().first().firstOrNull()
        if (existing == null) {
            myProfiles.createProfile(name)
        } else {
            myProfiles.updateProfile(existing) {
                replaceDisclosure { displayName { value = name } }
            }
        }
    }
}

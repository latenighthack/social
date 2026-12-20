package com.latenighthack.social.profiles.domain

import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountKeySource
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.account.domain.AccountManagerImpl
import com.latenighthack.social.largetest.SecretLeakGuard
import com.latenighthack.social.largetest.runSocialServerTest
import com.latenighthack.social.observability.observedBy
import com.latenighthack.social.profiles.v1.ProfileSource
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.profiles.v1.toByteArray
import kotlinx.coroutines.flow.first
import kotlin.test.Test
import kotlin.test.assertTrue

/** The account and profile private keys never reach telemetry, stdout/stderr or an error or state's text. */
class ProfileSecretLeakTest {
    @Test(timeout = 60_000)
    fun `account and profile creation keep private keys out of captured text`() = runSocialServerTest { server ->
        val guard = SecretLeakGuard()
        val account = AccountManagerImpl(KeyValueStore(InMemoryKeyValueStoreDelegate())).observedBy(guard.telemetry)
        val profiles = MyProfilesManagerImpl(account).observedBy(guard.telemetry)
        val keys = AccountKeySource(account)
        val profileKeys = ProfileKeySource(profiles, keys)
        val lockers = LockersClient.create(
            rpcClient = server.rpcClient,
            database = Database(ConnectorStorage.configuration("leak-profiles-${kotlin.random.Random.nextLong()}"), InMemoryStoreDelegate()),
            keyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
            keySource = keys, appVersion = Version(0, 0, 1), lockKeySource = profileKeys, readAuthority = profileKeys,
        )
        account.start(lockers); profiles.start(lockers)
        val id = guard.run {
            account.createAccount()
            account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
            val id = profiles.createProfile("Alice")
            profiles.updateProfile(id) { replaceDisclosure { displayName { value = "Alice B" } } }
            id
        }

        val room = (account.lifecycle.value as AccountManager.Lifecycle.Ready).privateRoom
        val source = lockers.typed(ProfileKeyspaces.PROFILE_SOURCE, ProfileSource::toByteArray, ProfileSource.Companion::fromByteArray)
            .getLocker(room, id.toSourceLockerId())!!
        val profileKey = account.unprotectSecret("profile/${id.rawValue.toList()}", source.encryptedPrivateKey)
        assertTrue(profileKey.isNotEmpty())
        guard.secret("profile private key", profileKey)
        guard.secret("account private key", account.exportIdentity().privateKey)
        guard.observe(account.lifecycle.value, profiles.getProfile(id)?.disclosures?.size)

        guard.assertClean()
        profiles.stop(); account.stop(); lockers.close()
    }
}

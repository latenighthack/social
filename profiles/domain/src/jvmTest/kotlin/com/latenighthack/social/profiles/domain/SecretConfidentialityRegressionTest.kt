package com.latenighthack.social.profiles.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.social.largetest.ServerKind
import com.latenighthack.social.largetest.runSocialServerTest
import com.latenighthack.ktstore.*
import com.latenighthack.lockers.common.v1.*
import com.latenighthack.lockers.connector.*
import com.latenighthack.social.account.domain.*
import com.latenighthack.social.profiles.v1.*
import kotlinx.coroutines.flow.first
import kotlin.test.*

class SecretConfidentialityRegressionTest {
    private class Party(val account: AccountManagerImpl, val profiles: MyProfilesManagerImpl, val lockers: LockersClient) {
        fun close() { profiles.stop(); account.stop(); lockers.close() }
    }
    private suspend fun party(rpc: RpcClient): Party {
        val account = AccountManagerImpl(KeyValueStore(InMemoryKeyValueStoreDelegate()))
        val keys = AccountKeySource(account)
        val profiles = MyProfilesManagerImpl(account)
        val profileKeys = ProfileKeySource(profiles, keys)
        val lockers = LockersClient.create(rpcClient=rpc,
            database=Database(ConnectorStorage.configuration("review-profiles-${kotlin.random.Random.nextLong()}"), InMemoryStoreDelegate()),
            keyValueStore=KeyValueStore(InMemoryKeyValueStoreDelegate()), keySource=keys, appVersion=Version(0,0,1),
            lockKeySource=profileKeys, readAuthority=profileKeys)
        account.start(lockers); profiles.start(lockers); account.createAccount()
        account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
        return Party(account, profiles, lockers)
    }
    @Test(timeout=30000) fun accountPublicIdMustNotRevealPrivateProfileKeys() = runSocialServerTest { server ->
        val owner = party(server.rpcClient)
        val stranger = party(server.rpcClient)
        try {
            val id = owner.profiles.createProfile("owner")
            val room = (owner.account.lifecycle.value as AccountManager.Lifecycle.Ready).privateRoom
            val sources = stranger.lockers.typed(ProfileKeyspaces.PROFILE_SOURCE, ProfileSource::toByteArray, ProfileSource.Companion::fromByteArray)
            if (server.kind == ServerKind.GO) {
                // The Go server serves the account room only to its owner (docs/keyspaces.md).
                val denied = assertFailsWith<RpcResponseException> { sources.getLocker(room, id.toSourceLockerId()) }
                assertEquals(Codes.PERMISSION_DENIED, denied.code)
            } else {
                val leaked = sources.getLocker(room, id.toSourceLockerId())
                assertTrue(leaked == null || leaked.privateKey.isEmpty(), "a different account read the raw profile private key")
                assertTrue(leaked!!.encryptedPrivateKey.isNotEmpty())
                assertFails { stranger.account.unprotectSecret("profile/${id.rawValue.toList()}", leaked.encryptedPrivateKey) }
            }
            val own = owner.lockers.typed(ProfileKeyspaces.PROFILE_SOURCE, ProfileSource::toByteArray, ProfileSource.Companion::fromByteArray)
                .getLocker(room, id.toSourceLockerId())
            assertTrue(own!!.privateKey.isEmpty(), "the raw profile private key was stored")
            val clear = owner.account.unprotectSecret("profile/${id.rawValue.toList()}", own.encryptedPrivateKey)
            assertTrue(clear.isNotEmpty())
        } finally { stranger.close(); owner.close() }
    }
}

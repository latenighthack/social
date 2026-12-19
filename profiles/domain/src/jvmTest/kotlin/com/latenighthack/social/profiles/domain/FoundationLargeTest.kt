package com.latenighthack.social.profiles.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockerWriteException
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountKeySource
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.domain.AccountManagerImpl
import com.latenighthack.social.largetest.ServerKind
import com.latenighthack.social.largetest.runSocialServerTest
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.ProfileSource
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.profiles.v1.toByteArray
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNotEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

/**
 * S1 Foundation large tests: the unmodified KMP client domain managers against a real server. They
 * run on the in-process Kotlin server (`jvmTest`) and on the Go `socialtestd` (`jvmGoTest`), with
 * identical bodies and assertions, except where the Go server's owner-only reads of the account room
 * (docs/keyspaces.md) differ from the Kotlin server's world-readable ciphertext.
 */
class FoundationLargeTest {

    /** The state a device keeps across a process restart: its keys and its local cache. */
    private class Persistence(val accountKeys: InMemoryKeyValueStoreDelegate = InMemoryKeyValueStoreDelegate()) {
        val connectorState = InMemoryKeyValueStoreDelegate()
        val cache = InMemoryStoreDelegate()
        val cacheName = "foundation-${kotlin.random.Random.nextLong()}"
    }

    /** One client process: account + profile managers over a lockers client. */
    private class Device(rpc: RpcClient, val persistence: Persistence = Persistence()) {
        val account = AccountManagerImpl(KeyValueStore(persistence.accountKeys))
        val profiles = MyProfilesManagerImpl(account)
        private val keys = AccountKeySource(account)
        private val profileKeys = ProfileKeySource(profiles, keys)
        private val rpcClient = rpc
        lateinit var lockers: LockersClient

        suspend fun open(): Device {
            lockers = LockersClient.create(
                rpcClient = rpcClient,
                database = Database(
                    ConnectorStorage.configuration(persistence.cacheName, ProfilesStorage.definitions),
                    persistence.cache,
                ),
                keyValueStore = KeyValueStore(persistence.connectorState),
                keySource = keys,
                appVersion = Version(0, 0, 1),
                lockKeySource = profileKeys,
                readAuthority = profileKeys,
            )
            account.start(lockers)
            profiles.start(lockers)
            return this
        }

        suspend fun createAccount(): ByteArray {
            val accountId = account.createAccount()
            ready()
            return accountId
        }

        suspend fun ready(): Lifecycle.Ready = account.lifecycle.first { it is Lifecycle.Ready } as Lifecycle.Ready

        /** Stops the managers and the client, as on process exit. Persistence survives. */
        suspend fun close() {
            profiles.stop()
            account.stop()
            lockers.closeAndJoin()
        }

        fun profileClient() = lockers.typed(ProfileKeyspaces.PROFILE, Profile::toByteArray, Profile.Companion::fromByteArray)
        fun sourceClient() = lockers.typed(ProfileKeyspaces.PROFILE_SOURCE, ProfileSource::toByteArray, ProfileSource.Companion::fromByteArray)
        fun accountStateClient() = lockers.typed(ACCOUNT_STATE, ::rawBytes, ::rawBytes)
    }

    private suspend fun device(rpc: RpcClient, persistence: Persistence = Persistence()) = Device(rpc, persistence).open()

    private suspend fun MyProfilesManager.names(ids: List<ProfileId>) =
        watchProfiles(ids).first { all -> all.all { it != null } }.map { it?.displayName() }

    @Test(timeout = 60_000)
    fun `an account with two profiles is visible again to a restarted client with the same keys`() =
        runSocialServerTest { server ->
            val first = device(server.rpcClient)
            val accountId = first.createAccount()
            val work = first.profiles.createProfile("Alice Work")
            val home = first.profiles.createProfile("Alice Home")
            assertNotEquals(work, home)

            // Each profile has its own room holding one signed display-name disclosure.
            for ((id, name) in listOf(work to "Alice Work", home to "Alice Home")) {
                val profile = first.profileClient().getLocker(id.toRoomId(), id.toProfileLockerId())
                assertNotNull(profile)
                assertEquals(name, profile.displayName())
                assertEquals(1, profile.disclosures.size)
                assertTrue(profile.disclosures.first().signatures.first().signature.isNotEmpty())
            }
            first.close()

            // New client instance and cache, same account key: both profiles come back from the server.
            val restarted = device(
                server.rpcClient,
                Persistence(accountKeys = first.persistence.accountKeys),
            )
            val ready = restarted.ready()
            assertContentEquals(accountId, ready.accountId)
            assertEquals(setOf(work, home), restarted.profiles.getProfileList().first { it.size == 2 }.toSet())
            assertEquals(
                listOf("Alice Work", "Alice Home"),
                restarted.profiles.names(listOf(work, home)),
            )
            assertTrue(restarted.profiles.isLoaded.first { it })
            restarted.close()
        }

    @Test(timeout = 60_000)
    fun `a second device observes profile changes live and after reconnecting`() =
        runSocialServerTest { server ->
            val first = device(server.rpcClient)
            first.createAccount()
            val profile = first.profiles.createProfile("Alice")

            // The second device restores the same account from its exported identity.
            val second = device(server.rpcClient)
            second.account.restoreAccount(first.account.exportIdentity().privateKey)
            second.ready()
            assertEquals(listOf("Alice"), second.profiles.names(listOf(profile)))

            // Live: a rename on the first device reaches the connected second device.
            first.profiles.updateProfile(profile) { replaceDisclosure { displayName { value = "Alice Renamed" } } }
            second.profiles.watchProfile(profile).first { it?.displayName() == "Alice Renamed" }

            // A new profile on the first device also appears on the second.
            val extra = first.profiles.createProfile("Alice Extra")
            assertEquals(setOf(profile, extra), second.profiles.getProfileList().first { it.size == 2 }.toSet())

            // Reconnect: the second device goes away, a change happens, it comes back with its cache.
            val secondState = second.persistence
            second.close()
            first.profiles.updateProfile(profile) { replaceDisclosure { displayName { value = "Alice Offline Edit" } } }

            val reconnected = device(server.rpcClient, secondState)
            reconnected.ready()
            reconnected.profiles.watchProfile(profile).first { it?.displayName() == "Alice Offline Edit" }
            assertEquals("Alice Offline Edit", reconnected.profiles.getProfile(profile)?.displayName())

            reconnected.close()
            first.close()
        }

    @Test(timeout = 60_000)
    fun `another account cannot write or read secrets from an account or its profiles`() =
        runSocialServerTest { server ->
            val owner = device(server.rpcClient)
            owner.createAccount()
            val profile = owner.profiles.createProfile("Owner")
            val accountRoom = owner.ready().privateRoom

            val stranger = device(server.rpcClient)
            stranger.createAccount()
            stranger.lockers.awaitConnected()
            val sources = stranger.sourceClient()
            val profiles = stranger.profileClient()

            // The owner's own client reads the sealed source, which only its account key opens.
            val ownSource = owner.sourceClient().getLocker(accountRoom, profile.toSourceLockerId())
            assertNotNull(ownSource)
            assertTrue(ownSource.privateKey.isEmpty(), "plaintext profile key was stored")
            assertTrue(owner.account.unprotectSecret("profile/${profile.rawValue.toList()}", ownSource.encryptedPrivateKey).isNotEmpty())

            when (server.kind) {
                ServerKind.KOTLIN -> {
                    // Locked lockers are world-readable ciphertext: the account-room source carries only
                    // the sealed key, which a different account cannot open.
                    val source = sources.getLocker(accountRoom, profile.toSourceLockerId())
                    assertNotNull(source)
                    assertTrue(source.privateKey.isEmpty(), "plaintext profile key was readable")
                    assertTrue(source.encryptedPrivateKey.isNotEmpty())
                    assertFails { stranger.account.unprotectSecret("profile/${profile.rawValue.toList()}", source.encryptedPrivateKey) }
                }
                ServerKind.GO -> {
                    // The account room's keyspaces are owner-only: another account's reads are denied
                    // outright, and its whole-room snapshot and subscription never carry them.
                    for (read in listOf<suspend () -> Unit>(
                        { sources.getLocker(accountRoom, profile.toSourceLockerId()) },
                        { stranger.accountStateClient().getLocker(accountRoom, ACCOUNT_STATE_LOCKER) },
                    )) {
                        assertEquals(Codes.PERMISSION_DENIED, assertFailsWith<RpcResponseException> { read() }.code)
                    }
                    sources.subscribeToRoom(accountRoom)
                    assertEquals(emptyMap(), sources.getAllLockers(accountRoom))
                    assertEquals(emptyMap(), sources.watchAll(accountRoom).first())
                }
            }

            // Writes are rejected by the server, in both rooms.
            sources.subscribeToRoom(accountRoom)
            val accountWrite = assertFails { sources.updateLocker(accountRoom, profile.toSourceLockerId()) { it } }
            when (server.kind) {
                ServerKind.KOTLIN -> assertTrue(accountWrite is LockerWriteException && accountWrite.message!!.startsWith(LOCKED), accountWrite.message)
                // The write's read of the current locker is already denied.
                ServerKind.GO -> assertTrue(
                    (accountWrite is RpcResponseException && accountWrite.code == Codes.PERMISSION_DENIED) ||
                        (accountWrite is LockerWriteException && accountWrite.message!!.startsWith(LOCKED)),
                    accountWrite.toString(),
                )
            }

            // Profile disclosures stay readable by everyone, on both servers.
            profiles.subscribeToRoom(profile.toRoomId())
            assertEquals("Owner", profiles.getLocker(profile.toRoomId(), profile.toProfileLockerId())?.displayName())
            val profileWrite = assertFailsWith<LockerWriteException> {
                profiles.updateLocker(profile.toRoomId(), profile.toProfileLockerId()) { it }
            }
            assertTrue(profileWrite.message!!.startsWith(LOCKED), profileWrite.message)

            // The failed writes changed nothing for the owner.
            assertEquals("Owner", owner.profiles.getProfile(profile)?.displayName())
            assertEquals(listOf(profile), owner.profiles.getProfileList().first { it.isNotEmpty() })

            stranger.close()
            owner.close()
        }

    @Test(timeout = 60_000)
    fun `signing out stops the managers and a new account on the device sees nothing of the old one`() =
        runSocialServerTest { server ->
            val device = device(server.rpcClient)
            val accountA = device.createAccount()
            val profileA = device.profiles.createProfile("Account A")
            assertTrue(device.profiles.hasProfileCached())

            // The same account on another device keeps writing while this one signs out and switches.
            val other = device(server.rpcClient)
            other.account.restoreAccount(device.account.exportIdentity().privateKey)
            other.ready()
            other.profiles.names(listOf(profileA))

            device.account.signOut()
            device.account.lifecycle.first { it is Lifecycle.SignedOut }
            assertFails { device.account.exportIdentity() }
            assertNull(device.profiles.getProfile(profileA))
            assertNull(device.profiles.sign(profileA, 1L, byteArrayOf(1)))
            assertEquals(emptyList(), device.profiles.getProfileList().first())

            // Switch: a brand-new account on the same device and managers.
            val accountB = device.account.createAccount()
            assertFalse(accountA.contentEquals(accountB))
            val readyB = device.ready()
            assertContentEquals(accountB, readyB.accountId)
            assertTrue(device.profiles.isLoaded.first { it })
            assertEquals(emptyList(), device.profiles.getProfileList().first())
            assertNull(device.profiles.getProfile(profileA))
            assertFalse(device.profiles.hasProfileCached())
            assertNull(device.profiles.sign(profileA, 1L, byteArrayOf(1)))

            val profileB = device.profiles.createProfile("Account B")
            assertEquals(listOf(profileB), device.profiles.getProfileList().first { it.isNotEmpty() })
            assertNull(device.profiles.getProfile(profileA))

            // Account A is untouched on the server and still live on its other device.
            other.profiles.updateProfile(profileA) { replaceDisclosure { displayName { value = "A Renamed" } } }
            assertEquals(listOf("A Renamed"), other.profiles.names(listOf(profileA)))

            // The old account's managers are gone: A's rename never reaches this device's managers.
            withContext(Dispatchers.Default) { delay(500) }
            assertNull(device.profiles.getProfile(profileA))
            assertEquals(listOf(profileB), device.profiles.getProfileList().first())

            // Stopping the managers ends observation of the new account too.
            device.profiles.stop()
            device.account.stop()
            val before = device.profiles.getProfile(profileB)?.displayName()
            device.lockers.closeAndJoin()
            assertEquals(before, device.profiles.getProfile(profileB)?.displayName())

            other.close()
        }

    @Test(timeout = 90_000)
    fun `state survives a server restart over the same SQLite file and clients reconnect`() =
        runSocialServerTest { server ->
            // Only meaningful where the server can be restarted over durable storage (Go + SQLite).
            org.junit.Assume.assumeTrue("needs a restartable server", server.canRestart)

            val first = device(server.rpcClient)
            first.createAccount()
            val profile = first.profiles.createProfile("Before Restart")
            val second = device(server.rpcClient)
            second.account.restoreAccount(first.account.exportIdentity().privateKey)
            second.ready()
            assertEquals(listOf("Before Restart"), second.profiles.names(listOf(profile)))

            server.restart()

            // Connected clients reconnect on their own: a write after the restart reaches the other device.
            first.profiles.updateProfile(profile) { replaceDisclosure { displayName { value = "After Restart" } } }
            second.profiles.watchProfile(profile).first { it?.displayName() == "After Restart" }

            // A brand-new device restores the account and finds the pre-restart data.
            val third = device(server.rpcClient)
            third.account.restoreAccount(first.account.exportIdentity().privateKey)
            third.ready()
            assertEquals(listOf("After Restart"), third.profiles.names(listOf(profile)))
            assertEquals(listOf(profile), third.profiles.getProfileList().first { it.isNotEmpty() })

            third.close()
            second.close()
            first.close()
        }

    private companion object {
        /** The server's lock rejection, identical on the Kotlin and Go servers. */
        const val LOCKED = "locker is locked; a signing key is required"

        /** The account room's AccountState locker (account/domain `AccountKeyspaces`). */
        val ACCOUNT_STATE = LockerKeyspace { value = 1L }
        val ACCOUNT_STATE_LOCKER = LockerId(ByteArray(32), ACCOUNT_STATE)

        suspend fun assertFails(block: suspend () -> Unit): Exception {
            val failure = try { block(); null } catch (e: Exception) { e }
            assertNotNull(failure, "expected the call to fail")
            return failure
        }
    }
}

private fun rawBytes(bytes: ByteArray): ByteArray = bytes

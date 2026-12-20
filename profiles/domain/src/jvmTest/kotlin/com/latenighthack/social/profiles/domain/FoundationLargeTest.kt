package com.latenighthack.social.profiles.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.ktstore.TransactionMode
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockerWriteException
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.connector.LockersClientClearedException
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
import com.latenighthack.ktbuf.net.RpcMethodSpecifier
import com.latenighthack.ktbuf.net.RpcResponse
import com.latenighthack.ktbuf.net.RpcServerStream
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import java.util.Collections
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertIs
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

    /**
     * One client process: account + profile managers over a lockers client. Like a host, it opens
     * one database for the process and builds each client (one per account) over it.
     */
    private class Device(rpc: RpcClient, val persistence: Persistence = Persistence(), signOutWaitMillis: Long = 10_000) {
        val account = AccountManagerImpl(KeyValueStore(persistence.accountKeys), signOutWaitMillis = signOutWaitMillis)
        val profiles = MyProfilesManagerImpl(account)
        private val keys = AccountKeySource(account)
        private val profileKeys = ProfileKeySource(profiles, keys)
        private val rpcClient = rpc
        val database = Database(
            ConnectorStorage.configuration(persistence.cacheName, ProfilesStorage.definitions),
            persistence.cache,
        )
        lateinit var lockers: LockersClient

        suspend fun open(): Device {
            lockers = LockersClient.create(
                rpcClient = rpcClient,
                database = database,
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

        /** The host's sign-out: the account stops the managers, clears the client and revokes its key. */
        suspend fun signOut(discardPendingChanges: Boolean = false): AccountManager.SignOutResult =
            withContext(Dispatchers.Default) { account.signOut(listOf(profiles), discardPendingChanges) }

        /** Rows the connector holds in this device's database, across all of its stores. */
        suspend fun connectorRows(): Int {
            val stores = ConnectorStorage.definitions.map { it.storeName }.toSet()
            return database.transaction(stores, TransactionMode.READ_ONLY) { stores.sumOf { getAll(it).size } }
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

        /** Rewrites [profile]'s locker unchanged, directly on the client rather than through a manager. */
        suspend fun pendingProfileWrite(profile: ProfileId) =
            lockers.typed(ProfileKeyspaces.PROFILE, ::rawBytes, ::rawBytes)
                .updateLocker(profile.toRoomId(), profile.toProfileLockerId()) { it }
    }

    private suspend fun device(rpc: RpcClient, persistence: Persistence = Persistence(), signOutWaitMillis: Long = 10_000) =
        Device(rpc, persistence, signOutWaitMillis).open()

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
    fun `profiles are loaded only once the server's profiles are listed`() =
        runSocialServerTest { server ->
            withContext(Dispatchers.Default) {
                val first = device(server.rpcClient)
                first.createAccount()
                val profile = first.profiles.createProfile("Alice")
                val identity = first.account.exportIdentity().privateKey

                // Each device starts with an empty cache and records, each time isLoaded turns true,
                // the profile list read at that moment. One restores the account; the other already
                // holds its key, so the account is Ready before the session opens. Their first second
                // of room snapshots fails, as when a session is replaced mid-hydration: the cache
                // then stays empty until a retry succeeds.
                val restoredNetwork = FlakySnapshots(server.rpcClient)
                val restartedNetwork = FlakySnapshots(server.rpcClient)
                val restored = Device(restoredNetwork)
                val restarted = Device(restartedNetwork, Persistence(accountKeys = first.persistence.accountKeys))
                for ((device, network) in listOf(restored to restoredNetwork, restarted to restartedNetwork)) {
                    val seen = Collections.synchronizedList(mutableListOf<Pair<Boolean, List<ProfileId>>>())
                    val combined = Collections.synchronizedList(mutableListOf<List<ProfileId>?>())
                    val watcher = launch(Dispatchers.Unconfined) {
                        device.profiles.isLoaded.collect { loaded -> seen += loaded to device.profiles.getProfileList().first() }
                    }
                    val combinedWatcher = launch(Dispatchers.Unconfined) {
                        device.profiles.watchLoadedProfiles().collect { combined += it }
                    }
                    device.open()
                    if (device === restored) device.account.restoreAccount(identity)
                    device.ready()
                    delay(1_000)
                    network.failing = false
                    withTimeout(30_000) { while (synchronized(seen) { seen.none { it.first } }) delay(10) }
                    watcher.cancelAndJoin()

                    val loaded = synchronized(seen) { seen.filter { it.first } }
                    assertTrue(loaded.all { it.second == listOf(profile) }, "isLoaded turned true before the profile was listed: $seen")
                    assertEquals(listOf(profile), device.profiles.getProfileList().first())

                    // Stopping resets it.
                    device.profiles.stop()
                    assertFalse(device.profiles.isLoaded.value)

                    // The combined view is null until loaded, then only ever the complete list, and
                    // goes back to null on stop: it never pairs "loaded" with a stale or empty list.
                    withTimeout(5_000) { while (synchronized(combined) { combined.lastOrNull() } != null) delay(10) }
                    combinedWatcher.cancelAndJoin()
                    val values = synchronized(combined) { combined.toList() }
                    assertTrue(values.filterNotNull().isNotEmpty(), "watchLoadedProfiles never loaded: $values")
                    assertTrue(values.filterNotNull().all { it == listOf(profile) }, "watchLoadedProfiles emitted a stale list: $values")
                    device.close()
                }
                first.close()
            }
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

            // The client's database holds account A's cached lockers until sign-out clears them.
            assertTrue(device.connectorRows() > 0)
            val clientA = device.lockers
            assertTrue(device.signOut().serverSessionDestroyed)
            device.account.lifecycle.first { it is Lifecycle.SignedOut }
            assertFails { device.account.exportIdentity() }
            assertNull(device.profiles.getProfile(profileA))
            assertNull(device.profiles.sign(profileA, 1L, byteArrayOf(1)))
            assertEquals(emptyList(), device.profiles.getProfileList().first())
            assertEquals(0, device.connectorRows(), "account A's cached lockers are gone from the database")
            assertFailsWith<LockersClientClearedException> { clientA.getAllKnownLockers() }

            // Switch: a brand-new account on the same device, managers and database, with a new client.
            device.open()
            assertEquals(emptyList(), device.lockers.getAllKnownLockers())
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

    @Test(timeout = 60_000)
    fun `signing out offline with a pending change fails and keeps the account`() =
        runSocialServerTest { server ->
            val network = NetworkSwitch(server.rpcClient)
            val device = device(network, signOutWaitMillis = 1_000)
            val accountId = device.createAccount()
            val profile = device.profiles.createProfile("Before")
            val rows = device.connectorRows()

            network.goOffline()
            realTime { device.lockers.isConnected.first { !it } }
            // A write outside the managers: stopping them for sign-out does not cancel it.
            val write = async(Dispatchers.Default) { device.pendingProfileWrite(profile) }
            realTime { device.lockers.pendingWrites.first { !it.isSettled } }

            val refused = assertFailsWith<AccountManager.PendingChangesException> { device.signOut() }
            assertTrue(refused.offline)
            assertEquals(1, refused.inFlightWrites)

            // Nothing was cleared: the account, its cache and the pending write remain, and the
            // managers run again.
            assertContentEquals(accountId, device.account.exportIdentity().accountId)
            assertIs<Lifecycle.Ready>(device.account.lifecycle.value)
            assertTrue(device.connectorRows() >= rows)
            assertFalse(write.isCompleted)

            // Back online, the write lands and the managers still observe the account.
            network.goOnline()
            realTime { write.await() }
            device.profiles.updateProfile(profile) { replaceDisclosure { displayName { value = "Online Edit" } } }
            realTime { device.profiles.watchProfile(profile).first { it?.displayName() == "Online Edit" } }
            realTime { device.lockers.awaitConnected() }
            assertTrue(device.signOut().serverSessionDestroyed)
            assertEquals(0, device.connectorRows())
        }

    @Test(timeout = 60_000)
    fun `signing out offline with nothing pending revokes the session on the device only`() =
        runSocialServerTest { server ->
            val network = NetworkSwitch(server.rpcClient)
            val device = device(network, signOutWaitMillis = 1_000)
            device.createAccount()
            device.profiles.createProfile("Sent")

            network.goOffline()
            realTime { device.lockers.isConnected.first { !it } }
            assertTrue(device.lockers.pendingWrites.value.isSettled)

            assertFalse(device.signOut().serverSessionDestroyed)
            device.account.lifecycle.first { it is Lifecycle.SignedOut }
            assertFails { device.account.exportIdentity() }
            assertEquals(0, device.connectorRows())

            network.goOnline()
            device.open()
            device.createAccount()
            assertEquals(emptyList(), device.profiles.getProfileList().first())
            device.close()
        }

    @Test(timeout = 60_000)
    fun `signing out offline can discard the pending change when the user chooses to`() =
        runSocialServerTest { server ->
            val network = NetworkSwitch(server.rpcClient)
            val device = device(network, signOutWaitMillis = 1_000)
            device.createAccount()
            val profile = device.profiles.createProfile("Before")

            // Another device of the same account shows what reached the server.
            val other = device(server.rpcClient)
            other.account.restoreAccount(device.account.exportIdentity().privateKey)
            other.ready()
            assertEquals(listOf("Before"), other.profiles.names(listOf(profile)))

            network.goOffline()
            realTime { device.lockers.isConnected.first { !it } }
            val write = async(Dispatchers.Default) { runCatching { device.pendingProfileWrite(profile) } }
            realTime { device.lockers.pendingWrites.first { !it.isSettled } }
            assertFailsWith<AccountManager.PendingChangesException> { device.signOut() }

            // Offline, the server session cannot be destroyed: it is revoked here only.
            assertFalse(device.signOut(discardPendingChanges = true).serverSessionDestroyed)
            assertTrue(realTime { write.await() }.isFailure)
            device.account.lifecycle.first { it is Lifecycle.SignedOut }
            assertFails { device.account.exportIdentity() }
            assertEquals(0, device.connectorRows())

            // The discarded write never reaches the server, even once the network is back.
            network.goOnline()
            withContext(Dispatchers.Default) { delay(500) }
            assertEquals("Before", other.profiles.getProfile(profile)?.displayName())

            // The device goes on with a new client for the next account.
            device.open()
            device.createAccount()
            assertEquals(emptyList(), device.profiles.getProfileList().first())
            other.close()
            device.close()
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

    /**
     * The device's network. Offline, the session stream drops and requests wait for the network to
     * return, as a write does that is in flight when the device loses connectivity.
     */
    private class NetworkSwitch(private val delegate: RpcClient) : RpcClient {
        private val online = MutableStateFlow(true)

        fun goOffline() { online.value = false }
        fun goOnline() { online.value = true }

        override suspend fun unaryCall(method: RpcMethodSpecifier, headers: Map<String, String>, request: ByteArray): RpcResponse {
            if (!online.value) online.first { it }
            return delegate.unaryCall(method, headers, request)
        }

        override suspend fun serverStreamingCall(
            method: RpcMethodSpecifier,
            block: suspend RpcServerStream.() -> Unit,
            readyCallback: () -> Unit,
        ) {
            if (!online.value) throw unavailable()
            coroutineScope {
                val cut = launch { online.first { !it }; throw unavailable() }
                try { delegate.serverStreamingCall(method, block, readyCallback) } finally { cut.cancel() }
            }
        }

        private fun unavailable() = RpcResponseException(path = "test", verb = "POST", code = Codes.UNAVAILABLE, errorMessage = "offline")
    }

    /** Fails every room snapshot read with UNAVAILABLE while [failing]. */
    private class FlakySnapshots(private val delegate: RpcClient) : RpcClient {
        @Volatile var failing = true

        override suspend fun unaryCall(method: RpcMethodSpecifier, headers: Map<String, String>, request: ByteArray): RpcResponse {
            if (failing && method.methodName in setOf("SubscribeAndSnapshot", "GetAllLockers")) {
                throw RpcResponseException(path = "test", verb = "POST", code = Codes.UNAVAILABLE, errorMessage = "snapshot unavailable")
            }
            return delegate.unaryCall(method, headers, request)
        }

        override suspend fun serverStreamingCall(
            method: RpcMethodSpecifier,
            block: suspend RpcServerStream.() -> Unit,
            readyCallback: () -> Unit,
        ) = delegate.serverStreamingCall(method, block, readyCallback)
    }

    private companion object {
        /** Waits on real servers need wall-clock time, not runTest's virtual time. */
        suspend fun <T> realTime(block: suspend () -> T): T = withContext(Dispatchers.Default) { withTimeout(15_000) { block() } }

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

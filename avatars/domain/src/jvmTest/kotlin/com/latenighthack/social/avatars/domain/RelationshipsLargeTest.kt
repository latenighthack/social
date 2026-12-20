package com.latenighthack.social.avatars.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.ktcrypto.AES
import com.latenighthack.ktcrypto.AESSymmetricKey
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.decodeKey
import com.latenighthack.ktcrypto.generate
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.ktstore.createDatabase
import com.latenighthack.lockers.common.RoomKeying
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.LockerKeyspace
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockerWriteException
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountKeySource
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.domain.AccountManagerImpl
import com.latenighthack.social.common.domain.sign
import com.latenighthack.social.contacts.domain.Contact
import com.latenighthack.social.contacts.domain.ContactsManagerImpl
import com.latenighthack.social.largetest.ContentAdapter
import com.latenighthack.social.largetest.ServerKind
import com.latenighthack.social.largetest.SocialTestServer
import com.latenighthack.social.largetest.runContentServerTest
import com.latenighthack.social.largetest.runSocialServerTest
import com.latenighthack.social.profiles.domain.MyProfilesManagerImpl
import com.latenighthack.social.profiles.domain.ProfileKeySource
import com.latenighthack.social.profiles.domain.ProfilesManagerImpl
import com.latenighthack.social.profiles.domain.ProfilesStorage
import com.latenighthack.social.profiles.domain.displayName
import com.latenighthack.social.profiles.domain.replaceDisclosure
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.profiles.v1.toByteArray
import com.latenighthack.social.remotecontent.domain.RemoteContentClientImpl
import com.latenighthack.social.remotecontent.domain.RemoteContentStorage
import com.latenighthack.social.remotecontent.domain.RemoteContentUploaderImpl
import com.latenighthack.social.rooms.domain.JoinClientImpl
import com.latenighthack.social.rooms.domain.RoomsKeySource
import com.latenighthack.social.rooms.domain.RoomsManagerImpl
import com.latenighthack.social.rooms.domain.RoomsStorage
import com.latenighthack.social.rooms.domain.name
import com.latenighthack.social.rooms.domain.replaceDisclosure as replaceRoomDisclosure
import io.ktor.client.HttpClient
import io.ktor.client.engine.cio.CIO
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import java.io.File
import java.util.Collections
import kotlin.random.Random
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue
import kotlin.time.Duration.Companion.seconds
import kotlin.time.TimeSource

/**
 * S4 "Relationships" large tests: the KMP client's account, profiles, contacts, rooms and avatars
 * managers against a real server. Photo tests need RemoteAssets, so they run only on socialtestd
 * (`jvmGoTest`, `jvmGoSqliteTest`); the others run on the Kotlin server too, where the account room
 * has no owner-only policy and that part is skipped.
 *
 * Model under test (see docs/go/relationships.md): contacts are private friend/block records in the
 * owner's account room; profile disclosures, including the avatar's content keys, are public to
 * anyone holding the profile id; activities are rooms whose membership is independent of contacts.
 */
class RelationshipsLargeTest {

    /** What a device keeps across a process restart: keys, connector state and its SQLite file. */
    private class Persistence(val accountKeys: InMemoryKeyValueStoreDelegate = InMemoryKeyValueStoreDelegate()) {
        val connectorState = InMemoryKeyValueStoreDelegate()
        val name = "relationships-${Random.nextLong()}"
        val file: File = File.createTempFile("relationships", ".db").also { it.delete(); it.deleteOnExit() }
    }

    /** One client process with every relationship manager wired as an app would wire them. */
    private class Device(rpc: RpcClient, val persistence: Persistence = Persistence()) {
        val http = HttpClient(CIO)
        val content = RemoteContentClientImpl(rpc, http)
        val account = AccountManagerImpl(KeyValueStore(persistence.accountKeys))
        val myProfiles = MyProfilesManagerImpl(account)
        private val keys = AccountKeySource(account)
        private val profileKeys = ProfileKeySource(myProfiles, keys)
        private val database: Database = createDatabase(
            ConnectorStorage.configuration(
                persistence.name,
                ProfilesStorage.definitions + RemoteContentStorage.definitions + AvatarsStorage.definitions + RoomsStorage.definitions,
            ),
            persistence.file.absolutePath,
        )
        val uploader = RemoteContentUploaderImpl(content, database, retryIntervalMillis = 200)
        val profiles = ProfilesManagerImpl(database)
        val avatars = AvatarsManagerImpl(myProfiles, content, uploader, database)
        val contacts = ContactsManagerImpl(account)
        val rooms = RoomsManagerImpl(account, myProfiles, JoinClientImpl(rpc), database)
        private val rpcClient = rpc
        lateinit var lockers: LockersClient

        suspend fun open(): Device {
            uploader.prepare(); profiles.prepare(); avatars.prepare(); rooms.prepare()
            lockers = LockersClient.create(
                rpcClient = rpcClient,
                database = database,
                keyValueStore = KeyValueStore(persistence.connectorState),
                keySource = keys,
                appVersion = Version(0, 0, 1),
                lockKeySource = RoomsKeySource(rooms, profileKeys),
                readAuthority = profileKeys,
            )
            account.start(lockers); myProfiles.start(lockers); profiles.start(lockers)
            contacts.start(lockers); rooms.start(lockers)
            uploader.start(); avatars.start(lockers)
            return this
        }

        suspend fun ready() = account.lifecycle.first { it is Lifecycle.Ready } as Lifecycle.Ready

        /** Stops everything, as on process exit; [persistence] survives. */
        suspend fun close() {
            avatars.stopAndJoin(); uploader.stopAndJoin(); rooms.stopAndJoin(); contacts.stopAndJoin(); profiles.stopAndJoin()
            myProfiles.stop(); account.stop()
            lockers.closeAndJoin()
            database.close()
            http.close()
        }

        fun raw(keyspace: Long) = lockers.typed(LockerKeyspace { value = keyspace }, ::rawBytes, ::rawBytes)
        fun profileClient() = lockers.typed(PROFILE, Profile::toByteArray, Profile.Companion::fromByteArray)
    }

    private suspend fun device(rpc: RpcClient, persistence: Persistence = Persistence()) = Device(rpc, persistence).open()

    private suspend fun account(rpc: RpcClient, name: String): Pair<Device, ProfileId> {
        val device = device(rpc)
        device.account.createAccount()
        device.ready()
        return device to device.myProfiles.createProfile(name)
    }

    /** A second device of [first]'s account, restored from its exported identity. */
    private suspend fun secondDevice(rpc: RpcClient, first: Device): Device {
        val second = device(rpc)
        second.account.restoreAccount(first.account.exportIdentity().privateKey)
        second.ready()
        return second
    }

    /** Runs a non-content test on real time, on whichever server is selected. */
    @Suppress("InjectDispatcher") // real time, as runContentServerTest uses for content tests
    private fun relationshipsTest(block: suspend CoroutineScope.(SocialTestServer) -> Unit) =
        runSocialServerTest { server -> withContext(Dispatchers.Default) { block(server) } }

    private fun Profile.encryptedAvatar(): Profile.DisclosurePayload.Avatar? = disclosures.firstNotNullOfOrNull {
        (Profile.DisclosurePayload.fromByteArray(it.content).content as? Profile.DisclosurePayload.OneOfContent.avatar)?.value
    }

    private suspend fun Device.awaitAvatar(profileId: ProfileId, revision: Long): Profile =
        withTimeout(30_000) { profiles.watchProfile(profileId).first { it?.encryptedAvatar()?.revision == revision }!! }

    private fun variants(seed: Int): Pair<List<AvatarsManager.Variant>, Map<String, ByteArray>> {
        val (jpeg, strippedJpeg) = TestImages.jpeg(seed)
        val (png, strippedPng) = TestImages.png(seed)
        return listOf(AvatarsManager.Variant("original", "image/jpeg", jpeg), AvatarsManager.Variant("thumb", "image/png", png)) to
            mapOf("original" to strippedJpeg, "thumb" to strippedPng)
    }

    private suspend fun assertDecrypts(device: Device, profile: Profile, expected: Map<String, ByteArray>) {
        for ((variant, bytes) in expected) assertContentEquals(bytes, device.avatars.load(profile, variant), "variant $variant")
    }

    private fun List<Contact>.of(profileId: ProfileId): Contact? = firstOrNull { it.profileId == profileId }

    @Test(timeout = 180_000)
    fun `a replaced photo reaches an online contact live and an offline contact on reconnect`() =
        runContentServerTest(ContentAdapter.FILESYSTEM) { server, _ ->
            val (alice, profile) = account(server.rpcClient, "Alice")
            val (bob, bobProfile) = account(server.rpcClient, "Bob")
            val (carol, carolProfile) = account(server.rpcClient, "Carol")
            alice.contacts.add(bobProfile)
            alice.contacts.add(carolProfile)

            val (first, firstStripped) = variants(seed = 1)
            alice.avatars.setAvatar(profile, first)
            for (contact in listOf(bob, carol)) {
                contact.profiles.observe(profile)
                assertDecrypts(contact, contact.awaitAvatar(profile, 1L), firstStripped)
            }

            // Carol goes offline; her process state survives.
            val carolState = carol.persistence
            carol.close()

            // Alice replaces the photo. Bob is connected and does nothing: the new revision arrives
            // on his existing subscription.
            val (second, secondStripped) = variants(seed = 2)
            assertEquals(2L, alice.avatars.setAvatar(profile, second))
            withTimeout(30_000) { alice.myProfiles.watchProfile(profile).first { it?.encryptedAvatar()?.revision == 2L } }
            val published = TimeSource.Monotonic.markNow()
            val live = bob.awaitAvatar(profile, 2L)
            assertTrue(published.elapsedNow() < 5.seconds, "the live update took ${published.elapsedNow()}")
            assertDecrypts(bob, live, secondStripped)

            // Carol reconnects with her cache and catches up on the subscription her profiles
            // manager restores at start, without observing Alice again.
            val reconnected = device(server.rpcClient, carolState)
            reconnected.ready()
            assertDecrypts(reconnected, reconnected.awaitAvatar(profile, 2L), secondStripped)

            listOf(reconnected, bob, alice).forEach { it.close() }
        }

    @Test(timeout = 120_000)
    fun `only the owner can read or watch the account room's private keyspaces`() = relationshipsTest { server ->
        val (alice, aliceProfile) = account(server.rpcClient, "Alice")
        val aliceRoom = alice.ready().privateRoom
        val (stranger, strangerProfile) = account(server.rpcClient, "Mallory")
        alice.contacts.add(strangerProfile)
        alice.rooms.createGroup("Private plans")
        val aliceSecond = secondDevice(server.rpcClient, alice)
        aliceSecond.contacts.watchContacts().first { it.of(strangerProfile) != null }

        // The stranger watches Alice's whole account room before anything else changes.
        val watches = PRIVATE_KEYSPACES.associateWith { stranger.raw(it) }
        watches.values.first().subscribeToRoom(aliceRoom)

        // The owner's other device sees a later change live.
        val friend = ProfileId { rawValue = Random.nextBytes(33) }
        alice.contacts.add(friend)
        alice.contacts.block(strangerProfile)
        aliceSecond.contacts.watchContacts().first { it.of(friend) != null && it.of(strangerProfile)?.blockedAtMillis != null }

        when (server.kind) {
            ServerKind.GO -> {
                // Direct reads of a private keyspace are denied outright, with no hint of whether
                // anything exists (the contacts locker exists, the random one does not). Whole-room
                // snapshots and live delivery, which is all the connector's watches use, leave those
                // keyspaces out.
                for ((keyspace, client) in watches) {
                    for (id in listOf(strangerProfile.rawValue, Random.nextBytes(33))) {
                        val denied = assertFailsWith<RpcResponseException> { client.getLocker(aliceRoom, LockerId(id, LockerKeyspace { value = keyspace })) }
                        assertEquals(Codes.PERMISSION_DENIED, denied.code, "keyspace $keyspace")
                    }
                }
                delay(1_000)
                for ((keyspace, client) in watches) {
                    assertEquals(emptyMap(), client.getAllLockers(aliceRoom), "keyspace $keyspace leaked to a snapshot")
                    assertEquals(emptyMap(), client.watchAll(aliceRoom).first(), "keyspace $keyspace leaked to a watch")
                }
                // The owner's own client reads the same keyspaces.
                for (keyspace in PRIVATE_KEYSPACES) assertTrue(alice.raw(keyspace).getAllLockers(aliceRoom).isNotEmpty(), "keyspace $keyspace")
            }
            // The Kotlin server has no access policy: account-room lockers are world-readable there.
            ServerKind.KOTLIN -> assertTrue(stranger.raw(CONTACTS).getAllLockers(aliceRoom).isNotEmpty())
        }

        // Alice's open profile room stays watchable by anyone.
        stranger.profiles.observe(aliceProfile)
        assertEquals("Alice", withTimeout(30_000) { stranger.profiles.watchProfile(aliceProfile).first { it != null } }?.displayName())

        listOf(aliceSecond, stranger, alice).forEach { it.close() }
    }

    @Test(timeout = 120_000)
    fun `activity membership is independent of contacts`() = relationshipsTest { server ->
        val (alice, aliceProfile) = account(server.rpcClient, "Alice")
        val (bob, bobProfile) = account(server.rpcClient, "Bob")
        val (carol, carolProfile) = account(server.rpcClient, "Carol")

        // Bob is Alice's friend; Carol is not a contact at all.
        alice.contacts.add(bobProfile)
        val activity = alice.rooms.createGroup("Board games")
        alice.rooms.inviteToRoom(activity, carolProfile)
        withTimeout(30_000) { carol.rooms.watchRooms().first { activity in it } }
        assertEquals(setOf(aliceProfile, carolProfile), withTimeout(30_000) { alice.rooms.watchMembers(activity).first { it.size == 2 } }.toSet())

        // Being a contact grants no membership, and joining created no contact on either side.
        delay(500)
        assertFalse(activity in bob.rooms.watchRooms().first())
        assertNull(alice.contacts.watchContacts().first { it.of(bobProfile) != null }.of(carolProfile))
        assertEquals(emptyList(), carol.contacts.watchContacts().first())

        // Contact changes leave membership alone: Alice unfriends Bob and blocks Carol, and Carol is
        // still a member who can write the activity.
        alice.contacts.unfriend(bobProfile)
        alice.contacts.block(carolProfile)
        alice.contacts.watchContacts().first { it.of(bobProfile) == null && it.of(carolProfile)?.blockedAtMillis != null }
        assertTrue(activity in carol.rooms.watchRooms().first())
        carol.rooms.updateInfo(activity) { replaceRoomDisclosure { name { value = "Board games (Carol)" } } }
        withTimeout(30_000) { alice.rooms.watchInfo(activity).first { it?.name() == "Board games (Carol)" } }
        assertEquals(setOf(aliceProfile, carolProfile), alice.rooms.watchMembers(activity).first().toSet())

        // Leaving the activity leaves the contact list alone.
        carol.rooms.leave(activity)
        withTimeout(30_000) { alice.rooms.watchMembers(activity).first { it == listOf(aliceProfile) } }
        assertNotNull(alice.contacts.watchContacts().first().of(carolProfile)?.blockedAtMillis)

        listOf(carol, bob, alice).forEach { it.close() }
    }

    @Test(timeout = 120_000)
    fun `a block is private, survives a restart and reaches the owner's other device`() = relationshipsTest { server ->
        val persistence = Persistence()
        val alice = device(server.rpcClient, persistence)
        alice.account.createAccount()
        val aliceRoom = alice.ready().privateRoom
        val aliceProfile = alice.myProfiles.createProfile("Alice")
        val (bob, bobProfile) = account(server.rpcClient, "Bob")
        bob.profiles.observe(aliceProfile)
        alice.contacts.add(bobProfile)
        alice.contacts.block(bobProfile)
        val blocked = alice.contacts.watchContacts().first { it.of(bobProfile)?.blockedAtMillis != null }.of(bobProfile)!!
        assertNotNull(blocked.friendedAtMillis, "blocking cleared the friend mark")

        // The block reaches a newly restored device and survives a process restart.
        val second = secondDevice(server.rpcClient, alice)
        assertEquals(blocked, second.contacts.watchContacts().first { it.of(bobProfile) != null }.of(bobProfile))
        alice.close()
        val restarted = device(server.rpcClient, persistence)
        restarted.ready()
        assertEquals(blocked, restarted.contacts.watchContacts().first { it.of(bobProfile) != null }.of(bobProfile))

        // The blocked profile cannot learn about the block on Go: the record is owner-only.
        if (server.kind == ServerKind.GO) {
            assertEquals(
                Codes.PERMISSION_DENIED,
                assertFailsWith<RpcResponseException> {
                    bob.raw(CONTACTS).getLocker(aliceRoom, LockerId(bobProfile.rawValue, LockerKeyspace { value = CONTACTS }))
                }.code,
            )
        }

        // Unblocking on the restarted device clears it everywhere; the friend mark stays.
        restarted.contacts.unblock(bobProfile)
        val unblocked = second.contacts.watchContacts().first { it.of(bobProfile)?.blockedAtMillis == null }.of(bobProfile)
        assertNotNull(unblocked?.friendedAtMillis)

        // Known gap, documented in docs/go/relationships.md: a block is client-only. Profile
        // disclosures are public (keyspace 3), so a blocked profile still reads later disclosures.
        restarted.contacts.block(bobProfile)
        restarted.myProfiles.updateProfile(aliceProfile) { replaceDisclosure { displayName { value = "Alice After Block" } } }
        withTimeout(30_000) { bob.profiles.watchProfile(aliceProfile).first { it?.displayName() == "Alice After Block" } }

        listOf(second, restarted, bob).forEach { it.close() }
    }

    @Test(timeout = 120_000)
    fun `an empty contact list is only reported once the server has been read`() = relationshipsTest { server ->
        val (alice, _) = account(server.rpcClient, "Alice")
        val (bob, bobProfile) = account(server.rpcClient, "Bob")
        alice.contacts.add(bobProfile)

        // A new device of Alice starts with an empty cache and watches contacts from the start,
        // recording whether each emission arrived while the contacts were known to be loaded.
        val second = device(server.rpcClient)
        assertFalse(second.contacts.isLoaded.value)
        val emissions = Collections.synchronizedList(mutableListOf<Pair<Boolean, List<Contact>>>())
        val watcher = launch { second.contacts.watchContacts().collect { emissions += second.contacts.isLoaded.value to it } }
        second.account.restoreAccount(alice.account.exportIdentity().privateKey)
        second.ready()

        // Once loaded, the contact is there with no further waiting.
        withTimeout(30_000) { second.contacts.isLoaded.first { it } }
        assertNotNull(withTimeout(10_000) { second.contacts.watchContacts().first() }.of(bobProfile))
        assertTrue(second.contacts.isLoaded.value)

        // Another device unfriends Bob: the empty list now means "no contacts".
        alice.contacts.unfriend(bobProfile)
        withTimeout(30_000) { second.contacts.watchContacts().first { it.of(bobProfile) == null } }
        withTimeout(30_000) { while (emissions.none { (loaded, contacts) -> loaded && contacts.isEmpty() }) delay(50) }
        assertTrue(second.contacts.isLoaded.value)
        watcher.cancelAndJoin()

        val seen = synchronized(emissions) { emissions.toList() }
        // Every loaded emission before the unfriend carries Bob; none is a premature empty list.
        // (The emission that first carries Bob may predate the flag, so none is required to follow it.)
        val firstEmptyWhileLoaded = seen.indexOfFirst { (loaded, contacts) -> loaded && contacts.isEmpty() }
        assertTrue(
            seen.take(firstEmptyWhileLoaded).filter { it.first }.all { it.second.of(bobProfile) != null },
            "a loaded emission before the unfriend was missing Bob: $seen",
        )

        // Stopping resets it.
        second.contacts.stop()
        assertFalse(second.contacts.isLoaded.value)

        listOf(second, bob, alice).forEach { it.close() }
    }

    @Test(timeout = 120_000)
    fun `a contact change made right after a restart is not denied`() = relationshipsTest { server ->
        // Regression: a restarted account is Ready before its session opens, and a contact
        // mutation's read of the owner-only record used to go out unattested and be denied.
        val persistence = Persistence()
        var alice = device(server.rpcClient, persistence)
        alice.account.createAccount()
        alice.ready()
        val target = ProfileId { rawValue = Random.nextBytes(33) }
        alice.contacts.add(target)
        repeat(10) { i ->
            alice.close()
            alice = device(server.rpcClient, persistence)
            alice.ready()
            if (i % 2 == 0) alice.contacts.block(target) else alice.contacts.unblock(target)
        }
        assertNull(alice.contacts.watchContacts().first { it.of(target)?.blockedAtMillis == null }.of(target)?.blockedAtMillis)
        alice.close()
    }

    @Test(timeout = 180_000)
    fun `a replaced photo key is the only one that opens the new revision and a forged replacement is refused`() =
        runContentServerTest(ContentAdapter.FILESYSTEM) { server, _ ->
            val (alice, profile) = account(server.rpcClient, "Alice")
            val (bob, _) = account(server.rpcClient, "Bob")
            val (mallory, _) = account(server.rpcClient, "Mallory")
            bob.profiles.observe(profile)

            val (first, _) = variants(seed = 1)
            alice.avatars.setAvatar(profile, first)
            val before = bob.awaitAvatar(profile, 1L).encryptedAvatar()!!
            val (second, secondStripped) = variants(seed = 2)
            alice.avatars.setAvatar(profile, second)
            val replaced = bob.awaitAvatar(profile, 2L)
            val after = replaced.encryptedAvatar()!!

            // Every variant of the new revision has a fresh key; Bob verifies and decrypts it.
            for (variant in after.variants) {
                val old = before.variants.first { it.variant == variant.variant }
                assertFalse(old.contentKey.contentEquals(variant.contentKey), "variant ${variant.variant} reused its key")
            }
            assertDecrypts(bob, replaced, secondStripped)

            // The replaced key does not open the new ciphertext, and a disclosure that pairs the new
            // asset with the old keys is rejected.
            for (variant in after.variants) {
                val ciphertext = bob.content.download(bob.content.resolveAsset(after.assetId, variant.variant).url).bytes
                val old = before.variants.first { it.variant == variant.variant }
                assertFailsWith<Exception> { AES.GCM.decrypt(AESSymmetricKey.decodeKey(old.contentKey), ciphertext, ByteArray(0)) }
            }
            val stale = Profile { replaceDisclosure { avatar = after.copy(variants = before.variants) } }
            assertFailsWith<Exception> { mallory.avatars.load(stale, "original") }

            // An unapproved replacement fails closed: Mallory cannot write Alice's profile with a
            // disclosure signed by her own key, and Bob keeps Alice's signed revision.
            val forgedKey = Secp256r1KeyPair.generate()
            val forged = Profile {
                disclosures = listOf(
                    sign(forgedKey, PROFILE_DISCLOSURE_LABEL, Profile.DisclosurePayload(profileId = profile).toByteArray()),
                )
            }
            val profileRoom = RoomKeying.publicKeyed(profile.rawValue)
            val profiles = mallory.profileClient()
            profiles.subscribeToRoom(profileRoom)
            val write = assertFailsWith<LockerWriteException> {
                profiles.updateLocker(profileRoom, LockerId(profile.rawValue, PROFILE)) { forged }
            }
            assertTrue(write.message!!.startsWith(LOCKED), write.message)
            delay(500)
            assertEquals(2L, bob.profiles.getProfile(profile)?.encryptedAvatar()?.revision)

            listOf(mallory, bob, alice).forEach { it.close() }
        }

    private companion object {
        /** The account room's owner-only keyspaces on Go: account state, profile sources, rooms, contacts. */
        val PRIVATE_KEYSPACES = listOf(1L, 2L, 8L, 10L)
        const val CONTACTS = 10L
        val PROFILE = LockerKeyspace { value = 3L }
        const val PROFILE_DISCLOSURE_LABEL = 1L
        const val LOCKED = "locker is locked; a signing key is required"
    }
}

private fun rawBytes(bytes: ByteArray): ByteArray = bytes

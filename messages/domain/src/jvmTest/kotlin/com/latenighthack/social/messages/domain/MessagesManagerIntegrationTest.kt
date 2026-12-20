package com.latenighthack.social.messages.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.test.server.runTestWithServer
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.fromPrivateKey
import com.latenighthack.ktcrypto.generate
import com.latenighthack.lockers.common.RoomKeying
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.v1.LockerId
import com.latenighthack.lockers.common.v1.RoomId
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.LockKeySource
import com.latenighthack.lockers.connector.LockerWriteException
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.lockers.server.attachTestServices
import com.latenighthack.lockers.server.rpcClient
import com.latenighthack.social.account.domain.AccountKeySource
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.account.domain.AccountManagerImpl
import com.latenighthack.social.common.domain.Sealing
import com.latenighthack.social.common.domain.sign
import com.latenighthack.social.common.v1.SignedContent
import com.latenighthack.social.common.v1.fromByteArray
import com.latenighthack.social.common.v1.toByteArray
import com.latenighthack.social.messages.v1.Component
import com.latenighthack.social.messages.v1.Draft
import com.latenighthack.social.messages.v1.DraftAttachment
import com.latenighthack.social.messages.v1.MessageDeliveryStatus
import com.latenighthack.social.messages.v1.MessagePayload
import com.latenighthack.social.messages.v1.toByteArray
import com.latenighthack.social.profiles.domain.MyProfilesManagerImpl
import com.latenighthack.social.profiles.domain.ProfileKeySource
import com.latenighthack.social.rooms.domain.JoinClient
import com.latenighthack.social.rooms.domain.RoomsKeySource
import com.latenighthack.social.rooms.domain.RoomsManagerImpl
import com.latenighthack.social.rooms.v1.CreateInviteCodeRequest
import com.latenighthack.social.rooms.v1.CreateInviteCodeResponse
import com.latenighthack.social.rooms.v1.Invite
import com.latenighthack.social.rooms.v1.InviteCode
import com.latenighthack.social.rooms.v1.JoinRequest
import com.latenighthack.social.rooms.v1.JoinResponse
import com.latenighthack.social.rooms.v1.JoinResult
import com.latenighthack.social.rooms.v1.RevokeInviteCodeRequest
import com.latenighthack.social.rooms.v1.RevokeInviteCodeResponse
import com.latenighthack.social.rooms.v1.RoomKind
import com.latenighthack.social.rooms.v1.toByteArray
import io.ktor.server.application.Application
import kotlin.jvm.Volatile
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.async
import kotlinx.coroutines.launch
import kotlinx.coroutines.async
import kotlin.random.Random
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertTrue

class MessagesManagerIntegrationTest {

    private class Party(
        val account: AccountManagerImpl,
        val myProfiles: MyProfilesManagerImpl,
        val rooms: RoomsManagerImpl,
        val messages: MessagesManagerImpl,
        val drafts: DraftsManagerImpl,
        var lockers: LockersClient,
        private val connect: suspend () -> LockersClient,
    ) {
        /** The host's sign-out: clear this account's client, then start every manager on a new one. */
        suspend fun signOutAndReconnect() {
            account.signOut(listOf(myProfiles, rooms, messages, drafts))
            lockers = connect()
            listOf(account, myProfiles, rooms, messages, drafts).forEach { it.start(lockers) }
        }

        fun close() {
            drafts.stop()
            messages.stop()
            rooms.stop()
            myProfiles.stop()
            account.stop()
            lockers.close()
        }
    }

    private suspend fun newParty(
        rpcClient: RpcClient,
        accountStore: KeyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
        joinClient: JoinClient = sharedJoinClient,
        maxAttempts: Int = 8,
        backoffBaseMillis: Long = 1L,
        databaseDelegate: com.latenighthack.ktstore.LifecycleStoreDelegate = com.latenighthack.ktstore.InMemoryStoreDelegate(),
        messageRooms: (com.latenighthack.social.rooms.domain.RoomsManager) -> com.latenighthack.social.rooms.domain.RoomsManager = { it },
        messageProfiles: (com.latenighthack.social.profiles.domain.MyProfilesManager) -> com.latenighthack.social.profiles.domain.MyProfilesManager = { it },
        lockKeySourceFactory: (LockKeySource) -> LockKeySource = { it },
    ): Party {
        val account = AccountManagerImpl(accountStore)
        val accountKeySource = AccountKeySource(account)
        val myProfiles = MyProfilesManagerImpl(account)
        val profileKeySource = ProfileKeySource(myProfiles, accountKeySource)
        val database = com.latenighthack.ktstore.Database(com.latenighthack.social.messages.domain.MessagesStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", com.latenighthack.lockers.connector.ConnectorStorage.definitions + com.latenighthack.social.rooms.domain.RoomsStorage.definitions), databaseDelegate)
        val rooms = RoomsManagerImpl(account, myProfiles, joinClient, database)
        rooms.prepare()
        val roomsKeySource = RoomsKeySource(rooms, profileKeySource)
        // One delegate for the managers and the lockers client, as in production: every store is
        // prepared first, then LockersClient.create performs the single createStores() call.
        val messages = MessagesManagerImpl(
            messageRooms(rooms), messageProfiles(myProfiles), database,
            maxAttempts = maxAttempts, backoffBaseMillis = backoffBaseMillis, session = account,
        )
        val drafts = DraftsManagerImpl(database, session = account)
        messages.prepare()
        drafts.prepare()
        val connectorState = KeyValueStore(InMemoryKeyValueStoreDelegate())
        val connect = suspend {
            LockersClient.create(
                rpcClient = rpcClient,
                database = database,
                keyValueStore = connectorState,
                keySource = accountKeySource,
                appVersion = Version(0, 0, 1),
                lockKeySource = lockKeySourceFactory(roomsKeySource),
            )
        }
        val lockers = connect()
        account.start(lockers)
        myProfiles.start(lockers)
        rooms.start(lockers)
        messages.start(lockers)
        drafts.start(lockers)
        account.createAccount()
        account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
        return Party(account, myProfiles, rooms, messages, drafts, lockers, connect)
    }

    @Test(timeout = 30000)
    fun `sign out cancels a local enqueue waiting for its signature`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            kotlinx.coroutines.coroutineScope {
                val entered = kotlinx.coroutines.CompletableDeferred<Unit>()
                var cleaned = false
                val party = newParty(server.rpcClient, messageProfiles = { delegate ->
                    object : com.latenighthack.social.profiles.domain.MyProfilesManager by delegate {
                        override suspend fun sign(profileId: com.latenighthack.social.profiles.v1.ProfileId, label: Long, content: ByteArray): SignedContent? {
                            entered.complete(Unit)
                            try { kotlinx.coroutines.awaitCancellation() } finally { cleaned = true }
                        }
                    }
                })
                try {
                    party.myProfiles.createProfile("writer")
                    val room = party.rooms.createGroup("cancelled local enqueue")
                    val command = async { party.messages.send(room, Draft(text = "withdrawn")) }
                    entered.await()
                    party.account.signOut()
                    kotlinx.coroutines.withTimeout(5000) { command.join() }
                    kotlin.test.assertTrue(command.isCancelled)
                    kotlin.test.assertTrue(cleaned)
                } finally { party.close() }
            }
        }

    @Test(timeout = 30000)
    fun `offline room metadata cannot block durable message enqueue and stops with its owner`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val entered = kotlinx.coroutines.CompletableDeferred<Unit>()
            var cleaned = false
            val party = newParty(server.rpcClient, messageRooms = { delegate ->
                object : com.latenighthack.social.rooms.domain.RoomsManager by delegate {
                    override suspend fun markUpdated(roomId: RoomId) {
                        entered.complete(Unit)
                        try { kotlinx.coroutines.awaitCancellation() } finally { cleaned = true }
                    }
                }
            })
            try {
                party.myProfiles.createProfile("offline writer")
                val room = party.rooms.createGroup("offline bump")
                kotlinx.coroutines.withTimeout(5000) { party.messages.send(room, Draft(text = "queued locally")) }
                entered.await()
                kotlin.test.assertEquals(1, party.messages.watchMessages(room).first { it.isNotEmpty() }.size)
                party.messages.stopAndJoin()
                kotlin.test.assertTrue(cleaned)
            } finally { party.close() }
        }

    @Test(timeout = 30000)
    fun `sign out cancels an admitted join before its grant can install old membership`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            kotlinx.coroutines.withContext(kotlinx.coroutines.Dispatchers.Default) {
                val entered = kotlinx.coroutines.CompletableDeferred<Unit>()
                val release = kotlinx.coroutines.CompletableDeferred<Unit>()
                val gated = object : JoinClient by sharedJoinClient {
                    override suspend fun join(request: JoinRequest): JoinResponse {
                        val response = sharedJoinClient.join(request)
                        entered.complete(Unit)
                        release.await()
                        return response
                    }
                }
                val alice = newParty(server.rpcClient)
                val bob = newParty(server.rpcClient, joinClient = gated)
                try {
                    alice.myProfiles.createProfile("Alice")
                    bob.myProfiles.createProfile("Bob")
                    val room = alice.rooms.createGroup("admitted join")
                    val code = alice.rooms.createInviteCode(room)
                    val joining = async { bob.rooms.joinByCode(code) }
                    entered.await()
                    bob.account.signOut()
                    bob.account.createAccount()
                    assertFailsWith<kotlinx.coroutines.CancellationException> { joining.await() }
                    release.complete(Unit)
                    assertTrue(bob.rooms.watchRooms().first().isEmpty())
                } finally { release.complete(Unit); bob.close(); alice.close() }
            }
        }

    @Test(timeout = 30000)
    fun `sign out and immediate account creation hide prior drafts messages and signing keys`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            kotlinx.coroutines.withContext(kotlinx.coroutines.Dispatchers.Default) {
                val party = newParty(server.rpcClient)
                try {
                    val profile = party.myProfiles.createProfile("Alice")
                    val room = party.rooms.createGroup("private history")
                    party.drafts.setText(room, "private draft")
                    party.messages.stop()
                    party.messages.send(room, Draft { text = "private queued message" })
                    party.signOutAndReconnect()
                    party.account.createAccount()
                    // A new account is Ready once its private room is locked on the server.
                    party.account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
                    assertFailsWith<IllegalStateException> { party.rooms.createInviteCode(room) }
                    assertFailsWith<IllegalStateException> { party.rooms.deriveChildRoomId(room, "private", byteArrayOf(1)) }
                    party.messages.start(party.lockers)
                    assertTrue(party.messages.watchMessages(room).first().isEmpty())
                    kotlin.test.assertNull(party.drafts.watchDraft(room).first())
                    kotlin.test.assertNull(party.myProfiles.sign(profile, 3, byteArrayOf(1)))
                    val fresh = party.myProfiles.createProfile("Bob")
                    assertTrue(fresh != profile)
                    val freshRoom = party.rooms.createGroup("fresh account")
                    assertTrue(freshRoom != room)
                } finally { party.close() }
            }
        }

    @Test(timeout = 30000)
    fun `messages received while consumer is stopped must recover on restart`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            kotlinx.coroutines.withContext(kotlinx.coroutines.Dispatchers.Default) {
                val alice = newParty(server.rpcClient)
                val bob = newParty(server.rpcClient)
                try {
                    alice.myProfiles.createProfile("Alice")
                    bob.myProfiles.createProfile("Bob")
                    val roomId = alice.rooms.createGroup("review-durable")
                    bob.rooms.joinByCode(alice.rooms.createInviteCode(roomId))
                    alice.rooms.watchMembers(roomId).first { it.size == 2 }
                    bob.rooms.watchMembers(roomId).first { it.size == 2 }
                    // First confirm that this party and room can actually receive messages.
                    alice.messages.send(roomId, Draft { text = "before-stop" })
                    kotlinx.coroutines.withTimeout(5000) {
                        bob.messages.watchMessages(roomId).first { it.any { m -> m.payload.component?.text == "before-stop" } }
                    }
                    bob.messages.stop()
                    kotlinx.coroutines.delay(100)
                    alice.messages.send(roomId, Draft { text = "during-stop" })
                    kotlinx.coroutines.withTimeout(5000) {
                        alice.messages.watchMessages(roomId).first { it.any { m ->
                            m.payload.component?.text == "during-stop" && m.status == MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_SENT
                        } }
                    }
                    kotlinx.coroutines.delay(500)
                    bob.messages.start(bob.lockers)
                    val recovered = kotlinx.coroutines.withTimeoutOrNull(2000) {
                        bob.messages.watchMessages(roomId).first { it.any { m -> m.payload.component?.text == "during-stop" } }
                    }
                    assertTrue(recovered != null, "connector consumed and acknowledged the notification without a durable message consumer")
                } finally { bob.close(); alice.close() }
            }
        }

    @Test(timeout = 30000)
    fun `failed outbox persistence rolls back every optimistic echo`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val base = com.latenighthack.ktstore.InMemoryStoreDelegate()
            val delegate = object : com.latenighthack.ktstore.LifecycleStoreDelegate by base, com.latenighthack.ktstore.ScopedStoreDelegate, com.latenighthack.ktstore.IndexedQueryDelegate {
                override suspend fun query(tableName: String, query: com.latenighthack.ktstore.IndexedQuery, identity: String, version: Int) = base.query(tableName, query, identity, version)
                override suspend fun count(tableName: String, query: com.latenighthack.ktstore.IndexedQuery) = base.count(tableName, query)
                override suspend fun deleteBatch(tableName: String, query: com.latenighthack.ktstore.IndexedQuery, identity: String, version: Int) = base.deleteBatch(tableName, query, identity, version)
                override suspend fun <T> transaction(stores: Set<String>, mode: com.latenighthack.ktstore.TransactionMode, block: suspend () -> T): T = base.transaction(stores, mode, block)
                override suspend fun <T> transaction(block: suspend () -> T): T = base.transaction(block)
                override suspend fun <T> transaction(lockKey: String, block: suspend () -> T): T = base.transaction(lockKey, block)
                override suspend fun save(tableName: String, data: Any, keys: List<com.latenighthack.ktstore.BoundStoreKey>) {
                    if (tableName == "pending_messages") throw java.io.IOException("injected outbox failure")
                    base.save(tableName, data, keys)
                }
            }
            val alice = newParty(server.rpcClient, databaseDelegate = delegate)
            try {
                alice.myProfiles.createProfile("Alice")
                val room = alice.rooms.createGroup("atomic")
                assertFailsWith<java.io.IOException> { alice.messages.send(room, Draft { text = "must not be stranded" }) }
                assertTrue(alice.messages.watchMessages(room).first().isEmpty())
                assertTrue(base.getAll("messages", null).isEmpty())
                assertTrue(base.getAll("pending_messages", null).isEmpty())
            } finally { alice.close() }
        }

    @Test(timeout = 60_000)
    fun `a message to a room the server has not acknowledged stays queued until it is`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val held = kotlinx.coroutines.flow.MutableStateFlow<Set<RoomId>>(emptySet())
            val alice = newParty(server.rpcClient, maxAttempts = 1, messageRooms = { delegate ->
                object : com.latenighthack.social.rooms.domain.RoomsManager by delegate {
                    override fun watchUnacknowledgedRooms() = held
                }
            })
            try {
                alice.myProfiles.createProfile("Alice")
                val roomId = alice.rooms.createGroup("Team")
                alice.rooms.watchUnacknowledgedRooms().first { roomId !in it }
                held.value = setOf(roomId)
                alice.messages.send(roomId, Draft { text = "held" })
                // Held: never attempted, so with one allowed attempt it is neither sent nor failed.
                kotlinx.coroutines.withContext(kotlinx.coroutines.Dispatchers.Default) { kotlinx.coroutines.delay(1500) }
                val queued = alice.messages.watchMessages(roomId).first().single { it.payload.component?.text == "held" }
                assertEquals(MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_SENDING, queued.status)
                held.value = emptySet()
                alice.messages.watchMessages(roomId).first { list ->
                    list.any { it.payload.component?.text == "held" && it.status == MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_SENT }
                }
            } finally { alice.close() }
        }

    @Test(timeout = 60_000)
    fun `a message sent right after createGroup is sent and the room still sets up`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            try {
                val aliceProfile = alice.myProfiles.createProfile("Alice")
                val bobProfile = bob.myProfiles.createProfile("Bob")
                // createGroup returns before the room exists on the server, so this send can race
                // the room's lock-and-membership setup.
                val roomId = alice.rooms.createGroup("Team")
                alice.messages.send(roomId, Draft { text = "first" })
                alice.messages.watchMessages(roomId).first { list ->
                    list.any { it.payload.component?.text == "first" && it.status == MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_SENT }
                }
                alice.rooms.watchRooms().first { roomId in it }
                bob.rooms.joinByCode(alice.rooms.createInviteCode(roomId))
                assertEquals(setOf(aliceProfile, bobProfile), bob.rooms.watchMembers(roomId).first { it.size == 2 }.toSet())
            } finally { bob.close(); alice.close() }
        }

    @Test(timeout = 60_000)
    fun `a group message is delivered with signed sender attribution`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            val aliceProfile = alice.myProfiles.createProfile("Alice")
            val bobProfile = bob.myProfiles.createProfile("Bob")

            val roomId = alice.rooms.createGroup("Team")
            bob.rooms.joinByCode(alice.rooms.createInviteCode(roomId))
            bob.rooms.watchRooms().first { it.contains(roomId) }

            alice.messages.send(roomId, Draft { text = "hello bob" })

            val delivered = bob.messages.watchMessages(roomId).first { list -> list.any { it.payload.component?.text == "hello bob" } }
            val message = delivered.first { it.payload.component?.text == "hello bob" }
            assertTrue(message.payload.senderProfileId.contentEquals(aliceProfile.rawValue))

            bob.close()
            alice.close()
        }

    @Test(timeout = 60_000)
    fun `rendezvous peers exchange messages`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")
            val bobProfile = bob.myProfiles.createProfile("Bob")

            val roomId = alice.rooms.openRendezvous(bobProfile)
            bob.rooms.watchRooms().first { it.contains(roomId) }

            // Both sessions must be subscribed to the room before either sends: a message rides as a
            // transient notification with no server-side backlog, so a not-yet-subscribed peer would
            // miss it. Awaiting membership sync forces each side's subscribeToRoom to complete.
            alice.rooms.watchMembers(roomId).first { it.size == 2 }
            bob.rooms.watchMembers(roomId).first { it.size == 2 }

            alice.messages.send(roomId, Draft { text = "hi bob" })
            bob.messages.watchMessages(roomId).first { list -> list.any { it.payload.component?.text == "hi bob" } }

            bob.messages.send(roomId, Draft { text = "hi alice" })
            alice.messages.watchMessages(roomId).first { list -> list.any { it.payload.component?.text == "hi alice" } }

            bob.close()
            alice.close()
        }

    @Test(timeout = 60_000)
    fun `receiving a message bumps the room to the front of the list`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")
            val bobProfile = bob.myProfiles.createProfile("Bob")

            val roomA = alice.rooms.createGroup("A")
            val roomB = alice.rooms.createGroup("B")
            bob.rooms.joinByCode(alice.rooms.createInviteCode(roomA))
            bob.rooms.joinByCode(alice.rooms.createInviteCode(roomB))
            bob.rooms.watchRooms().first { it.containsAll(listOf(roomA, roomB)) }
            bob.rooms.watchMembers(roomA).first { it.size == 2 }

            // Bob never watches room A's messages, so it stays unloaded: the incoming message is
            // persisted and bumps the room to the front without pulling the room into memory.
            alice.messages.send(roomA, Draft { text = "ping" })
            assertTrue(bob.rooms.watchRooms().first { it.firstOrNull() == roomA }.isNotEmpty())

            // Opening room A for the first time loads "ping" from the store.
            val loaded = bob.messages.watchMessages(roomA).first { list -> list.any { it.payload.component?.text == "ping" } }
            assertTrue(loaded.any { it.payload.component?.text == "ping" })

            bob.close()
            alice.close()
        }

    @Test(timeout = 60_000)
    fun `sending a message bumps the sender's own room to the front at send time`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")

            val roomA = alice.rooms.createGroup("A")
            val roomB = alice.rooms.createGroup("B")
            // B was created last, so it starts at the front of Alice's room list.
            alice.rooms.watchRooms().first { it.firstOrNull() == roomB }

            // Sending into A bumps it to the front of Alice's own list at send time — the message need
            // not be delivered for this to happen.
            alice.messages.send(roomA, Draft { text = "hi" })
            assertTrue(alice.rooms.watchRooms().first { it.firstOrNull() == roomA }.isNotEmpty())

            alice.close()
        }

    @Test(timeout = 60_000)
    fun `a forged-authorship message is dropped and non-members cannot post`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")
            val bobProfile = bob.myProfiles.createProfile("Bob")

            val roomId = alice.rooms.createGroup("Team")
            bob.rooms.joinByCode(alice.rooms.createInviteCode(roomId))
            bob.rooms.watchRooms().first { it.contains(roomId) }

            // Alice (a member, so the room lock lets her write) posts a message on the MESSAGING locker
            // that CLAIMS Bob as the sender but is signed by an unrelated key — it won't verify.
            val forger = Secp256r1KeyPair.generate()
            val forgedPayload = MessagePayload(
                roomId = roomId.rawValue,
                senderProfileId = bobProfile.rawValue,
                sentAtMillis = 1L,
                component = Component { contents.text { text = "forged" } },
                messageId = Random.nextBytes(32),
            )
            val forged = sign(forger, MessageSigning.LABEL, forgedPayload.toByteArray())
            alice.lockers.typed(MessagesKeyspaces.MESSAGING, SignedContent::toByteArray, SignedContent.Companion::fromByteArray)
                .updateLocker(
                    roomId, MessagesKeyspaces.MESSAGING_LOCKER,
                    notificationBuilder = { payload { rawValue = forged.toByteArray() } },
                ) { it }

            // A genuine message posted after it; once it arrives the forged one has been processed.
            alice.messages.send(roomId, Draft { text = "genuine" })
            val delivered = bob.messages.watchMessages(roomId).first { list -> list.any { it.payload.component?.text == "genuine" } }
            assertTrue(delivered.none { it.payload.component?.text == "forged" })

            // A non-member cannot write the MESSAGING locker at all: it is under the room lock.
            val carol = newParty(server.rpcClient)
            val carolMessages = carol.lockers.typed(
                MessagesKeyspaces.MESSAGING, SignedContent::toByteArray, SignedContent.Companion::fromByteArray,
            )
            carolMessages.subscribeToRoom(roomId)
            assertFailsWith<LockerWriteException> {
                carolMessages.updateLocker(
                    roomId, MessagesKeyspaces.MESSAGING_LOCKER,
                    notificationBuilder = { payload { rawValue = forged.toByteArray() } },
                ) { it }
            }

            carol.close()
            bob.close()
            alice.close()
        }

    @Test(timeout = 60_000)
    fun `an own message shows sending immediately then sent once delivered`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")
            val roomId = alice.rooms.createGroup("Team")
            alice.rooms.watchRooms().first { it.contains(roomId) }

            // Optimistic local echo: the message is stored and observable the moment send() returns.
            alice.messages.send(roomId, Draft { text = "mine" })
            assertTrue(alice.messages.watchMessages(roomId).first().any { it.payload.component?.text == "mine" })

            // It flips to SENT once the outbox delivers it, and our own echoed notification does not
            // duplicate it.
            alice.messages.watchMessages(roomId).first { list ->
                list.any { it.payload.component?.text == "mine" && it.status == MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_SENT }
            }
            assertEquals(1, alice.messages.watchMessages(roomId).first().count { it.payload.component?.text == "mine" })

            alice.close()
        }

    @Test(timeout = 60_000)
    fun `an undeliverable send is dead-lettered, then delivered after retry`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            // Withhold the write key for the MESSAGING keyspace so message writes are unsigned and the
            // server rejects them (SIGNATURE_REQUIRED) — a terminal failure. One attempt → dead-letter.
            lateinit var writes: ToggleMessagesKeySource
            val alice = newParty(server.rpcClient, maxAttempts = 1) { base ->
                ToggleMessagesKeySource(base, block = true).also { writes = it }
            }
            alice.myProfiles.createProfile("Alice")
            val roomId = alice.rooms.createGroup("Team")
            // A new room is listed before its server setup; the server only rejects unsigned writes
            // once the room is locked, which happens in the same batch that publishes membership.
            alice.rooms.watchMembers(roomId).first { it.isNotEmpty() }

            // The blocked write exhausts its one attempt and the message is dead-lettered as FAILED.
            alice.messages.send(roomId, Draft { text = "will fail" })
            alice.messages.watchMessages(roomId).first { list ->
                list.any { it.payload.component?.text == "will fail" && it.status == MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_FAILED }
            }
            val messageId = alice.messages.watchMessageIds(roomId).first().first()

            // Unblock writes and retry: the re-queued message now delivers and flips to SENT.
            writes.block = false
            alice.messages.retry(roomId, messageId)
            alice.messages.watchMessages(roomId).first { list ->
                list.any { it.payload.component?.text == "will fail" && it.status == MessageDeliveryStatus.MESSAGE_DELIVERY_STATUS_SENT }
            }

            alice.close()
        }

    @Test(timeout = 60_000)
    fun `concurrent sends to the shared messaging locker are both delivered`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")
            bob.myProfiles.createProfile("Bob")

            val roomId = alice.rooms.createGroup("Team")
            bob.rooms.joinByCode(alice.rooms.createInviteCode(roomId))
            bob.rooms.watchRooms().first { it.contains(roomId) }

            // Both members write the single MESSAGING locker at once; the version bump under the room
            // lock linearizes them (the connector retries the loser), so both land.
            coroutineScope {
                launch { alice.messages.send(roomId, Draft { text = "from-alice" }) }
                launch { bob.messages.send(roomId, Draft { text = "from-bob" }) }
            }

            bob.messages.watchMessages(roomId).first { list ->
                list.any { it.payload.component?.text == "from-alice" } && list.any { it.payload.component?.text == "from-bob" }
            }

            bob.close()
            alice.close()
        }

    @Test(timeout = 60_000)
    fun `a draft with attachments and text fans out into one message per component`() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            val alice = newParty(server.rpcClient)
            val bob = newParty(server.rpcClient)
            alice.myProfiles.createProfile("Alice")
            val bobProfile = bob.myProfiles.createProfile("Bob")

            val roomId = alice.rooms.createGroup("Team")
            bob.rooms.joinByCode(alice.rooms.createInviteCode(roomId))
            bob.rooms.watchRooms().first { it.contains(roomId) }

            fun photo(seed: Byte, url: String) = DraftAttachment {
                contentId = ByteArray(16) { seed }
                component = Component { contents.image { image { this.url = url } } }
            }
            alice.messages.send(roomId, Draft {
                text = "look at these"
                attachments = listOf(photo(1, "photo-1"), photo(2, "photo-2"))
            })

            // The draft fans out into three messages: two image components and one text component.
            val delivered = bob.messages.watchMessages(roomId).first { it.size == 3 }
            val urls = delivered.mapNotNull {
                (it.payload.component?.contents as? Component.OneOfContents.image)?.value?.image?.url
            }
            assertEquals(setOf("photo-1", "photo-2"), urls.toSet())
            assertTrue(delivered.any { it.payload.component?.text == "look at these" })

            bob.close()
            alice.close()
        }
}

// A lock key source that can withhold the write key for the MESSAGING keyspace, forcing message
// writes to be unsigned so the server rejects them (SIGNATURE_REQUIRED). Room setup (other keyspaces)
// keeps its key, so only message delivery is blocked; flip [block] to restore delivery.
private class ToggleMessagesKeySource(
    private val delegate: LockKeySource,
    @Volatile var block: Boolean,
) : LockKeySource {
    override suspend fun writeKeyFor(roomId: RoomId, lockerId: LockerId): Secp256r1KeyPair? =
        if (block && lockerId.keyspace?.value == MessagesKeyspaces.MESSAGING.value) null
        else delegate.writeKeyFor(roomId, lockerId)

    override suspend fun onRatcheted(roomId: RoomId, lockerId: LockerId, newKeyPair: Secp256r1KeyPair) =
        delegate.onRatcheted(roomId, lockerId, newKeyPair)
}

// Shared in-process stand-in for the server-side Join service, so a two-member group can be
// assembled in tests without a running JoinService (its real logic is covered by rooms-service).
private val sharedJoinClient = FakeJoinClient()

private class FakeJoinClient : JoinClient {
    private class Stored(val roomId: ByteArray, val groupPrivateKey: ByteArray)

    private val codes = mutableMapOf<List<Byte>, Stored>()

    override suspend fun createInviteCode(request: CreateInviteCodeRequest): CreateInviteCodeResponse {
        if (!keyMatchesRoom(request.groupPrivateKey, request.roomId)) {
            return CreateInviteCodeResponse { result = JoinResult.JOIN_RESULT_UNAUTHORIZED }
        }
        val code = Random.nextBytes(32)
        codes[code.toList()] = Stored(request.roomId, request.groupPrivateKey)
        return CreateInviteCodeResponse {
            result = JoinResult.JOIN_RESULT_OK
            this.code = InviteCode { value = code }
        }
    }

    override suspend fun join(request: JoinRequest): JoinResponse {
        val stored = codes[request.code?.value?.toList()]
            ?: return JoinResponse { result = JoinResult.JOIN_RESULT_INVALID_CODE }
        val invite = Invite {
            kind = RoomKind.ROOM_KIND_GROUP
            roomId = stored.roomId
            groupPrivateKey = stored.groupPrivateKey
        }
        return JoinResponse {
            result = JoinResult.JOIN_RESULT_OK
            sealedInvite = Sealing.seal(request.inviteeProfileId, invite.toByteArray())
        }
    }

    override suspend fun revokeInviteCode(request: RevokeInviteCodeRequest): RevokeInviteCodeResponse {
        val key = request.code?.value?.toList()
        val stored = key?.let { codes[it] }
            ?: return RevokeInviteCodeResponse { result = JoinResult.JOIN_RESULT_INVALID_CODE }
        if (!keyMatchesRoom(request.groupPrivateKey, stored.roomId)) {
            return RevokeInviteCodeResponse { result = JoinResult.JOIN_RESULT_UNAUTHORIZED }
        }
        codes.remove(key)
        return RevokeInviteCodeResponse { result = JoinResult.JOIN_RESULT_OK }
    }

    private suspend fun keyMatchesRoom(privateKey: ByteArray, roomId: ByteArray): Boolean {
        val keyPair = Secp256r1KeyPair.fromPrivateKey(privateKey) ?: return false
        return RoomKeying.publicKeyed(keyPair.publicKey.encode()).rawValue.contentEquals(roomId)
    }
}

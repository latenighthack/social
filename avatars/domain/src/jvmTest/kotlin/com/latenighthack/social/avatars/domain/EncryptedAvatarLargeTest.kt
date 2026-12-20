package com.latenighthack.social.avatars.domain

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktcrypto.AES
import com.latenighthack.ktcrypto.AESSymmetricKey
import com.latenighthack.ktcrypto.decodeKey
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.ktstore.createDatabase
import com.latenighthack.ktstore.Database
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountKeySource
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.domain.AccountManagerImpl
import com.latenighthack.social.largetest.ContentAdapter
import com.latenighthack.social.largetest.ContentFixture
import com.latenighthack.social.largetest.SecretLeakGuard
import com.latenighthack.social.largetest.runContentServerTest
import com.latenighthack.social.observability.NoopSocialTelemetry
import com.latenighthack.social.observability.SocialTelemetry
import com.latenighthack.social.observability.observedBy
import com.latenighthack.social.profiles.domain.MyProfilesManagerImpl
import com.latenighthack.social.profiles.domain.ProfileKeySource
import com.latenighthack.social.profiles.domain.ProfilesManagerImpl
import com.latenighthack.social.profiles.domain.ProfilesStorage
import com.latenighthack.social.profiles.domain.replaceDisclosure
import com.latenighthack.social.profiles.v1.Profile
import com.latenighthack.social.profiles.v1.ProfileId
import com.latenighthack.social.profiles.v1.fromByteArray
import com.latenighthack.social.remotecontent.domain.RemoteContentClient
import com.latenighthack.social.remotecontent.domain.RemoteContentClientImpl
import com.latenighthack.social.remotecontent.domain.RemoteContentStorage
import com.latenighthack.social.remotecontent.domain.RemoteContentUploaderImpl
import com.latenighthack.social.remotecontent.v1.UploadCapability
import io.ktor.client.HttpClient
import io.ktor.client.engine.cio.CIO
import io.ktor.client.request.header
import io.ktor.client.request.request
import io.ktor.client.request.setBody
import io.ktor.http.HttpHeaders
import io.ktor.http.HttpMethod
import io.ktor.http.content.OutgoingContent
import io.ktor.utils.io.ByteWriteChannel
import io.ktor.utils.io.writeFully
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withTimeout
import org.junit.runner.RunWith
import org.junit.runners.Parameterized
import java.io.File
import java.security.MessageDigest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFails
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

/**
 * S3 "Content and avatars" large tests: encrypted avatars set on one device are restored on the
 * account's approved second device and read by a contact through the profile disclosure, against
 * socialtestd on each content adapter (filesystem, S3 with presigned upload, S3 behind a CDN). Go
 * only: skipped under `jvmTest`.
 */
@RunWith(Parameterized::class)
class EncryptedAvatarLargeTest(private val adapter: ContentAdapter) {
    companion object {
        @JvmStatic
        @Parameterized.Parameters(name = "{0}")
        fun adapters() = ContentAdapter.entries.toList()
    }

    /** What a device keeps across a process restart: keys, connector state and its SQLite file. */
    private class Persistence {
        val accountKeys = InMemoryKeyValueStoreDelegate()
        val connectorState = InMemoryKeyValueStoreDelegate()
        val name = "avatars-${kotlin.random.Random.nextLong()}"
        val file: File = File.createTempFile("avatars", ".db").also { it.delete(); it.deleteOnExit() }
    }

    /** One client process: account, profiles, remote content and avatars over a lockers client. */
    private class Device(
        private val rpc: RpcClient,
        val persistence: Persistence = Persistence(),
        telemetry: SocialTelemetry = NoopSocialTelemetry,
        wrap: (RemoteContentClient, HttpClient) -> RemoteContentClient = { client, _ -> client },
    ) {
        val http = HttpClient(CIO)
        val content = wrap(RemoteContentClientImpl(rpc, http).observedBy(telemetry), http)
        val account = AccountManagerImpl(KeyValueStore(persistence.accountKeys)).observedBy(telemetry)
        val myProfiles = MyProfilesManagerImpl(account).observedBy(telemetry)
        private val keys = AccountKeySource(account)
        private val profileKeys = ProfileKeySource(myProfiles, keys)
        private val database: Database = createDatabase(
            ConnectorStorage.configuration(persistence.name, ProfilesStorage.definitions + RemoteContentStorage.definitions + AvatarsStorage.definitions),
            persistence.file.absolutePath,
        )
        val uploader = RemoteContentUploaderImpl(content, database, retryIntervalMillis = 200).observedBy(telemetry)
        val profiles = ProfilesManagerImpl(database).observedBy(telemetry)
        val avatars = AvatarsManagerImpl(myProfiles, content, uploader, database).observedBy(telemetry)
        lateinit var lockers: LockersClient

        suspend fun open(): Device {
            uploader.prepare(); profiles.prepare(); avatars.prepare()
            lockers = LockersClient.create(
                rpcClient = rpc,
                database = database,
                keyValueStore = KeyValueStore(persistence.connectorState),
                keySource = keys,
                appVersion = Version(0, 0, 1),
                lockKeySource = profileKeys,
                readAuthority = profileKeys,
            )
            account.start(lockers); myProfiles.start(lockers); profiles.start(lockers)
            uploader.start(); avatars.start(lockers)
            return this
        }

        suspend fun ready() = account.lifecycle.first { it is Lifecycle.Ready }

        /** Stops everything, as on process exit; [persistence] survives. */
        suspend fun close() {
            avatars.stopAndJoin(); uploader.stopAndJoin(); profiles.stopAndJoin()
            myProfiles.stop(); account.stop()
            lockers.closeAndJoin()
            database.close()
            http.close()
        }
    }

    private suspend fun device(rpc: RpcClient, persistence: Persistence = Persistence()) = Device(rpc, persistence).open()

    private suspend fun account(rpc: RpcClient, name: String): Pair<Device, ProfileId> {
        val device = device(rpc)
        device.account.createAccount()
        device.ready()
        return device to device.myProfiles.createProfile(name)
    }

    private fun Profile.avatarDisclosure(): Profile.DisclosurePayload.Avatar? = disclosures.firstNotNullOfOrNull {
        (Profile.DisclosurePayload.fromByteArray(it.content).content as? Profile.DisclosurePayload.OneOfContent.avatar)?.value
    }

    /** A contact's view of [profileId] once it discloses [revision]. */
    private suspend fun Device.observedAvatar(profileId: ProfileId, revision: Long): Profile {
        profiles.observe(profileId)
        return withTimeout(30_000) { profiles.watchProfile(profileId).first { it?.avatarDisclosure()?.revision == revision }!! }
    }

    private fun sha256(bytes: ByteArray) = MessageDigest.getInstance("SHA-256").digest(bytes)

    private fun variants(seed: Int): Pair<List<AvatarsManager.Variant>, Map<String, ByteArray>> {
        val (jpeg, strippedJpeg) = TestImages.jpeg(seed)
        val (png, strippedPng) = TestImages.png(seed)
        return listOf(AvatarsManager.Variant("original", "image/jpeg", jpeg), AvatarsManager.Variant("thumb", "image/png", png)) to
            mapOf("original" to strippedJpeg, "thumb" to strippedPng)
    }

    private fun assertNoSecret(bytes: ByteArray) =
        assertFalse(bytes.decodeToString(throwOnInvalidSequence = false).contains(TestImages.SECRET), "private metadata leaked")

    private suspend fun assertDecrypts(device: Device, profile: Profile, expected: Map<String, ByteArray>, fixture: ContentFixture) {
        for ((variant, bytes) in expected) {
            val before = fixture.cdnRequests
            val plaintext = device.avatars.load(profile, variant)
            assertContentEquals(bytes, plaintext, "variant $variant")
            assertNoSecret(plaintext!!)
            if (adapter == ContentAdapter.CDN) assertTrue(fixture.cdnRequests > before, "the avatar did not come through the CDN")
        }
    }

    @Test(timeout = 120_000)
    fun `an encrypted avatar is restored on a second device and read by a contact but not by a stranger`() =
        runContentServerTest(adapter) { server, fixture ->
            val (alice, profile) = account(server.rpcClient, "Alice")
            val (photo, stripped) = variants(seed = 1)
            assertEquals(1L, alice.avatars.setAvatar(profile, photo))
            val published = withTimeout(30_000) { alice.myProfiles.watchProfile(profile).first { it?.avatarDisclosure()?.revision == 1L }!! }
            val disclosure = published.avatarDisclosure()!!
            assertEquals("", disclosure.downloadUrl)
            assertEquals(listOf("original", "thumb"), disclosure.variants.map { it.variant })
            assertTrue(disclosure.variants.all { it.contentKey.size == 32 && it.sha256.size == 32 })

            // Alice's approved second device restores the account and decrypts her avatar.
            val second = device(server.rpcClient)
            second.account.restoreAccount(alice.account.exportIdentity().privateKey)
            second.ready()
            val restored = withTimeout(30_000) { second.myProfiles.watchProfile(profile).first { it?.avatarDisclosure()?.revision == 1L }!! }
            assertDecrypts(second, restored, stripped, fixture)

            // A contact reads Alice's signed disclosure and decrypts it too.
            val (bob, _) = account(server.rpcClient, "Bob")
            assertDecrypts(bob, bob.observedAvatar(profile, 1L), stripped, fixture)

            // A stranger holding only the locator fetches ciphertext it cannot open.
            val (stranger, _) = account(server.rpcClient, "Mallory")
            for (variant in disclosure.variants) {
                val resolved = stranger.content.resolveAsset(disclosure.assetId, variant.variant)
                val ciphertext = stranger.content.download(resolved.url).bytes
                assertContentEquals(variant.sha256, sha256(ciphertext))
                assertNoSecret(ciphertext)
                assertFalse(ciphertext.toList().windowed(64).contains(stripped.getValue(variant.variant).copyOfRange(64, 128).toList()))
                val guessed = AESSymmetricKey.decodeKey(ByteArray(32) { 7 })
                assertFails { AES.GCM.decrypt(guessed, ciphertext, ByteArray(0)) }
            }
            val forged = Profile { replaceDisclosure { avatar = disclosure.copy(variants = disclosure.variants.map { it.copy(contentKey = ByteArray(32) { 7 }) }) } }
            assertFails { stranger.avatars.load(forged, "original") }

            listOf(stranger, bob, second, alice).forEach { it.close() }
        }

    @Test(timeout = 120_000)
    fun `setting and loading an avatar keeps keys out of telemetry, output and error text`() =
        runContentServerTest(adapter) { server, _ ->
            val guard = SecretLeakGuard()
            val alice = Device(server.rpcClient, telemetry = guard.telemetry).open()
            val profile = guard.run {
                alice.account.createAccount()
                alice.ready()
                alice.myProfiles.createProfile("Alice")
            }
            val (photo, _) = variants(seed = 1)
            guard.run { alice.avatars.setAvatar(profile, photo) }
            val published = withTimeout(30_000) { alice.myProfiles.watchProfile(profile).first { it?.avatarDisclosure()?.revision == 1L }!! }
            guard.run { alice.avatars.load(published, "original") }
            published.avatarDisclosure()!!.variants.forEach { guard.secret("content key ${it.variant}", it.contentKey) }
            guard.secret("account private key", alice.account.exportIdentity().privateKey)
            // A forged disclosure (an uncached revision, a wrong key) fails to decrypt; its error text
            // must not carry the key it was given.
            val wrongKey = ByteArray(32) { 7 }
            guard.secret("wrong content key", wrongKey)
            val genuine = published.avatarDisclosure()!!
            val forged = Profile { replaceDisclosure { avatar = genuine.copy(revision = 99, variants = genuine.variants.map { it.copy(contentKey = wrongKey) }) } }
            guard.failure { alice.avatars.load(forged, "original") }

            guard.assertClean()
            alice.close()
        }

    @Test(timeout = 120_000)
    fun `a replacement publishes a new revision that a contact decrypts while the old copy stays readable`() =
        runContentServerTest(adapter) { server, fixture ->
            val (alice, profile) = account(server.rpcClient, "Alice")
            val (bob, _) = account(server.rpcClient, "Bob")
            val (first, firstStripped) = variants(seed = 1)
            alice.avatars.setAvatar(profile, first)
            val before = bob.observedAvatar(profile, 1L)
            assertDecrypts(bob, before, firstStripped, fixture)

            val (second, secondStripped) = variants(seed = 2)
            assertEquals(2L, alice.avatars.setAvatar(profile, second))
            val after = bob.observedAvatar(profile, 2L)
            assertTrue(after.avatarDisclosure()!!.assetId != before.avatarDisclosure()!!.assetId, "a revision reuses the asset id")
            assertDecrypts(bob, after, secondStripped, fixture)
            // Already-disclosed copies cannot be recalled: the old revision still downloads and
            // decrypts (on a device that has not cached it).
            assertDecrypts(alice, before, firstStripped, fixture)

            listOf(bob, alice).forEach { it.close() }
        }

    /** Sends half of each body, then hangs until cancelled, as a process killed mid-PUT would. */
    private class KilledMidPut(real: RemoteContentClient, private val http: HttpClient) : RemoteContentClient by real {
        val halfSent = CompletableDeferred<Unit>()

        override suspend fun putAsset(upload: UploadCapability, bytes: ByteArray) {
            http.request(upload.url) {
                method = HttpMethod.parse(upload.method)
                upload.headers.filterNot { it.name.equals(HttpHeaders.Host, true) || it.name.equals(HttpHeaders.ContentLength, true) }
                    .forEach { header(it.name, it.value) }
                setBody(object : OutgoingContent.WriteChannelContent() {
                    override val contentLength = bytes.size.toLong()
                    override suspend fun writeTo(channel: ByteWriteChannel) {
                        channel.writeFully(bytes.copyOf(bytes.size / 2))
                        channel.flush()
                        halfSent.complete(Unit)
                        awaitCancellation()
                    }
                })
            }
        }
    }

    @Test(timeout = 120_000)
    fun `an avatar whose upload was killed mid-PUT is published after the device restarts`() =
        runContentServerTest(adapter) { server, fixture ->
            val (bob, _) = account(server.rpcClient, "Bob")
            val persistence = Persistence()
            var killed: KilledMidPut? = null
            val alice = Device(server.rpcClient, persistence) { client, http -> KilledMidPut(client, http).also { killed = it } }.open()
            alice.account.createAccount()
            alice.ready()
            val profile = alice.myProfiles.createProfile("Alice")
            val (photo, stripped) = variants(seed = 3)
            assertEquals(1L, alice.avatars.setAvatar(profile, photo))
            withTimeout(30_000) { killed!!.halfSent.await() }
            alice.close() // the process dies mid-PUT

            // Nothing was published: the revision waits for its bytes.
            bob.profiles.observe(profile)
            delay(500)
            assertNull(bob.profiles.getProfile(profile)?.avatarDisclosure())

            // The restarted process resumes the upload, finalizes it and only then publishes.
            val restarted = device(server.rpcClient, persistence)
            restarted.ready()
            assertDecrypts(bob, bob.observedAvatar(profile, 1L), stripped, fixture)
            assertNotNull(restarted.myProfiles.getProfile(profile)?.avatarDisclosure())

            listOf(restarted, bob).forEach { it.close() }
        }
}

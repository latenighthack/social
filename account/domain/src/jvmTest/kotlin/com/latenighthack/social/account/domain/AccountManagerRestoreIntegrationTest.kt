package com.latenighthack.social.account.domain

import com.latenighthack.ktbuf.net.RpcResponseException
import com.latenighthack.ktbuf.proto.Codes
import com.latenighthack.social.largetest.runSocialServerTest
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.generate
import com.latenighthack.ktstore.InMemoryKeyValueStoreDelegate
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.KeyValueStore
import com.latenighthack.lockers.common.RoomKeying
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.connector.LockersClient
import com.latenighthack.social.account.domain.AccountManager.Lifecycle
import com.latenighthack.social.account.v1.AccountRecord
import com.latenighthack.social.account.v1.AccountState
import com.latenighthack.social.account.v1.fromByteArray
import com.latenighthack.social.account.v1.toByteArray
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertTrue

class AccountManagerRestoreIntegrationTest {

    @Test(timeout = 30_000)
    fun `restoreAccount adopts the key and loads the existing private room`() =
        runSocialServerTest { server ->
            val keyPair = Secp256r1KeyPair.generate()

            // First device: seed its store with the identity and let it create the private room
            // (and its AccountState) on the shared server.
            val firstStore = KeyValueStore(InMemoryKeyValueStoreDelegate())
            firstStore.save(
                AccountManagerImpl.ACCOUNT_RECORD_KEY,
                AccountRecord {
                    privateKey = keyPair.privateKey.encode()
                    createdAtMillis = 0L
                },
                AccountRecord::toByteArray,
            )
            val first = AccountManagerImpl(firstStore)
            val firstKeySource = AccountKeySource(first)
            val firstLockers = LockersClient.create(
                rpcClient = server.rpcClient,
                database = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", emptyList()), com.latenighthack.ktstore.InMemoryStoreDelegate()),
                keyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
                keySource = firstKeySource,
                appVersion = Version(0, 0, 1),
                lockKeySource = firstKeySource,
                readAuthority = firstKeySource,
            )
            first.start(firstLockers)
            val firstReady = first.lifecycle.first { it is Lifecycle.Ready } as Lifecycle.Ready
            // Ready is offline-first; wait for the connected-tick init to create the AccountState
            // on the server before the second device probes for it. Until the room is locked a Go
            // server denies even the owner's read of it (owner-only keyspaces need a lock to prove).
            val firstState = firstLockers.typed(
                AccountKeyspaces.ACCOUNT_STATE, AccountState::toByteArray, AccountState.Companion::fromByteArray,
            )
            while (runCatching { firstState.getLocker(firstReady.privateRoom, AccountKeyspaces.ACCOUNT_STATE_LOCKER) }
                    .onFailure { if (it !is RpcResponseException || it.code != Codes.PERMISSION_DENIED) throw it }
                    .getOrNull() == null) {
                delay(50)
            }

            // Second device: no local identity. Restore from the same private key.
            val second = AccountManagerImpl(KeyValueStore(InMemoryKeyValueStoreDelegate()))
            val secondKeySource = AccountKeySource(second)
            val secondLockers = LockersClient.create(
                rpcClient = server.rpcClient,
                database = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", emptyList()), com.latenighthack.ktstore.InMemoryStoreDelegate()),
                keyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
                keySource = secondKeySource,
                appVersion = Version(0, 0, 1),
                lockKeySource = secondKeySource,
                readAuthority = secondKeySource,
            )
            second.start(secondLockers)
            assertTrue(second.lifecycle.first() is Lifecycle.NoAccount)

            val accountId = second.restoreAccount(keyPair.privateKey.encode())
            assertTrue(accountId.contentEquals(keyPair.publicKey.encode()))

            val ready = second.lifecycle.first { it is Lifecycle.Ready } as Lifecycle.Ready
            assertEquals(RoomKeying.publicKeyed(accountId), ready.privateRoom)

            // The restored device sees the existing AccountState in the private room.
            val stateClient = secondLockers.typed(
                AccountKeyspaces.ACCOUNT_STATE, AccountState::toByteArray, AccountState.Companion::fromByteArray,
            )
            assertNotNull(stateClient.getLocker(ready.privateRoom, AccountKeyspaces.ACCOUNT_STATE_LOCKER))
            assertTrue(second.hasSessionKey())

            second.stop()
            first.stop()
            secondLockers.close()
            firstLockers.close()
        }

    @Test(timeout = 30_000)
    fun `restoreAccount fails and persists nothing when the room has no account state`() =
        runSocialServerTest { server ->
            // A key that was never used to create an account — its private room is empty.
            val keyPair = Secp256r1KeyPair.generate()

            val manager = AccountManagerImpl(KeyValueStore(InMemoryKeyValueStoreDelegate()))
            val keySource = AccountKeySource(manager)
            val lockers = LockersClient.create(
                rpcClient = server.rpcClient,
                database = com.latenighthack.ktstore.Database(com.latenighthack.lockers.connector.ConnectorStorage.configuration("social-test-${kotlin.random.Random.nextLong()}", emptyList()), com.latenighthack.ktstore.InMemoryStoreDelegate()),
                keyValueStore = KeyValueStore(InMemoryKeyValueStoreDelegate()),
                keySource = keySource,
                appVersion = Version(0, 0, 1),
                lockKeySource = keySource,
                readAuthority = keySource,
            )
            manager.start(lockers)

            assertFailsWith<NoAccountToRestoreException> {
                manager.restoreAccount(keyPair.privateKey.encode())
            }

            // Nothing was persisted and the lifecycle stayed at NoAccount.
            assertFalse(manager.hasSessionKey())
            assertTrue(manager.lifecycle.first() is Lifecycle.NoAccount)

            manager.stop()
            lockers.close()
        }
}

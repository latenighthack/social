package com.latenighthack.social.example

import com.latenighthack.ktbuf.test.server.runTestWithServer
import com.latenighthack.ktstore.*
import com.latenighthack.lockers.connector.ConnectorStorage
import com.latenighthack.lockers.common.v1.Version
import com.latenighthack.lockers.server.attachTestServices
import com.latenighthack.lockers.server.rpcClient
import com.latenighthack.social.account.domain.AccountManager
import com.latenighthack.social.profiles.domain.ProfilesStorage
import com.latenighthack.social.messages.domain.MessagesStorage
import com.latenighthack.social.remotecontent.domain.RemoteContentStorage
import io.ktor.client.HttpClient
import io.ktor.server.application.Application
import kotlin.test.Test
import kotlin.test.assertTrue
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext

class SocialBootstrapTest {
    @Test(timeout = 30000)
    fun compiledComponentOwnsItsTasksButNeverClosesTheHostDatabase() =
        runTestWithServer(Application::attachTestServices) { server, _ ->
            withContext(Dispatchers.Default) {
                val database = Database(MessagesStorage.configuration("compiled-example",
                    ConnectorStorage.definitions + ProfilesStorage.definitions + RemoteContentStorage.definitions +
                    com.latenighthack.social.rooms.domain.RoomsStorage.definitions),
                    InMemoryStoreDelegate())
                val http = HttpClient()
                database.open()
                val component = SocialComponent::class.create(
                    KeyValueStore(InMemoryKeyValueStoreDelegate()), database, server.rpcClient, http)
                kotlin.test.assertFalse(component.account.owner is kotlinx.coroutines.flow.MutableStateFlow<*>)
                kotlin.test.assertFalse(component.account.generation is kotlinx.coroutines.flow.MutableStateFlow<*>)
                kotlin.test.assertFalse(component.account.lifecycle is kotlinx.coroutines.flow.MutableStateFlow<*>)
                kotlin.test.assertFalse(component.profiles.isLoaded is kotlinx.coroutines.flow.MutableStateFlow<*>)
                component.lifecycles.forEach { kotlin.test.assertFalse(it.taskHealth is kotlinx.coroutines.flow.MutableStateFlow<*>) }
                val connectorState = KeyValueStore(InMemoryKeyValueStoreDelegate())
                var client = component.startSocial(connectorState, Version(0, 0, 1))
                try {
                    component.account.createAccount()
                    // A new account is Ready once its private room is locked on the server.
                    component.account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
                    component.profiles.createProfile("Example")
                    component.rooms.createGroup("Compiled wiring")
                    // Sign-out clears the client; the next account runs on a new one.
                    val (signedOut, next) = component.signOutSocial(connectorState, Version(0, 0, 1))
                    client = next
                    assertTrue(signedOut.serverSessionDestroyed)
                    component.account.createAccount()
                    component.account.lifecycle.first { it is AccountManager.Lifecycle.Ready }
                    assertTrue(component.rooms.watchRooms().first().isEmpty())
                } finally { component.stopSocial(client) }
                // A closed shared database rejects transactions. Manager and connector shutdown
                // must leave ownership here, and every contributed lifecycle has been joined.
                database.transaction(database.configuration.stores.map { it.name }.toSet(), TransactionMode.READ_ONLY) {
                    getAll(StoreName("profiles"))
                }
                database.close()
                http.close()
            }
        }
}

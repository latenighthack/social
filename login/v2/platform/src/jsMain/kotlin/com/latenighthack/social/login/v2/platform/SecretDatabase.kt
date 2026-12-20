package com.latenighthack.social.login.v2.platform

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

/**
 * Where [JsLoginPlatform] keeps sealed secret records and its sealing key: IndexedDB in a browser,
 * a map in tests. Values are JS objects stored as given (IndexedDB structured-clones them, which
 * keeps a `CryptoKey` non-extractable). Sealing happens in [JsLoginPlatform]; this only stores.
 */
internal interface SecretDatabase {
    /** The stored sealing key, or null if none was made yet. */
    suspend fun readKey(): dynamic

    /** Store [key] as the sealing key unless one is already stored; returns the key now stored. */
    suspend fun addKey(key: dynamic): dynamic

    suspend fun read(name: String): dynamic

    suspend fun write(name: String, record: dynamic)

    suspend fun delete(name: String)
}

/** [SecretDatabase] over the origin's IndexedDB database [name] (object stores `secrets` and `keys`). */
internal class IndexedDbSecretDatabase(private val name: String) : SecretDatabase {
    private var database: dynamic = null
    private val opening = Mutex()

    override suspend fun readKey(): dynamic = request(store(KEYS, READ_ONLY).get(SEALING_KEY))

    override suspend fun addKey(key: dynamic): dynamic = try {
        // `add` fails if another tab stored a key first; that key wins.
        commit(KEYS) { it.add(key, SEALING_KEY) }
        key
    } catch (e: IllegalStateException) {
        readKey() ?: throw e
    }

    override suspend fun read(name: String): dynamic = request(store(SECRETS, READ_ONLY).get(name))

    override suspend fun write(name: String, record: dynamic) = commit(SECRETS) { it.put(record, name) }

    override suspend fun delete(name: String) = commit(SECRETS) { it.delete(name) }

    private suspend fun store(store: String, mode: String): dynamic = open().transaction(store, mode).objectStore(store)

    /** Runs [block] on [store] in a read-write transaction and waits until it has committed. */
    private suspend fun commit(store: String, block: (dynamic) -> Unit) {
        val transaction: dynamic = open().transaction(store, READ_WRITE)
        val done = CompletableDeferred<Unit>()
        transaction.oncomplete = { _: dynamic -> done.complete(Unit) }
        val failed = { _: dynamic -> done.completeExceptionally(IllegalStateException("IndexedDB: ${transaction.error}")) }
        transaction.onerror = failed
        transaction.onabort = failed
        block(transaction.objectStore(store))
        done.await()
    }

    private suspend fun open(): dynamic = opening.withLock {
        val opened: dynamic = database
        if (opened != null) return@withLock opened
        val openRequest: dynamic = js("globalThis.indexedDB").open(name, VERSION)
        openRequest.onupgradeneeded = { _: dynamic ->
            val db: dynamic = openRequest.result
            db.createObjectStore(SECRETS)
            db.createObjectStore(KEYS)
        }
        val db: dynamic = request(openRequest)
        database = db
        db
    }

    /** Waits for an IndexedDB request and returns its result. */
    private suspend fun request(request: dynamic): dynamic {
        val done = CompletableDeferred<dynamic>()
        request.onsuccess = { _: dynamic -> done.complete(request.result) }
        request.onerror = { _: dynamic -> done.completeExceptionally(IllegalStateException("IndexedDB: ${request.error}")) }
        return done.await()
    }

    companion object {
        private const val VERSION = 1
        private const val SECRETS = "secrets"
        private const val KEYS = "keys"
        private const val SEALING_KEY = "sealing"
        private const val READ_ONLY = "readonly"
        private const val READ_WRITE = "readwrite"

        /** IndexedDB and WebCrypto both exist (a secure browser context). */
        fun isAvailable(): Boolean = js(
            "typeof globalThis.indexedDB !== 'undefined' && typeof globalThis.crypto !== 'undefined' && typeof globalThis.crypto.subtle !== 'undefined'",
        ) as Boolean
    }
}

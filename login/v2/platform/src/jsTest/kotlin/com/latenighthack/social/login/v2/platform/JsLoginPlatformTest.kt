package com.latenighthack.social.login.v2.platform

import com.latenighthack.social.login.v2.platform.LoginPlatform.SecretStorage
import com.latenighthack.social.login.v2.platform.LoginPlatform.UserCancelledException
import kotlin.js.Promise
import kotlin.test.AfterTest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertIsNot
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue
import kotlinx.coroutines.async
import kotlinx.coroutines.await
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.test.runTest
import org.khronos.webgl.ArrayBuffer
import org.khronos.webgl.Int8Array
import org.khronos.webgl.Uint8Array

/**
 * The browser secret storage over an in-memory [SecretDatabase] (Node has WebCrypto but no
 * IndexedDB), and passkey cancellation over a stubbed `navigator.credentials`.
 */
class JsLoginPlatformTest {
    private val secret = ByteArray(32) { (it * 7 + 1).toByte() }

    @AfterTest
    fun removeCredentialsStub() {
        js("if (globalThis.navigator) delete globalThis.navigator.credentials")
    }

    @Test
    fun writeThenReadReturnsTheSecretOnThisDeviceOnly() = runTest {
        val platform = JsLoginPlatform(MemorySecretDatabase())
        assertEquals(SecretStorage.DEVICE_ONLY, platform.writeSecret("root", secret, SecretStorage.RECOVERABLE))
        assertEquals(SecretStorage.DEVICE_ONLY, platform.writeSecret("other", secret, SecretStorage.DEVICE_ONLY))
        val first = assertNotNull(platform.readSecret("root"))
        assertContentEquals(secret, first)
        first.fill(0)
        assertContentEquals(secret, platform.readSecret("root"), "each read returns a fresh copy")
    }

    @Test
    fun writeReplacesAndDeleteRemoves() = runTest {
        val platform = JsLoginPlatform(MemorySecretDatabase())
        assertNull(platform.readSecret("root"))
        platform.deleteSecret("root")
        platform.writeSecret("root", secret, SecretStorage.DEVICE_ONLY)
        platform.writeSecret("root", byteArrayOf(9, 9), SecretStorage.DEVICE_ONLY)
        assertContentEquals(byteArrayOf(9, 9), platform.readSecret("root"))
        platform.deleteSecret("root")
        assertNull(platform.readSecret("root"))
    }

    @Test
    fun recordsHoldCiphertextUnderAFreshTwelveByteNonce() = runTest {
        val database = MemorySecretDatabase()
        val platform = JsLoginPlatform(database)
        platform.writeSecret("a", secret, SecretStorage.DEVICE_ONLY)
        val first: dynamic = database.records.getValue("a")
        platform.writeSecret("a", secret, SecretStorage.DEVICE_ONLY)
        val second: dynamic = database.records.getValue("a")

        val firstNonce = bytes(first.iv)
        assertEquals(12, firstNonce.size)
        assertFalse(firstNonce.contentEquals(bytes(second.iv)), "every write draws a new nonce")
        val sealed = bytes(first.data)
        assertEquals(secret.size + 16, sealed.size, "ciphertext plus the GCM tag")
        assertFalse(sealed.copyOf(secret.size).contentEquals(secret))
    }

    @Test
    fun theSealingKeyIsNonExtractableAes256Gcm() = runTest {
        val database = MemorySecretDatabase()
        JsLoginPlatform(database).writeSecret("a", secret, SecretStorage.DEVICE_ONLY)
        val key: dynamic = assertNotNull(database.key)
        assertEquals(false, key.extractable)
        assertEquals("AES-GCM", key.algorithm.name)
        assertEquals(256, key.algorithm.length)
        assertFailsWith<Throwable> { (js("globalThis.crypto.subtle").exportKey("raw", key) as Promise<dynamic>).await() }
    }

    @Test
    fun aTamperedRecordFailsToOpen() = runTest {
        val database = MemorySecretDatabase()
        val platform = JsLoginPlatform(database)
        platform.writeSecret("a", secret, SecretStorage.DEVICE_ONLY)
        val record: dynamic = database.records.getValue("a")
        val data: dynamic = Uint8Array(record.data as ArrayBuffer)
        data[0] = (data[0] as Int) xor 1
        assertFailsWith<IllegalStateException> { platform.readSecret("a") }
    }

    @Test
    fun aRecordMovedUnderAnotherNameFailsToOpen() = runTest {
        val database = MemorySecretDatabase()
        val platform = JsLoginPlatform(database)
        platform.writeSecret("a", secret, SecretStorage.DEVICE_ONLY)
        platform.writeSecret("b", byteArrayOf(1, 2, 3), SecretStorage.DEVICE_ONLY)
        database.records["b"] = database.records.getValue("a")
        assertFailsWith<IllegalStateException> { platform.readSecret("b") }
        assertContentEquals(secret, platform.readSecret("a"))
    }

    @Test
    fun anotherInstanceOverTheSameDatabaseOpensWhatThisOneSealed() = runTest {
        val database = MemorySecretDatabase()
        JsLoginPlatform(database).writeSecret("a", secret, SecretStorage.DEVICE_ONLY)
        assertContentEquals(secret, JsLoginPlatform(database).readSecret("a"))
    }

    @Test
    fun concurrentFirstWritesShareOneKey() = runTest {
        val database = MemorySecretDatabase()
        val tabs = List(3) { JsLoginPlatform(database) }
        tabs.mapIndexed { index, tab -> async { tab.writeSecret("s$index", byteArrayOf(index.toByte()), SecretStorage.DEVICE_ONLY) } }.awaitAll()
        val reader = JsLoginPlatform(database)
        repeat(3) { assertContentEquals(byteArrayOf(it.toByte()), reader.readSecret("s$it")) }
    }

    @Test
    fun withoutStorageNothingIsKept() = runTest {
        val platform = JsLoginPlatform(null)
        assertNull(platform.writeSecret("a", secret, SecretStorage.DEVICE_ONLY))
        assertNull(platform.readSecret("a"))
        platform.deleteSecret("a")
    }

    @Test
    fun aDismissedPasskeyPromptIsUserCancelled() = runTest {
        stubCredentials("NotAllowedError")
        val platform = JsLoginPlatform(null)
        assertFailsWith<UserCancelledException> { platform.registerPasskey(REGISTRATION_OPTIONS, ByteArray(32)) }
        assertFailsWith<UserCancelledException> { platform.assertPasskey(ASSERTION_OPTIONS, ByteArray(32)) }
    }

    @Test
    fun otherPasskeyFailuresAreNotCancellation() = runTest {
        stubCredentials("InvalidStateError")
        val failure = assertFailsWith<Throwable> { JsLoginPlatform(null).registerPasskey(REGISTRATION_OPTIONS, ByteArray(32)) }
        assertIsNot<UserCancelledException>(failure)
        assertEquals("InvalidStateError", failure.asDynamic().name)
    }

    /** `navigator.credentials` whose create and get reject with a DOMException named [name]. */
    private fun stubCredentials(name: String) {
        val stub: dynamic = js("({})")
        val reject = { _: dynamic -> Promise.reject(js("new DOMException('stubbed', name)").unsafeCast<Throwable>()) }
        stub.create = reject
        stub.get = reject
        if (js("typeof globalThis.navigator === 'undefined'") as Boolean) js("globalThis.navigator = {}")
        js("Object.defineProperty(globalThis.navigator, 'credentials', { value: stub, configurable: true })")
        assertTrue(js("globalThis.navigator.credentials === stub") as Boolean)
    }

    private fun bytes(value: dynamic): ByteArray {
        val buffer: ArrayBuffer = if (value is ArrayBuffer) value else value.buffer.unsafeCast<ArrayBuffer>()
        val view: dynamic = Int8Array(buffer)
        return ByteArray(view.length as Int) { view[it] as Byte }
    }

    private class MemorySecretDatabase : SecretDatabase {
        var key: dynamic = null
        val records = mutableMapOf<String, dynamic>()

        override suspend fun readKey(): dynamic = key

        override suspend fun addKey(key: dynamic): dynamic {
            if (this.key == null) this.key = key
            return this.key
        }

        override suspend fun read(name: String): dynamic = records[name]

        override suspend fun write(name: String, record: dynamic) {
            records[name] = record
        }

        override suspend fun delete(name: String) {
            records.remove(name)
        }
    }

    private companion object {
        const val REGISTRATION_OPTIONS = """{"challenge":"AAAA","rp":{"id":"example.com"},"user":{"id":"AAAA","name":"a"}}"""
        const val ASSERTION_OPTIONS = """{"challenge":"AAAA","rpId":"example.com"}"""
    }
}

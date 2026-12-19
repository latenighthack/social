package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.digest
import com.latenighthack.social.login.v2.Keyring
import com.latenighthack.social.login.v2.KeyringEnvelope
import com.latenighthack.social.login.v2.RootWrapper
import com.latenighthack.social.login.v2.UnlockKind
import com.latenighthack.social.login.v2.platform.PrfOutput
import kotlinx.coroutines.test.runTest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull

/**
 * Vectors computed independently (Python: hmac/hashlib HKDF and `cryptography` AES-GCM with a fixed
 * nonce) from docs/go/login-v2.md §2, plus AAD-binding and tamper checks.
 */
class LoginV2CryptoTest {
    private val root = ByteArray(32) { it.toByte() }
    private val accountId = byteArrayOf(2) + ByteArray(32) { (it + 1).toByte() }
    private val unlockId = ByteArray(16) { it.toByte() }
    private val methodId = ByteArray(16) { (it + 16).toByte() }
    private val credentialId = ByteArray(20) { (it + 100).toByte() }
    private val platformSecret = ByteArray(32) { 0xAA.toByte() }
    private val prf = ByteArray(32) { 0x55 }

    @Test
    fun prfInputIsTheFixedDomainSeparatedConstant() = runTest {
        assertEquals("abb018cf8e4e71599287ee3bb4078aa63267d9d28b3ad18dc7b94f7cfba19e93", passkeyPrfInput().hex())
        assertContentEquals(SHA256.digest("social/login/v2/passkey-prf/v1".encodeToByteArray()), passkeyPrfInput())
    }

    @Test
    fun aadEncodings() {
        assertEquals(
            "0000000000000017736f6369616c2f6c6f67696e2f76322f6b657972696e670000000000000021020102030405060708090a0b0c0d0e0f" +
                "101112131415161718191a1b1c1d1e1f20000000000000000800000000000000030000000000000008000000000000000100000000" +
                "000000080000000000000001",
            keyringAad(accountId, revision = 3, rootGeneration = 1).hex(),
        )
        assertEquals(
            "000000000000001c736f6369616c2f6c6f67696e2f76322f726f6f742d777261707065720000000000000021020102030405060708" +
                "090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f200000000000000010000102030405060708090a0b0c0d0e0f00000000" +
                "0000000800000000000000010000000000000008000000000000000100000000000000080000000000000001",
            wrapperAad(accountId, unlockId, UnlockKind.UNLOCK_KIND_PLATFORM_SECRET, 1).hex(),
        )
    }

    @Test
    fun platformSecretWrapperVectorUnwraps() = runTest {
        val kek = platformSecretKek(platformSecret, accountId, unlockId, 1)
        assertContentEquals(root, unwrapRoot(kek, accountId, platformVector()))
    }

    @Test
    fun passkeyWrapperVectorUnwraps() = runTest {
        val kek = passkeyPrfKek(PrfOutput(prf), accountId, credentialId, methodId, 1)
        val wrapper = RootWrapper(
            unlockId = methodId, kind = UnlockKind.UNLOCK_KIND_PASSKEY_PRF, rootGeneration = 1, formatVersion = 1,
            ciphertext = PASSKEY_WRAPPER.unhex(),
        )
        assertContentEquals(root, unwrapRoot(kek, accountId, wrapper))
        // The KEK binds the credential: another credential id derives a key that opens nothing.
        assertNull(unwrapRoot(passkeyPrfKek(PrfOutput(prf), accountId, ByteArray(20), methodId, 1), accountId, wrapper))
    }

    @Test
    fun keyringEnvelopeVectorOpens() = runTest {
        val envelope = KeyringEnvelope(revision = 3, rootGeneration = 1, formatVersion = 1, ciphertext = KEYRING_ENVELOPE.unhex())
        val keyring = assertNotNull(openKeyring(root, accountId, envelope))
        assertContentEquals(ByteArray(32) { 0x11 }, keyring.accountPrivateKey)
    }

    @Test
    fun wrapperAadBindsAccountRouteGenerationAndVersion() = runTest {
        val kek = platformSecretKek(platformSecret, accountId, unlockId, 1)
        val wrapper = platformVector()
        assertNull(unwrapRoot(kek, byteArrayOf(3) + accountId.copyOfRange(1, 33), wrapper), "wrong account")
        assertNull(unwrapRoot(kek, accountId, wrapper.copy(unlockId = methodId)), "wrong route")
        assertNull(unwrapRoot(kek, accountId, wrapper.copy(kind = UnlockKind.UNLOCK_KIND_PASSKEY_PRF)), "wrong kind")
        assertNull(unwrapRoot(kek, accountId, wrapper.copy(rootGeneration = 2)), "wrong generation")
        assertNull(unwrapRoot(kek, accountId, wrapper.copy(formatVersion = 2)), "wrong version")
        assertNull(unwrapRoot(platformSecretKek(platformSecret, accountId, unlockId, 2), accountId, wrapper), "KEK of another generation")
    }

    @Test
    fun keyringAadBindsAccountRevisionAndGeneration() = runTest {
        val keyring = Keyring(accountPrivateKey = ByteArray(32) { 7 })
        val envelope = sealKeyring(root, accountId, revision = 4, rootGeneration = 2, keyring)
        assertNotNull(openKeyring(root, accountId, envelope))
        assertNull(openKeyring(root, accountId, envelope.copy(revision = 5)), "relabelled revision")
        assertNull(openKeyring(root, accountId, envelope.copy(rootGeneration = 1)), "wrong generation")
        assertNull(openKeyring(root, accountId, envelope.copy(formatVersion = 2)), "wrong version")
        assertNull(openKeyring(root, byteArrayOf(3) + accountId.copyOfRange(1, 33), envelope), "wrong account")
        assertNull(openKeyring(ByteArray(32), accountId, envelope), "wrong root")
    }

    @Test
    fun tamperingFails() = runTest {
        val kek = platformSecretKek(platformSecret, accountId, unlockId, 1)
        val wrapper = platformVector()
        for (index in listOf(0, 20, wrapper.ciphertext.size - 1)) {
            val tampered = wrapper.ciphertext.copyOf().also { it[index] = (it[index].toInt() xor 1).toByte() }
            assertNull(unwrapRoot(kek, accountId, wrapper.copy(ciphertext = tampered)), "flipped byte $index")
        }
        assertNull(unwrapRoot(kek, accountId, wrapper.copy(ciphertext = wrapper.ciphertext.copyOf(59))), "truncated")
        val envelope = sealKeyring(root, accountId, 1, 1, Keyring(accountPrivateKey = ByteArray(32) { 9 }))
        val tampered = envelope.ciphertext.copyOf().also { it[15] = (it[15].toInt() xor 0x80).toByte() }
        assertNull(openKeyring(root, accountId, envelope.copy(ciphertext = tampered)))
    }

    @Test
    fun wrapRoundTripsAndSealsFreshNonces() = runTest {
        val kek = platformSecretKek(platformSecret, accountId, unlockId, 1)
        val first = wrapRoot(kek, accountId, unlockId, UnlockKind.UNLOCK_KIND_PLATFORM_SECRET, 1, root, kekHint = ByteArray(16))
        val second = wrapRoot(kek, accountId, unlockId, UnlockKind.UNLOCK_KIND_PLATFORM_SECRET, 1, root)
        assertEquals(WRAPPED_ROOT_SIZE, first.ciphertext.size)
        assertContentEquals(root, unwrapRoot(kek, accountId, first))
        assertEquals(false, first.ciphertext.contentEquals(second.ciphertext))
    }

    private fun platformVector() = RootWrapper(
        unlockId = unlockId, kind = UnlockKind.UNLOCK_KIND_PLATFORM_SECRET, rootGeneration = 1, formatVersion = 1,
        ciphertext = PLATFORM_WRAPPER.unhex(),
    )

    private companion object {
        const val PLATFORM_WRAPPER =
            "c8c9cacbcccdcecfd0d1d2d341b8a75d85d3253845dab0734b0cad5c28fc61ba0ca752be84e79a6229dd4bb1492d4ba67d829ed4eead638760515ebc"
        const val PASSKEY_WRAPPER =
            "c8c9cacbcccdcecfd0d1d2d36ed5a322b31d12af1138320a5d723b7fe4d5b2f6b19c79a7d986ce851f6261bd21d3e08908cdd000ccc966047a5c5f71"
        const val KEYRING_ENVELOPE =
            "c8c9cacbcccdcecfd0d1d2d32e6a0856c6952b3f5df185ca13de2d0602aa23959a9efda9d60b21418944f66e52126ff14a86af195ce8cb47267c28058e1c"
    }
}

internal fun ByteArray.hex(): String = joinToString("") { (it.toInt() and 0xff).toString(16).padStart(2, '0') }

internal fun String.unhex(): ByteArray = ByteArray(length / 2) { substring(2 * it, 2 * it + 2).toInt(16).toByte() }

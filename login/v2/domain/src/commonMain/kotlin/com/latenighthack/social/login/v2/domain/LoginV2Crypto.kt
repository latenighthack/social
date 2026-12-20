package com.latenighthack.social.login.v2.domain

import com.latenighthack.ktcrypto.AES
import com.latenighthack.ktcrypto.AESSymmetricKey
import com.latenighthack.ktcrypto.HKDF
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.decodeKey
import com.latenighthack.ktcrypto.derive
import com.latenighthack.ktcrypto.digest
import com.latenighthack.social.login.v2.Keyring
import com.latenighthack.social.login.v2.KeyringEnvelope
import com.latenighthack.social.login.v2.RootWrapper
import com.latenighthack.social.login.v2.UnlockKind
import com.latenighthack.social.login.v2.fromByteArray
import com.latenighthack.social.login.v2.platform.PrfOutput
import com.latenighthack.social.login.v2.toByteArray
import kotlinx.coroutines.CancellationException

// The login.v2 client crypto (docs/go/login-v2.md §2). Every key is HKDF-SHA256 with an explicit,
// versioned, domain-separated `info`; every ciphertext is AES-256-GCM (nonce ‖ ciphertext ‖ tag)
// with an AAD that binds the account, the route and the format version. Nothing here takes a phone
// number, OTP, token or provider subject; the account id appears only as a binding, never as a
// key-derivation secret.

internal const val FORMAT_VERSION = 1
internal const val ROOT_SIZE = 32
internal const val WRAPPED_ROOT_SIZE = 12 + ROOT_SIZE + 16
private const val KEY_SIZE = 32

/** The fixed WebAuthn PRF input for every credential: SHA-256("social/login/v2/passkey-prf/v1"). */
internal suspend fun passkeyPrfInput(): ByteArray = SHA256.digest("social/login/v2/passkey-prf/v1".encodeToByteArray())

/** `PAE(f1, …, fn)`: each field as u64be(length) ‖ bytes. */
internal fun pae(vararg fields: ByteArray): ByteArray {
    var out = ByteArray(0)
    for (field in fields) out = out + i64(field.size.toLong()) + field
    return out
}

/** An integer field: 8-byte big-endian two's complement. */
internal fun i64(value: Long): ByteArray = ByteArray(8) { i -> (value ushr (8 * (7 - i))).toByte() }

private fun utf8(value: String) = value.encodeToByteArray()

private suspend fun hkdf(ikm: ByteArray, salt: ByteArray, info: ByteArray): AESSymmetricKey =
    AESSymmetricKey.decodeKey(HKDF.SHA256.derive(ikm, salt, info, KEY_SIZE))

internal suspend fun keyringKey(root: ByteArray, accountId: ByteArray, rootGeneration: Int): AESSymmetricKey =
    hkdf(root, ByteArray(0), pae(utf8("social/login/v2/keyring-key"), accountId, i64(rootGeneration.toLong())))

internal fun keyringAad(accountId: ByteArray, revision: Long, rootGeneration: Int): ByteArray =
    pae(utf8("social/login/v2/keyring"), accountId, i64(revision), i64(rootGeneration.toLong()), i64(FORMAT_VERSION.toLong()))

internal suspend fun platformSecretKek(secret: ByteArray, accountId: ByteArray, unlockId: ByteArray, rootGeneration: Int): AESSymmetricKey =
    hkdf(secret, ByteArray(0), pae(utf8("social/login/v2/kek/platform-secret"), accountId, unlockId, i64(rootGeneration.toLong())))

internal suspend fun passkeyPrfKek(
    prf: PrfOutput,
    accountId: ByteArray,
    credentialId: ByteArray,
    unlockId: ByteArray,
    rootGeneration: Int,
): AESSymmetricKey = hkdf(
    prf.value,
    ByteArray(0),
    pae(utf8("social/login/v2/kek/passkey-prf"), accountId, credentialId, unlockId, i64(rootGeneration.toLong())),
)

/** The recovery code's secret (§2.3): 16 random bytes, 128 bits. */
internal const val RECOVERY_SECRET_SIZE = 16

/** The id the server finds the recovery code's account by. Independent of [recoveryCodeKek] (another HKDF label). */
internal suspend fun recoveryLookupId(secret: ByteArray): ByteArray =
    HKDF.SHA256.derive(secret, ByteArray(0), pae(utf8("social/login/v2/recovery-code/lookup-id")), KEY_SIZE)

internal suspend fun recoveryCodeKek(secret: ByteArray, accountId: ByteArray, unlockId: ByteArray, rootGeneration: Int): AESSymmetricKey =
    hkdf(secret, ByteArray(0), pae(utf8("social/login/v2/kek/recovery-code"), accountId, unlockId, i64(rootGeneration.toLong())))

/** Crockford base32: no I, L, O or U, so the code survives being read aloud and retyped. */
private const val CROCKFORD = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
private const val SECRET_SYMBOLS = 26
private const val CHECKSUM_BITS = 10
private const val CODE_GROUP = 4

/**
 * The code the user writes down: the secret as 26 base32 symbols (its last two bits zero), then a
 * 10-bit checksum as two more, in seven groups of four, e.g. `7K3M-…-Q2`. The checksum catches a
 * mistyped code locally (all but 1 in 1024) before any request is made.
 */
internal suspend fun encodeRecoveryCode(secret: ByteArray): String {
    require(secret.size == RECOVERY_SECRET_SIZE) { "a recovery secret is $RECOVERY_SECRET_SIZE bytes" }
    val checksum = recoveryChecksum(secret)
    val symbols = base32(secret) + CROCKFORD[checksum shr 5] + CROCKFORD[checksum and 31]
    return symbols.chunked(CODE_GROUP).joinToString("-")
}

/**
 * The secret in a typed recovery code, or null if it is malformed or its checksum fails. Case,
 * hyphens and spaces are ignored, and O, I and L are read as 0, 1 and 1.
 */
internal suspend fun decodeRecoveryCode(code: String): ByteArray? {
    val values = ArrayList<Int>(SECRET_SYMBOLS + 2)
    for (char in code) {
        if (char == '-' || char.isWhitespace()) continue
        val symbol = when (val upper = char.uppercaseChar()) {
            'O' -> '0'
            'I', 'L' -> '1'
            else -> upper
        }
        values += CROCKFORD.indexOf(symbol).takeIf { it >= 0 } ?: return null
    }
    if (values.size != SECRET_SYMBOLS + 2) return null
    val secret = ByteArray(RECOVERY_SECRET_SIZE)
    var buffer = 0
    var bits = 0
    var index = 0
    for (value in values.subList(0, SECRET_SYMBOLS)) {
        buffer = (buffer shl 5) or value
        bits += 5
        if (bits >= 8) {
            bits -= 8
            secret[index++] = (buffer shr bits).toByte()
        }
        buffer = buffer and ((1 shl bits) - 1)
    }
    val checksum = (values[SECRET_SYMBOLS] shl 5) or values[SECRET_SYMBOLS + 1]
    if (buffer != 0 || checksum != recoveryChecksum(secret)) {
        secret.fill(0)
        return null
    }
    return secret
}

/** The top 10 bits of SHA-256(PAE("social/login/v2/recovery-code/checksum", secret)). */
private suspend fun recoveryChecksum(secret: ByteArray): Int {
    val digest = SHA256.digest(pae(utf8("social/login/v2/recovery-code/checksum"), secret))
    return ((digest[0].toInt() and 0xff) shl 2) or ((digest[1].toInt() and 0xff) ushr (16 - CHECKSUM_BITS))
}

private fun base32(bytes: ByteArray): String = buildString {
    var buffer = 0
    var bits = 0
    for (byte in bytes) {
        buffer = (buffer shl 8) or (byte.toInt() and 0xff)
        bits += 8
        while (bits >= 5) {
            bits -= 5
            append(CROCKFORD[(buffer shr bits) and 31])
        }
        buffer = buffer and ((1 shl bits) - 1)
    }
    if (bits > 0) append(CROCKFORD[(buffer shl (5 - bits)) and 31])
}

internal fun wrapperAad(accountId: ByteArray, unlockId: ByteArray, kind: UnlockKind, rootGeneration: Int): ByteArray =
    pae(
        utf8("social/login/v2/root-wrapper"), accountId, unlockId, i64(kind.value.toLong()),
        i64(rootGeneration.toLong()), i64(FORMAT_VERSION.toLong()),
    )

/** Encrypt [keyring] under the root at [revision]. */
internal suspend fun sealKeyring(
    root: ByteArray,
    accountId: ByteArray,
    revision: Long,
    rootGeneration: Int,
    keyring: Keyring,
): KeyringEnvelope = KeyringEnvelope(
    revision = revision,
    rootGeneration = rootGeneration,
    formatVersion = FORMAT_VERSION,
    ciphertext = AES.GCM.encrypt(
        keyringKey(root, accountId, rootGeneration),
        keyring.toByteArray(),
        keyringAad(accountId, revision, rootGeneration),
    ),
)

/** Decrypt [envelope]; null on any failure (wrong root, account, revision, generation or tampering). */
internal suspend fun openKeyring(root: ByteArray, accountId: ByteArray, envelope: KeyringEnvelope): Keyring? {
    if (envelope.formatVersion != FORMAT_VERSION) return null
    return attempt {
        val plaintext = AES.GCM.decrypt(
            keyringKey(root, accountId, envelope.rootGeneration),
            envelope.ciphertext,
            keyringAad(accountId, envelope.revision, envelope.rootGeneration),
        )
        Keyring.fromByteArray(plaintext)
    }
}

/** Wrap [root] for one unlock route. */
internal suspend fun wrapRoot(
    kek: AESSymmetricKey,
    accountId: ByteArray,
    unlockId: ByteArray,
    kind: UnlockKind,
    rootGeneration: Int,
    root: ByteArray,
    kekHint: ByteArray = ByteArray(0),
): RootWrapper = RootWrapper(
    unlockId = unlockId,
    kind = kind,
    rootGeneration = rootGeneration,
    formatVersion = FORMAT_VERSION,
    kekHint = kekHint,
    ciphertext = AES.GCM.encrypt(kek, root, wrapperAad(accountId, unlockId, kind, rootGeneration)),
)

/** Unwrap a root; null on any failure. The AAD is rebuilt from the wrapper and [accountId], never trusted as given. */
internal suspend fun unwrapRoot(kek: AESSymmetricKey, accountId: ByteArray, wrapper: RootWrapper): ByteArray? {
    if (wrapper.formatVersion != FORMAT_VERSION || wrapper.ciphertext.size != WRAPPED_ROOT_SIZE) return null
    return attempt {
        AES.GCM.decrypt(kek, wrapper.ciphertext, wrapperAad(accountId, wrapper.unlockId, wrapper.kind, wrapper.rootGeneration))
    }?.takeIf { it.size == ROOT_SIZE }
}

@Suppress("TooGenericExceptionCaught") // AEAD failures differ by target (JS rejects with a plain Error); every one is a failed unlock.
private suspend fun <T> attempt(block: suspend () -> T): T? = try {
    block()
} catch (cancelled: CancellationException) {
    throw cancelled
} catch (_: Throwable) {
    null
}

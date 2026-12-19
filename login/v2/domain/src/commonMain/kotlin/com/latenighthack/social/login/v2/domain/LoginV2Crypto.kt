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

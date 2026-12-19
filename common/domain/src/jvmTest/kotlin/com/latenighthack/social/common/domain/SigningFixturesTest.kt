@file:Suppress("TooGenericExceptionCaught")

package com.latenighthack.social.common.domain

import com.latenighthack.ktcrypto.ECDH
import com.latenighthack.ktcrypto.Secp256r1
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.Secp256r1PrivateKey
import com.latenighthack.ktcrypto.Secp256r1PublicKey
import com.latenighthack.ktcrypto.SHA256
import com.latenighthack.ktcrypto.decode
import com.latenighthack.ktcrypto.digest
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.fromPrivateKey
import com.latenighthack.social.common.v1.SealedEnvelope
import com.latenighthack.social.common.v1.SignedContent
import com.latenighthack.social.common.v1.fromByteArray
import com.latenighthack.social.common.v1.toByteArray
import kotlinx.coroutines.test.runTest
import java.io.File
import java.math.BigInteger
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

/**
 * Golden fixtures shared with Go (go/internal/signing/testdata). Four files:
 *  - kotlin_signed.json / kotlin_sealed.json: produced by THIS test (when SOCIAL_WRITE_FIXTURES=1)
 *    and verified by Go.
 *  - go_signed.json / go_sealed.json: produced by the Go tests (SOCIAL_WRITE_FIXTURES=1 go test)
 *    and verified here.
 * Both sides run all four files in normal mode. Signatures are randomized, so the files are only
 * regenerated on request; ordinary runs only read them.
 */
class SigningFixturesTest {
    private val testdata: File = run {
        var dir: File? = File(System.getProperty("user.dir")).absoluteFile
        while (dir != null && !File(dir, "go/internal/signing/testdata").isDirectory) dir = dir.parentFile
        File(requireNotNull(dir) { "cannot find go/internal/signing/testdata above ${System.getProperty("user.dir")}" }, "go/internal/signing/testdata")
    }
    private val writing = System.getenv("SOCIAL_WRITE_FIXTURES") == "1"

    private val labels = listOf(1L, 2L, 3L, 4L, 5L, 6L)
    private val n = BigInteger("ffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551", 16)

    private suspend fun keyOf(seed: Int): Secp256r1KeyPair {
        val raw = ByteArray(32) { (seed * 31 + it + 1).toByte() }
        raw[0] = 0x11 // keep the scalar well below the group order
        return requireNotNull(Secp256r1KeyPair.fromPrivateKey(raw))
    }

    // ---- the transcript as described by signing.proto; copied here (the production one is private)
    // so ladders, which production code cannot yet produce, can be built and checked.
    private fun be(v: Long) = ByteArray(8) { (v ushr (56 - 8 * it)).toByte() }
    private fun transcript(label: Long, content: ByteArray, prev: ByteArray): ByteArray =
        listOf(be(label), content, prev).fold(ByteArray(0)) { acc, f -> acc + be(f.size.toLong()) + f }

    private suspend fun hintOf(key: Secp256r1PublicKey) = SHA256.digest(key.encode()).copyOf(SIGNER_KEY_HASH_LENGTH)

    private suspend fun ladder(keys: List<Secp256r1KeyPair>, label: Long, content: ByteArray): SignedContent {
        var prev = ByteArray(0)
        val sigs = mutableListOf<SignedContent.Signature>()
        for (k in keys) {
            val s = k.privateKey.sign(transcript(label, content, prev))
            sigs += SignedContent.Signature(signerKeyHash = hintOf(k.publicKey), signature = s)
            prev = s
        }
        return SignedContent { this.content = content; signatures = sigs }
    }

    // ---- fixture checker: what Kotlin does with a vector -------------------------------------
    private suspend fun kotlinVerdict(v: Map<String, Any?>): Boolean {
        val label = v["label"] as Long
        val keys = (v["public_keys_hex"] as List<*>).map { Secp256r1PublicKey.decode(unhex(it as String)) }
        val sc = try { SignedContent.fromByteArray(unhex(v["signed_content_hex"] as String)) } catch (e: Exception) { return false }
        return when (v["mode"]) {
            "single" -> verify(sc, label, keys.single())
            "ladder" -> {
                // Production verify() is single-signer only; ladders are checked rung by rung.
                if (sc.signatures.size != keys.size) return false
                var prev = ByteArray(0)
                for ((i, sig) in sc.signatures.withIndex()) {
                    if (!sig.signerKeyHash.contentEquals(hintOf(keys[i]))) return false
                    val ok = try { keys[i].verify(transcript(label, sc.content, prev), sig.signature) } catch (e: Exception) { false }
                    if (!ok) return false
                    prev = sig.signature
                }
                true
            }
            else -> error("mode ${v["mode"]}")
        }
    }

    private fun vec(name: String, mode: String, label: Long, sc: ByteArray, expect: Boolean, note: String, hex: List<String>) =
        mapOf("name" to name, "mode" to mode, "label" to label, "public_keys_hex" to hex, "signed_content_hex" to hex(sc), "expect" to expect, "note" to note)

    @Suppress("LongMethod")
    private suspend fun buildSigned(): List<Map<String, Any?>> {
        val alice = keyOf(1); val bob = keyOf(2); val carol = keyOf(3)
        val out = mutableListOf<Map<String, Any?>>()
        suspend fun add(name: String, mode: String, label: Long, keys: List<Secp256r1KeyPair>, sc: SignedContent, expect: Boolean, note: String = "", raw: ByteArray? = null, kotlinAccepts: Boolean? = null) {
            val bytes = raw ?: sc.toByteArray()
            val vector = vec(name, mode, label, bytes, expect, note, keys.map { hex(it.publicKey.encode()) })
            assertEquals(kotlinAccepts ?: expect, kotlinVerdict(vector), "Kotlin verdict for $name")
            out += if (kotlinAccepts == null) vector else vector + ("kotlin_accepts" to kotlinAccepts)
        }
        for (l in labels) {
            val content = "label $l content \u00e9\u0000\u00ff".encodeToByteArray()
            add("single_label_$l", "single", l, listOf(alice), sign(alice, l, content), true)
            add("single_empty_content_label_$l", "single", l, listOf(alice), sign(alice, l, ByteArray(0)), true, "content omitted on the wire")
            add("ladder2_label_$l", "ladder", l, listOf(alice, bob), ladder(listOf(alice, bob), l, content), true)
            add("ladder3_label_$l", "ladder", l, listOf(alice, bob, carol), ladder(listOf(alice, bob, carol), l, content), true)
            add("ladder2_empty_content_label_$l", "ladder", l, listOf(alice, bob), ladder(listOf(alice, bob), l, ByteArray(0)), true)
        }
        val content = "negative cases".encodeToByteArray()
        val good = sign(alice, 3, content)
        val sig = good.signatures.single()
        fun withSig(s: SignedContent.Signature) = SignedContent { this.content = content; signatures = listOf(s) }
        val flipped = sig.signature.copyOf().also { it[10] = (it[10].toInt() xor 1).toByte() }
        add("bad_signature_bitflip", "single", 3, listOf(alice), withSig(SignedContent.Signature(sig.signerKeyHash, flipped)), false)
        add("tampered_content", "single", 3, listOf(alice), SignedContent { this.content = "other".encodeToByteArray(); signatures = good.signatures }, false)
        add("wrong_label", "single", 4, listOf(alice), good, false, "signed under label 3, verified under 4")
        add("wrong_key", "single", 3, listOf(bob), good, false, "hash hint and signature both belong to alice")
        add("wrong_key_matching_hint", "single", 3, listOf(bob), withSig(SignedContent.Signature(hintOf(bob.publicKey), sig.signature)), false, "hint matches the expected key but the signature is alice's")
        add("wrong_hash_hint", "single", 3, listOf(alice), withSig(SignedContent.Signature(hintOf(bob.publicKey), sig.signature)), false, "valid signature, hint of another key")
        add("hint_truncated_to_8", "single", 3, listOf(alice), withSig(SignedContent.Signature(sig.signerKeyHash.copyOf(8), sig.signature)), false)
        add("hint_omitted", "single", 3, listOf(alice), withSig(SignedContent.Signature(ByteArray(0), sig.signature)), false)
        add("signature_omitted", "single", 3, listOf(alice), withSig(SignedContent.Signature(sig.signerKeyHash, ByteArray(0))), false)
        add("signature_truncated_63", "single", 3, listOf(alice), withSig(SignedContent.Signature(sig.signerKeyHash, sig.signature.copyOf(63))), false)
        add("signature_extended_65", "single", 3, listOf(alice), withSig(SignedContent.Signature(sig.signerKeyHash, sig.signature + byteArrayOf(0))), false,
            "Kotlin ignores trailing signature bytes; Go requires exactly 64", kotlinAccepts = true)
        add("no_signatures", "single", 3, listOf(alice), SignedContent { this.content = content }, false)
        add("two_signatures_in_single_mode", "single", 3, listOf(alice), ladder(listOf(alice, bob), 3, content), false, "single-signer verify rejects ladders")
        val wire = good.toByteArray()
        add("truncated_proto", "single", 3, listOf(alice), good, false, "serialized envelope cut short", wire.copyOf(wire.size - 5))
        add("empty_proto", "single", 3, listOf(alice), good, false, "no bytes at all", ByteArray(0))
        // high-S: s' = n - s is a mathematically valid second signature; Kotlin 0.0.9 (BouncyCastle) does not reject it.
        val s = BigInteger(1, sig.signature.copyOfRange(32, 64))
        val highS = sig.signature.copyOfRange(0, 32) + (n - s).toByteArray32()
        add("high_s_accepted", "single", 3, listOf(alice), withSig(SignedContent.Signature(sig.signerKeyHash, highS)), true, "Kotlin does not enforce low-S; Go must accept for parity")
        val lad = ladder(listOf(alice, bob), 3, content)
        val l0 = lad.signatures[0]; val l1 = lad.signatures[1]
        add("ladder_wrong_order", "ladder", 3, listOf(bob, alice), SignedContent { this.content = content; signatures = listOf(l1, l0) }, false)
        add("ladder_first_stripped", "ladder", 3, listOf(bob), SignedContent { this.content = content; signatures = listOf(l1) }, false, "second signature folds in the first")
        add("ladder_last_stripped", "ladder", 3, listOf(alice, bob), SignedContent { this.content = content; signatures = listOf(l0) }, false, "signature count differs from keys")
        add("ladder_independent_signatures", "ladder", 3, listOf(alice, bob), SignedContent { this.content = content; signatures = listOf(l0, sign(bob, 3, content).signatures.single()) }, false, "second signature does not fold in the first")
        add("ladder_wrong_second_key", "ladder", 3, listOf(alice, carol), lad, false)
        add("ladder_tampered_first", "ladder", 3, listOf(alice, bob), SignedContent { this.content = content; signatures = listOf(SignedContent.Signature(l0.signerKeyHash, flipped), l1) }, false)
        return out
    }

    private fun BigInteger.toByteArray32(): ByteArray = toByteArray().let { b -> ByteArray(32).also { b.copyInto(it, 32 - minOf(32, b.size), maxOf(0, b.size - 32)) } }

    // ---- sealing ------------------------------------------------------------------------------
    private suspend fun kotlinUnseal(v: Map<String, Any?>): ByteArray? {
        return try {
            val priv = requireNotNull(Secp256r1KeyPair.fromPrivateKey(unhex(v["recipient_private_hex"] as String)))
            val eph = Secp256r1PublicKey.decode(unhex(v["ephemeral_public_key_hex"] as String))
            val secret = Secp256r1.ECDH.sharedSecret(priv.privateKey, eph)
            Sealing.unsealWith(secret, SealedEnvelope(unhex(v["ephemeral_public_key_hex"] as String), unhex(v["wrapped_key_hex"] as String), unhex(v["ciphertext_hex"] as String)))
        } catch (e: Exception) { null }
    }

    private suspend fun checkSealed(v: Map<String, Any?>) {
        val got = kotlinUnseal(v)
        val name = v["name"]
        if (v["expect_ok"] as Boolean) assertEquals(v["payload_hex"], got?.let { hex(it) }, "unseal $name") else assertEquals(null, got, "unseal $name must fail")
    }

    private suspend fun buildSealed(): List<Map<String, Any?>> {
        val recipient = keyOf(4); val other = keyOf(5)
        val out = mutableListOf<Map<String, Any?>>()
        suspend fun add(name: String, payload: ByteArray, env: SealedEnvelope, who: Secp256r1KeyPair, ok: Boolean) {
            val v = mapOf("name" to name, "recipient_private_hex" to hex(who.privateKey.encode()), "recipient_public_hex" to hex(who.publicKey.encode()),
                "payload_hex" to hex(payload), "ephemeral_public_key_hex" to hex(env.ephemeralPublicKey), "wrapped_key_hex" to hex(env.wrappedKey),
                "ciphertext_hex" to hex(env.ciphertext), "expect_ok" to ok)
            checkSealed(v); out += v
        }
        val payload = "secret room key \u00e9".encodeToByteArray()
        val env = Sealing.seal(recipient.publicKey.encode(), payload)
        add("seal_short", payload, env, recipient, true)
        val empty = Sealing.seal(recipient.publicKey.encode(), ByteArray(0))
        add("seal_empty_payload", ByteArray(0), empty, recipient, true)
        val big = ByteArray(4096) { (it * 7).toByte() }
        add("seal_4k", big, Sealing.seal(recipient.publicKey.encode(), big), recipient, true)
        add("wrong_recipient", payload, env, other, false)
        add("tampered_ciphertext", payload, SealedEnvelope(env.ephemeralPublicKey, env.wrappedKey, env.ciphertext.copyOf().also { it[14] = (it[14].toInt() xor 1).toByte() }), recipient, false)
        add("tampered_wrapped_key", payload, SealedEnvelope(env.ephemeralPublicKey, env.wrappedKey.copyOf().also { it[14] = (it[14].toInt() xor 1).toByte() }, env.ciphertext), recipient, false)
        add("truncated_wrapped_key", payload, SealedEnvelope(env.ephemeralPublicKey, env.wrappedKey.copyOf(10), env.ciphertext), recipient, false)
        add("truncated_ciphertext", payload, SealedEnvelope(env.ephemeralPublicKey, env.wrappedKey, env.ciphertext.copyOf(env.ciphertext.size - 1)), recipient, false)
        add("empty_ciphertext", payload, SealedEnvelope(env.ephemeralPublicKey, env.wrappedKey, ByteArray(0)), recipient, false)
        add("ephemeral_key_garbage", payload, SealedEnvelope(ByteArray(33) { 2 }, env.wrappedKey, env.ciphertext), recipient, false)
        add("ephemeral_key_omitted", payload, SealedEnvelope(ByteArray(0), env.wrappedKey, env.ciphertext), recipient, false)
        add("swapped_fields", payload, SealedEnvelope(env.ephemeralPublicKey, env.ciphertext, env.wrappedKey), recipient, false)
        return out
    }

    // ---- tests ---------------------------------------------------------------------------------
    @Test
    fun emitKotlinFixtures() = runTest {
        if (!writing) return@runTest
        File(testdata, "kotlin_signed.json").writeText(MiniJson.write(mapOf("version" to 1L, "vectors" to buildSigned())) + "\n")
        File(testdata, "kotlin_sealed.json").writeText(MiniJson.write(mapOf("version" to 1L, "vectors" to buildSealed())) + "\n")
    }

    private fun load(name: String): List<Map<String, Any?>> {
        val f = File(testdata, name)
        assertTrue(f.isFile, "missing fixture $name (generate with SOCIAL_WRITE_FIXTURES=1)")
        @Suppress("UNCHECKED_CAST")
        return (MiniJson.parse(f.readText()) as Map<String, Any?>)["vectors"] as List<Map<String, Any?>>
    }

    @Test fun kotlinSignedFixturesVerifyInKotlin() = runTest { verifyAll("kotlin_signed.json") }
    @Test fun goSignedFixturesVerifyInKotlin() = runTest { verifyAll("go_signed.json") }
    @Test fun kotlinSealedFixturesOpenInKotlin() = runTest { load("kotlin_sealed.json").forEach { checkSealed(it) } }
    @Test fun goSealedFixturesOpenInKotlin() = runTest { load("go_sealed.json").forEach { checkSealed(it) } }

    private suspend fun verifyAll(file: String) {
        val vectors = load(file)
        assertTrue(vectors.isNotEmpty())
        for (v in vectors) assertEquals((v["kotlin_accepts"] ?: v["expect"]) as Boolean, kotlinVerdict(v), "$file ${v["name"]}")
    }

    @Test fun highSAcceptedByProductionVerify() = runTest {
        // Documents the surprise directly against production verify().
        val key = keyOf(9)
        val signed = sign(key, 3, "x".encodeToByteArray())
        val sig = signed.signatures.single()
        val s = BigInteger(1, sig.signature.copyOfRange(32, 64))
        val high = SignedContent { content = signed.content; signatures = listOf(SignedContent.Signature(sig.signerKeyHash, sig.signature.copyOfRange(0, 32) + (n - s).toByteArray32())) }
        assertTrue(verify(high, 3, key.publicKey))
        assertFalse(verify(high, 4, key.publicKey))
    }
}

internal fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
internal fun unhex(s: String) = ByteArray(s.length / 2) { s.substring(2 * it, 2 * it + 2).toInt(16).toByte() }

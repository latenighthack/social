package com.latenighthack.social.rooms.service

import com.latenighthack.ktcrypto.ECDH
import com.latenighthack.ktcrypto.Secp256r1
import com.latenighthack.ktcrypto.Secp256r1KeyPair
import com.latenighthack.ktcrypto.Secp256r1PublicKey
import com.latenighthack.ktcrypto.decode
import com.latenighthack.ktcrypto.encode
import com.latenighthack.ktcrypto.fromPrivateKey
import com.latenighthack.ktcrypto.generate
import com.latenighthack.ktstore.Database
import com.latenighthack.ktstore.InMemoryStoreDelegate
import com.latenighthack.ktstore.Store
import com.latenighthack.lockers.common.RoomKeying
import com.latenighthack.social.common.domain.Sealing
import com.latenighthack.social.common.v1.SealedEnvelope
import com.latenighthack.social.rooms.v1.Invite
import com.latenighthack.social.rooms.v1.InviteCodeRecord
import com.latenighthack.social.rooms.v1.InviteCodeSecret
import com.latenighthack.social.rooms.v1.RoomKind
import com.latenighthack.social.rooms.v1.fromByteArray
import com.latenighthack.social.rooms.v1.toByteArray
import kotlinx.coroutines.test.runTest
import java.io.File
import java.security.MessageDigest
import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertTrue

/**
 * Golden vectors shared with the Go port (`go/internal/rooms/testdata`). Kotlin produces
 * `kotlin_vectors.json` (sealed envelope + encrypted invite-code records) which Go must open; Go
 * produces `go_vectors.json` which Kotlin must open. Set ROOMS_WRITE_VECTORS=true to regenerate
 * `kotlin_vectors.json`; without it the committed file is only verified.
 */
class GoParityVectorsTest {
    private val testdata: File = generateSequence(File("").absoluteFile) { it.parentFile }
        .map { File(it, "go/internal/rooms/testdata") }
        .first { it.isDirectory }

    private fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
    private fun unhex(s: String) = ByteArray(s.length / 2) { s.substring(it * 2, it * 2 + 2).toInt(16).toByte() }
    private fun parse(file: File): Map<String, String> =
        Regex("\"([a-z_0-9]+)\":\\s*\"([^\"]*)\"").findAll(file.readText()).associate { it.groupValues[1] to it.groupValues[2] }
    private fun write(file: File, values: Map<String, String>) =
        file.writeText(values.entries.joinToString(",\n", "{\n", "\n}\n") { "  \"${it.key}\": \"${it.value}\"" })

    private class RawRows(database: Database) : Store<InviteCodeRecord>(database, InviteCodeDefinitionV1) {
        suspend fun put(r: InviteCodeRecord) = save(r)
        suspend fun find(id: ByteArray) = get(InviteCodeDefinitionV1.lookup.eq(id))
    }

    private suspend fun openStore(masterKey: ByteArray): Pair<Database, DurableInviteCodeStore> {
        val db = Database(RoomsServiceStorage.configuration("vectors"), InMemoryStoreDelegate())
        db.open()
        val store = DurableInviteCodeStore(db, masterKey)
        store.prepare()
        return db to store
    }

    private suspend fun unseal(v: Map<String, String>, prefix: String): ByteArray {
        val priv = Secp256r1KeyPair.fromPrivateKey(unhex(v.getValue("recipient_private_key")))!!.privateKey
        val envelope = SealedEnvelope(
            ephemeralPublicKey = unhex(v.getValue("${prefix}ephemeral_public_key")),
            wrappedKey = unhex(v.getValue("${prefix}wrapped_key")),
            ciphertext = unhex(v.getValue("${prefix}ciphertext")),
        )
        val shared = Secp256r1.ECDH.sharedSecret(priv, Secp256r1PublicKey.decode(envelope.ephemeralPublicKey))
        return assertNotNull(Sealing.unsealWith(shared, envelope))
    }

    @Test fun kotlinVectors() = runTest {
        val file = File(testdata, "kotlin_vectors.json")
        if (System.getenv("ROOMS_WRITE_VECTORS") == "true") {
            val group = Secp256r1KeyPair.generate()
            val groupPrivate = group.privateKey.encode()
            val roomId = RoomKeying.publicKeyed(group.publicKey.encode()).rawValue
            val recipient = Secp256r1KeyPair.generate()
            val invite = Invite { kind = RoomKind.ROOM_KIND_GROUP; this.roomId = roomId; groupPrivateKey = groupPrivate }.toByteArray()
            val sealed = Sealing.seal(recipient.publicKey.encode(), invite)
            val masterKey = ByteArray(32) { (it + 1).toByte() }
            val code = ByteArray(32) { (it * 3 + 1).toByte() }
            val allowed = Secp256r1KeyPair.generate().publicKey.encode()
            val (db, store) = openStore(masterKey)
            store.put(code, StoredInviteCode(roomId, groupPrivate, 4102444800000L, 3, allowed))
            val lookup = MessageDigest.getInstance("SHA-256").digest(code)
            val fresh = RawRows(db).find(lookup)!!.ciphertext
            assertTrue(store.consumeUse(code))
            val afterUse = RawRows(db).find(lookup)!!.ciphertext
            db.close()
            write(file, linkedMapOf(
                "group_private_key" to hex(groupPrivate),
                "group_public_key" to hex(group.publicKey.encode()),
                "room_id" to hex(roomId),
                "recipient_private_key" to hex(recipient.privateKey.encode()),
                "recipient_public_key" to hex(recipient.publicKey.encode()),
                "payload" to hex(invite),
                "sealed_ephemeral_public_key" to hex(sealed.ephemeralPublicKey),
                "sealed_wrapped_key" to hex(sealed.wrappedKey),
                "sealed_ciphertext" to hex(sealed.ciphertext),
                "master_key" to hex(masterKey),
                "code" to hex(code),
                "lookup_key" to hex(lookup),
                "expiry_millis" to "4102444800000",
                "max_uses" to "3",
                "allowed_profile_id" to hex(allowed),
                "record_fresh" to hex(fresh),
                "record_after_one_use" to hex(afterUse),
            ))
        }
        // The committed file must still open with Kotlin.
        val v = parse(file)
        assertContentEquals(unhex(v.getValue("payload")), unseal(v, "sealed_"))
        val (db, store) = openStore(unhex(v.getValue("master_key")))
        RawRows(db).put(InviteCodeRecord(unhex(v.getValue("lookup_key")), unhex(v.getValue("record_after_one_use"))))
        val got = assertNotNull(store.get(unhex(v.getValue("code"))))
        assertContentEquals(unhex(v.getValue("room_id")), got.roomId)
        assertTrue(store.consumeUse(unhex(v.getValue("code"))))
        assertTrue(store.consumeUse(unhex(v.getValue("code"))))
        assertFalse(store.consumeUse(unhex(v.getValue("code"))))
        db.close()
    }

    @Test fun kotlinOpensGoVectors() = runTest {
        val v = parse(File(testdata, "go_vectors.json"))
        // Go-sealed envelope opens in Kotlin and carries the Go-built invite.
        val payload = unseal(v, "sealed_")
        assertContentEquals(unhex(v.getValue("payload")), payload)
        val invite = Invite.fromByteArray(payload)
        assertEquals(RoomKind.ROOM_KIND_GROUP, invite.kind)
        assertContentEquals(unhex(v.getValue("room_id")), invite.roomId)
        assertContentEquals(unhex(v.getValue("group_private_key")), invite.groupPrivateKey)
        // Go derives the same room id Kotlin does.
        val pair = Secp256r1KeyPair.fromPrivateKey(unhex(v.getValue("group_private_key")))!!
        assertContentEquals(unhex(v.getValue("room_id")), RoomKeying.publicKeyed(pair.publicKey.encode()).rawValue)
        // Go-encrypted records decrypt in Kotlin's DurableInviteCodeStore, at both remaining-use levels.
        val code = unhex(v.getValue("code"))
        val maxUses = v.getValue("max_uses").toLong()
        for ((field, uses) in listOf("record_fresh" to maxUses, "record_after_one_use" to maxUses - 1)) {
            val (db, store) = openStore(unhex(v.getValue("master_key")))
            RawRows(db).put(InviteCodeRecord(unhex(v.getValue("lookup_key")), unhex(v.getValue(field))))
            val got = assertNotNull(store.get(code))
            assertContentEquals(unhex(v.getValue("room_id")), got.roomId)
            assertContentEquals(unhex(v.getValue("group_private_key")), got.groupPrivateKey)
            assertEquals(v.getValue("expiry_millis").toLong(), got.expiryMillis)
            assertEquals(maxUses, got.maxUses)
            assertContentEquals(unhex(v.getValue("allowed_profile_id")), got.allowedProfileId)
            repeat(uses.toInt()) { assertTrue(store.consumeUse(code), "$field use $it") }
            assertFalse(store.consumeUse(code), "$field exhausted")
            db.close()
        }
        // A wrong master key must not open it.
        val (db, store) = openStore(ByteArray(32) { 9 })
        RawRows(db).put(InviteCodeRecord(unhex(v.getValue("lookup_key")), unhex(v.getValue("record_fresh"))))
        val failed = runCatching { store.get(code) }.isFailure
        assertTrue(failed)
        db.close()
    }
}

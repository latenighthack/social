package com.latenighthack.social.avatars.domain

/** Synthetic images carrying private metadata, and the same images without it. */
internal object TestImages {
    private fun bytes(vararg values: Int) = ByteArray(values.size) { values[it].toByte() }
    private fun segment(marker: Int, payload: ByteArray) =
        bytes(0xFF, marker, (payload.size + 2) shr 8, (payload.size + 2) and 0xFF) + payload

    const val SECRET = "GPS 37.7749 N 122.4194 W"

    private val jfif = segment(0xE0, "JFIF\u0000\u0001\u0001\u0000\u0000\u0001\u0000\u0001\u0000\u0000".encodeToByteArray())
    private val exif = segment(0xE1, "Exif\u0000\u0000$SECRET".encodeToByteArray())
    private val comment = segment(0xFE, "taken at home: $SECRET".encodeToByteArray())
    private val quantization = segment(0xDB, ByteArray(65) { it.toByte() })

    /** A JPEG whose scan data is [seed]-dependent, with EXIF and a comment. */
    fun jpeg(seed: Int): Pair<ByteArray, ByteArray> {
        val scan = segment(0xDA, bytes(1, 1, 0, 0, 63, 0)) + ByteArray(2048) { ((it * 13 + seed) % 255).toByte() } + bytes(0xFF, 0xD9)
        val soi = bytes(0xFF, 0xD8)
        return (soi + jfif + exif + comment + quantization + scan) to (soi + jfif + quantization + scan)
    }

    private fun chunk(type: String, data: ByteArray) =
        bytes(data.size ushr 24, (data.size ushr 16) and 0xFF, (data.size ushr 8) and 0xFF, data.size and 0xFF) +
            type.encodeToByteArray() + data + bytes(0, 0, 0, 0)

    /** A PNG with a text chunk and an EXIF chunk. */
    fun png(seed: Int): Pair<ByteArray, ByteArray> {
        val signature = bytes(0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A)
        val header = chunk("IHDR", bytes(0, 0, 0, 8, 0, 0, 0, 8, 8, 2, 0, 0, 0))
        val data = chunk("IDAT", ByteArray(512) { ((it + seed) % 251).toByte() })
        val end = chunk("IEND", ByteArray(0))
        val text = chunk("tEXt", "Location\u0000$SECRET".encodeToByteArray())
        val exif = chunk("eXIf", "MM\u0000*$SECRET".encodeToByteArray())
        return (signature + header + text + data + exif + end) to (signature + header + data + end)
    }
}

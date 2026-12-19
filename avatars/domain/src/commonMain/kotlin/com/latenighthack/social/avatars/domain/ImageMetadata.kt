package com.latenighthack.social.avatars.domain

/**
 * Removes private metadata from an image before it is encrypted. Pure byte surgery, so it behaves
 * the same on every platform: JPEG drops EXIF/XMP (APP1), IPTC (APP13), comments and the other
 * application segments except JFIF (APP0), ICC colour profiles (APP2) and Adobe (APP14); PNG keeps
 * only the chunks needed to render. Orientation stored in EXIF is dropped with it, so platform code
 * applies it when it renders the variants. Other formats are rejected.
 */
internal object ImageMetadata {
    fun strip(mimeType: String, bytes: ByteArray): ByteArray = when (mimeType.substringBefore(';').trim().lowercase()) {
        "image/jpeg" -> stripJpeg(bytes)
        "image/png" -> stripPng(bytes)
        else -> throw IllegalArgumentException("avatar variants must be image/jpeg or image/png")
    }

    private val KEPT_JPEG_APP = setOf(0xE0, 0xE2, 0xEE)
    private const val FILL = 0xFF
    private const val SOS = 0xDA
    private const val EOI = 0xD9
    private const val COM = 0xFE

    private fun stripJpeg(bytes: ByteArray): ByteArray {
        require(bytes.size >= 4 && u8(bytes, 0) == 0xFF && u8(bytes, 1) == 0xD8) { "not a JPEG" }
        val out = ArrayList<Byte>(bytes.size)
        out.add(bytes[0]); out.add(bytes[1])
        var i = 2
        while (i < bytes.size) {
            require(u8(bytes, i) == 0xFF && i + 1 < bytes.size) { "malformed JPEG" }
            val marker = u8(bytes, i + 1)
            val end = jpegSegmentEnd(bytes, i, marker)
            if (keepJpegSegment(marker)) for (j in i until end) out.add(bytes[j])
            if (marker == SOS || marker == EOI) break
            i = end
        }
        return out.toByteArray()
    }

    /** End of the segment at [i]: entropy-coded scan data runs to the end and holds no metadata. */
    private fun jpegSegmentEnd(bytes: ByteArray, i: Int, marker: Int): Int = when {
        marker == FILL -> i + 1
        marker == 0x01 || marker in 0xD0..EOI -> i + 2 // standalone markers carry no length
        marker == SOS -> bytes.size
        else -> {
            require(i + 3 < bytes.size) { "malformed JPEG" }
            val length = (u8(bytes, i + 2) shl 8) or u8(bytes, i + 3)
            require(length >= 2 && i + 2 + length <= bytes.size) { "malformed JPEG" }
            i + 2 + length
        }
    }

    private fun keepJpegSegment(marker: Int) =
        marker != FILL && marker != COM && (marker !in 0xE0..0xEF || marker in KEPT_JPEG_APP)

    private val PNG_SIGNATURE = byteArrayOf(-119, 80, 78, 71, 13, 10, 26, 10)
    private val KEPT_PNG_CHUNKS = setOf("IHDR", "PLTE", "IDAT", "IEND", "tRNS", "gAMA", "cHRM", "sRGB", "iCCP", "sBIT", "bKGD")

    private fun stripPng(bytes: ByteArray): ByteArray {
        require(bytes.size >= 8 && bytes.copyOf(8).contentEquals(PNG_SIGNATURE)) { "not a PNG" }
        val out = ArrayList<Byte>(bytes.size)
        for (j in 0 until 8) out.add(bytes[j])
        var i = 8
        while (i < bytes.size) {
            require(i + 8 <= bytes.size) { "malformed PNG" }
            val length = (u8(bytes, i) shl 24) or (u8(bytes, i + 1) shl 16) or (u8(bytes, i + 2) shl 8) or u8(bytes, i + 3)
            require(length >= 0 && i.toLong() + 12 + length <= bytes.size) { "malformed PNG" }
            val type = bytes.decodeToString(i + 4, i + 8)
            val end = i + 12 + length
            if (type in KEPT_PNG_CHUNKS) for (j in i until end) out.add(bytes[j])
            i = end
            if (type == "IEND") break
        }
        return out.toByteArray()
    }

    private fun u8(bytes: ByteArray, index: Int) = bytes[index].toInt() and 0xFF
}

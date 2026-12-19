package com.latenighthack.social.avatars.domain

import kotlin.test.Test
import kotlin.test.assertContentEquals
import kotlin.test.assertFailsWith

class ImageMetadataTest {
    @Test
    fun `JPEG EXIF and comments are removed and the image data is kept`() {
        val (withMetadata, expected) = TestImages.jpeg(seed = 1)
        assertContentEquals(expected, ImageMetadata.strip("image/jpeg", withMetadata))
    }

    @Test
    fun `PNG text and EXIF chunks are removed`() {
        val (withMetadata, expected) = TestImages.png(seed = 1)
        assertContentEquals(expected, ImageMetadata.strip("image/png", withMetadata))
    }

    @Test
    fun `other formats and malformed images are rejected`() {
        assertFailsWith<IllegalArgumentException> { ImageMetadata.strip("image/gif", byteArrayOf(1)) }
        assertFailsWith<IllegalArgumentException> { ImageMetadata.strip("image/jpeg", byteArrayOf(-1, -40, -1, -31, 0, 99)) }
        assertFailsWith<IllegalArgumentException> { ImageMetadata.strip("image/png", byteArrayOf(1, 2, 3)) }
    }
}

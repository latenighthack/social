package com.latenighthack.social.login.v2.platform

import kotlin.jvm.JvmInline

/**
 * A WebAuthn PRF output (`prf.results.first`). It is a secret that unwraps the account root, so it
 * stays in memory on this device: never logged, serialized, sent or stored. [toString] is redacted.
 * Call [wipe] once the key-encryption key has been derived.
 */
@JvmInline
value class PrfOutput(val value: ByteArray) {
    fun wipe() = value.fill(0)

    override fun toString(): String = "PrfOutput(redacted)"
}

@file:OptIn(ExperimentalStdlibApi::class)

package com.latenighthack.social.login.v2.domain

/**
 * ktcrypto's JS RNG reads `window.crypto`, which Node does not define (it has `globalThis.crypto`).
 * Alias it for jsNodeTest only; browsers already have `window`.
 */
@Suppress("unused")
@EagerInitialization
private val nodeWindow: dynamic = js("(typeof window === 'undefined') ? (globalThis.window = globalThis) : window")

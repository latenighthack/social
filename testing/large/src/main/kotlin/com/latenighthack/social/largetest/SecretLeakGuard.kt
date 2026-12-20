package com.latenighthack.social.largetest

import com.latenighthack.social.observability.SocialObservation
import com.latenighthack.social.observability.SocialSpanScope
import com.latenighthack.social.observability.SocialTelemetry
import java.io.ByteArrayOutputStream
import java.io.PrintStream
import java.util.Base64
import java.util.concurrent.CopyOnWriteArrayList

/** A [SocialTelemetry] that keeps everything it is given, as text. */
class CapturingTelemetry : SocialTelemetry {
    private val lines = CopyOnWriteArrayList<String>()
    val captured: List<String> get() = lines.toList()

    override suspend fun begin(feature: String, operation: String, provider: String): SocialSpanScope {
        lines += "begin $feature $operation $provider"
        return object : SocialSpanScope {
            override fun finish(result: String) { lines += "finish $feature $operation $result" }
        }
    }

    override fun record(observation: SocialObservation) {
        lines += observation.toString()
        lines += observation.toJson().toString()
    }
}

/**
 * Regression guard for "never interpolate or log proto messages that carry secrets". A test names its
 * known secrets, runs a flow through [run] with [telemetry] installed on the managers, and calls
 * [assertClean]: no captured telemetry, stdout/stderr, exception text or [observe]d value may contain
 * a secret in raw, hex, base64 or list form.
 */
@Suppress("TooGenericExceptionCaught") // Records and rethrows whatever the flow under test throws.
class SecretLeakGuard {
    val telemetry = CapturingTelemetry()
    private val secrets = linkedMapOf<String, ByteArray>()
    private val texts = CopyOnWriteArrayList<String>()

    fun secret(name: String, bytes: ByteArray) {
        check(bytes.size >= 8 && bytes.any { it != 0.toByte() }) { "$name is too short or empty to search for" }
        secrets[name] = bytes.copyOf()
    }

    /** A secret that is text (a capability URL, a token): searched as is, and in its byte forms. */
    fun secret(name: String, text: String) = secret(name, text.encodeToByteArray())

    /** Records the text of [values] (their `toString()`), as a log line or an error message would. */
    fun observe(vararg values: Any?) { values.forEach { texts += it.toString() } }

    /** Runs [block], capturing stdout and stderr and the text of anything it throws (which is rethrown). */
    suspend fun <T> run(block: suspend () -> T): T {
        val out = System.out
        val err = System.err
        val buffer = ByteArrayOutputStream()
        val sink = PrintStream(buffer, true)
        System.setOut(sink)
        System.setErr(sink)
        try {
            return block()
        } catch (failure: Throwable) {
            texts += failure.stackTraceToString()
            throw failure
        } finally {
            System.setOut(out)
            System.setErr(err)
            texts += buffer.toString(Charsets.UTF_8)
        }
    }

    /** Runs [block] expecting it to throw, and records the failure's text. */
    suspend fun failure(block: suspend () -> Unit) {
        try { run(block) } catch (_: Throwable) { return }
        error("expected a failure")
    }

    /** [requireTelemetry] is false for a manager that has no telemetry hook. */
    /** Runs [block], recording the failure's text if it throws; a server may or may not reject it. */
    suspend fun attempt(block: suspend () -> Unit) {
        try { run(block) } catch (_: Throwable) { /* recorded by run */ }
    }

    fun assertClean(requireTelemetry: Boolean = true) {
        check(secrets.isNotEmpty()) { "no secrets were registered" }
        val all = telemetry.captured + texts
        check(!requireTelemetry || telemetry.captured.isNotEmpty()) { "no telemetry was captured; the guard is not wired" }
        for ((name, bytes) in secrets) {
            val forms = forms(bytes)
            for (text in all) {
                val hit = forms.firstOrNull { it in text }
                check(hit == null) { "$name appears in captured text ($hit): ${text.take(200)}" }
            }
        }
    }

    private fun forms(bytes: ByteArray): List<String> {
        val hex = bytes.joinToString("") { "%02x".format(it) }
        val std = Base64.getEncoder().encodeToString(bytes)
        val url = Base64.getUrlEncoder().encodeToString(bytes)
        val raw = bytes.decodeToString().takeIf { it.encodeToByteArray().contentEquals(bytes) }
        return listOfNotNull(
            raw, hex, hex.uppercase(), std, std.trimEnd('='), url, url.trimEnd('='),
            bytes.toList().toString(), bytes.joinToString(" "), bytes.contentToString(),
        ).distinct()
    }
}

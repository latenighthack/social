package com.latenighthack.social.largetest

import java.io.File
import java.util.concurrent.CompletableFuture
import java.util.concurrent.ExecutionException
import java.util.concurrent.TimeUnit
import java.util.concurrent.TimeoutException

/**
 * A `socialtestd` child process owned by one test. The binary is built once per JVM from `go/`
 * (`go build -o <buildDir>/socialtestd ./cmd/socialtestd`), then launched on a free port with
 * memory storage; the test reads `READY <addr>` from its stdout.
 *
 * System properties (set by Gradle): `social.repoRoot`, `social.go.buildDir`; optional
 * `social.go.modfile` (a go.mod copy to pass as `-modfile` when the `replace` does not resolve).
 */
class GoServerProcess private constructor(
    private val process: Process,
    val hostPort: String,
    val sqliteFile: File?,
    /** The extra flags it was started with, reused by a restart. */
    val args: List<String>,
) {
    fun stop() {
        if (!process.isAlive) return
        process.destroy() // SIGTERM: socialtestd shuts down cleanly
        if (!process.waitFor(10, TimeUnit.SECONDS)) {
            process.destroyForcibly()
            process.waitFor(5, TimeUnit.SECONDS)
        }
    }

    companion object {
        private val repoRoot: File get() = File(System.getProperty("social.repoRoot") ?: "..").absoluteFile
        private val buildDir: File get() = File(System.getProperty("social.go.buildDir") ?: File(repoRoot, "build/go").path)

        private val binary: File by lazy { build() }

        private fun build(): File {
            val out = File(buildDir, "socialtestd").also { it.parentFile.mkdirs() }
            val command = mutableListOf("go", "build")
            System.getProperty("social.go.modfile")?.takeIf { it.isNotBlank() }?.let { command += "-modfile=$it" }
            command += listOf("-o", out.path, "./cmd/socialtestd")
            val log = File(buildDir, "go-build.log")
            val result = ProcessBuilder(command)
                .directory(File(repoRoot, "go"))
                .redirectErrorStream(true)
                .redirectOutput(log)
                .start()
            check(result.waitFor(10, TimeUnit.MINUTES) && result.exitValue() == 0) {
                "go build socialtestd failed (see $log):\n" + log.readText()
            }
            return out
        }

        /** True when the selected storage is SQLite (`social.go.storage=sqlite`), so a restart keeps state. */
        val sqlite: Boolean get() = System.getProperty("social.go.storage") == "sqlite"

        /**
         * Launches socialtestd. With SQLite storage a fresh temp database file is used unless
         * [sqliteFile] is given; [addr] pins the listen address (for a restart on the same port).
         * [args] are extra socialtestd flags (for example `-login -fake-oidc -sms-sink`).
         */
        fun start(addr: String = "127.0.0.1:0", sqliteFile: File? = null, args: List<String> = emptyList()): GoServerProcess {
            val bin = binary
            val db = if (sqlite) sqliteFile ?: File.createTempFile("socialtestd", ".db").also { it.deleteOnExit() } else null
            val logDir = File(buildDir, "logs").also { it.mkdirs() }
            val log = File(logDir, "socialtestd-${System.nanoTime()}.log")
            val process = ProcessBuilder(listOfNotNull(bin.path, "-addr", addr) + (db?.let { listOf("-sqlite", it.path) } ?: emptyList()) + args)
                .redirectError(ProcessBuilder.Redirect.to(log))
                .start()
            val ready = CompletableFuture<String>()
            Thread({
                try {
                    process.inputStream.bufferedReader().forEachLine { line ->
                        if (!ready.isDone && line.startsWith("READY ")) ready.complete(line.removePrefix("READY ").trim())
                    }
                } finally {
                    ready.completeExceptionally(IllegalStateException("socialtestd exited before READY; see $log"))
                }
            }, "socialtestd-stdout").apply { isDaemon = true }.start()
            val hostPort = try {
                ready.get(30, TimeUnit.SECONDS)
            } catch (failure: ExecutionException) {
                process.destroyForcibly()
                throw IllegalStateException("socialtestd did not report READY within 30s (log: $log)", failure)
            } catch (failure: TimeoutException) {
                process.destroyForcibly()
                throw IllegalStateException("socialtestd did not report READY within 30s (log: $log)", failure)
            }
            return GoServerProcess(process, hostPort, db, args)
        }
    }
}

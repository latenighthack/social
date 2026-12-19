package com.latenighthack.social.largetest

import com.sun.net.httpserver.HttpServer
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import org.junit.Assume
import java.io.File
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.nio.file.Files
import java.util.concurrent.atomic.AtomicInteger

/** The remote-content storage, upload and delivery adapters socialtestd is started with. */
enum class ContentAdapter {
    /** Filesystem store, service (local) upload capability, application delivery. */
    FILESYSTEM,

    /** S3-compatible store (in-process gofakes3), presigned direct upload, application delivery. */
    S3,

    /**
     * S3-compatible store with presigned upload, delivered from an unsigned CDN base URL: a reverse
     * proxy run by the test in front of the fake S3.
     */
    CDN,
}

/** The content adapter a test runs against, and the CDN stand-in when there is one. */
class ContentFixture internal constructor(val adapter: ContentAdapter) : AutoCloseable {
    private val dir: File? = if (adapter == ContentAdapter.FILESYSTEM) Files.createTempDirectory("socialtestd-content").toFile() else null
    private val cdnHits = AtomicInteger()
    private val cdn: HttpServer?
    val goArgs: List<String>

    /** Requests the CDN stand-in has served (always 0 without one). */
    val cdnRequests: Int get() = cdnHits.get()

    init {
        when (adapter) {
            ContentAdapter.FILESYSTEM -> {
                cdn = null
                goArgs = listOf("-content-store", "filesystem", "-content-dir", dir!!.path)
            }
            ContentAdapter.S3 -> {
                cdn = null
                goArgs = listOf("-content-store", "s3", "-content-s3-fake", "-content-upload", "presigned")
            }
            ContentAdapter.CDN -> {
                val s3Addr = "127.0.0.1:${freePort()}"
                // socialtestd keeps objects under bucket "media", prefix "social/"; the CDN maps its
                // root there, so object URLs carry no bucket name.
                cdn = startCdn("http://$s3Addr/media/social/")
                goArgs = listOf(
                    "-content-store", "s3", "-content-s3-fake", "-content-s3-fake-addr", s3Addr,
                    "-content-upload", "presigned", "-content-cdn-base-url", "http://127.0.0.1:${cdn.address.port}",
                )
            }
        }
    }

    override fun close() {
        cdn?.stop(0)
        dir?.deleteRecursively()
    }

    private fun startCdn(origin: String): HttpServer {
        val http = HttpClient.newHttpClient()
        return HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0).apply {
            createContext("/") { exchange ->
                exchange.use {
                    cdnHits.incrementAndGet()
                    val upstream = http.send(
                        HttpRequest.newBuilder(URI.create(origin + it.requestURI.rawPath.removePrefix("/"))).GET().build(),
                        HttpResponse.BodyHandlers.ofByteArray(),
                    )
                    upstream.headers().firstValue("content-type").ifPresent { type -> it.responseHeaders.add("Content-Type", type) }
                    val body = upstream.body()
                    it.sendResponseHeaders(upstream.statusCode(), if (body.isEmpty()) -1 else body.size.toLong())
                    if (body.isNotEmpty()) it.responseBody.write(body)
                }
            }
            start()
        }
    }

    private fun freePort(): Int = ServerSocket(0).use { it.localPort }
}

/**
 * Runs [block] against a fresh socialtestd serving remote content through [adapter]. Content runs
 * only on the Go server (the Kotlin server has no RemoteAssets service), so the test is skipped
 * under `jvmTest` and runs under `jvmGoTest` / `jvmGoSqliteTest`. The block runs on real time
 * ([Dispatchers.Default]): transfers time out on the wall clock, not the test scheduler's.
 */
fun runContentServerTest(adapter: ContentAdapter, block: suspend CoroutineScope.(SocialTestServer, ContentFixture) -> Unit) {
    Assume.assumeTrue("RemoteAssets is served only by the Go server", ServerKind.selected == ServerKind.GO)
    ContentFixture(adapter).use { fixture -> runSocialServerTest(fixture.goArgs) { server ->
        withContext(Dispatchers.Default) { block(server, fixture) }
    } }
}

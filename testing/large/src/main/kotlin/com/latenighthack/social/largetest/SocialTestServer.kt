package com.latenighthack.social.largetest

import com.latenighthack.ktbuf.net.RpcClient
import com.latenighthack.ktbuf.rpc.HttpRpcClient
import com.latenighthack.ktbuf.test.server.runTestWithServer
import com.latenighthack.lockers.server.attachTestServices
import com.latenighthack.lockers.server.rpcClient
import io.ktor.server.application.Application
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.test.runTest

/** Which lockers server implementation a large test is talking to. */
enum class ServerKind {
    KOTLIN,
    GO,
    ;

    companion object {
        /**
         * `-Dsocial.server=kotlin|go` (default kotlin). Gradle's `jvmGoTest` sets `go`, and refuses
         * to run unless `-Psocial.goServer=true` or `SOCIAL_GO_SERVER=1` is given.
         */
        val selected: ServerKind =
            when (val name = (System.getProperty("social.server") ?: "kotlin").lowercase()) {
                "kotlin" -> KOTLIN
                "go" -> GO
                else -> error("social.server must be 'kotlin' or 'go', was '$name'")
            }
    }
}

/** The server a large test runs against; the same test body gets either implementation. */
interface SocialTestServer {
    val kind: ServerKind
    val rpcClient: RpcClient

    /** True when [restart] is supported: the Go server on SQLite storage. */
    val canRestart: Boolean

    /**
     * Stops the server process and starts a new one on the same address over the same SQLite file;
     * clients must reconnect. Only when [canRestart].
     */
    fun restart()
}

/**
 * Runs [block] against a fresh, empty server: the in-process Kotlin lockers server (default), or a
 * freshly launched Go `socialtestd` when [ServerKind.selected] is [ServerKind.GO]. Call this in
 * place of `runTestWithServer(Application::attachTestServices)`. [goArgs] are extra socialtestd
 * flags (for example the content adapter); the Kotlin server ignores them.
 */
fun runSocialServerTest(goArgs: List<String> = emptyList(), block: suspend CoroutineScope.(SocialTestServer) -> Unit) {
    when (ServerKind.selected) {
        ServerKind.KOTLIN -> runTestWithServer(Application::attachTestServices) { server, _ ->
            block(object : SocialTestServer {
                override val kind = ServerKind.KOTLIN
                override val rpcClient: RpcClient = server.rpcClient
                override val canRestart = false
                override fun restart() = error("the in-process Kotlin server cannot be restarted")
            })
        }
        ServerKind.GO -> {
            var process = GoServerProcess.start(args = goArgs)
            try {
                runTest {
                    block(object : SocialTestServer {
                        override val kind = ServerKind.GO
                        override val rpcClient: RpcClient = HttpRpcClient(process.hostPort)
                        override val canRestart = GoServerProcess.sqlite
                        override fun restart() {
                            check(canRestart) { "restart needs -Dsocial.go.storage=sqlite" }
                            val previous = process
                            previous.stop()
                            process = GoServerProcess.start(addr = previous.hostPort, sqliteFile = previous.sqliteFile, args = previous.args)
                        }
                    })
                }
            } finally {
                process.stop()
            }
        }
    }
}

// Test-only support: runs a client test body against either the in-process Kotlin lockers server
// or a socialtestd child process (the Go server). Not published.
plugins {
    id("org.jetbrains.kotlin.jvm")
}

kotlin {
    jvmToolchain(17)
}

dependencies {
    // SecretLeakGuard captures SocialTelemetry.
    api(projects.socialObservabilityCore)
    api(libs.coroutines.core)
    api(libs.coroutines.test)
    api(libs.ktbuf.library)
    api(libs.ktbuf.rpc)
    api(libs.ktbuf.test)
    api(libs.ktor.server.core)
    api(libs.ktor.server.cio)
    api(libs.ktor.server.websockets)
    api(libs.lockers.server)
    api(libs.lockers.server.test)
    // Assume: content tests skip on the Kotlin server, which has no RemoteAssets service.
    api(libs.junit)
}

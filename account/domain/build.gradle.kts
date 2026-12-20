plugins {
    id("social.kmp-library")
    id("social.go-large-test")
}

kotlin {
    sourceSets {
        val commonMain by getting {
            dependencies {
                implementation(projects.accountApi)
                // DomainLifecycle (a manager supertype) + @SocialScope appear in the public API.
                api(projects.socialRuntime)
                // Exposed in account-domain's public API (identity supertypes, RoomId,
                // LockersClient, StreamFatalError, KeyValueStore ctor params), so `api`.
                api(libs.lockers.api)
                api(libs.lockers.connector)
                api(libs.ktcrypto.library)
                api(libs.ktstore.library)
                // RpcResponseException/Codes: a Go server's owner-only denial during restore. Exposed:
                // RpcClient is a parameter of AccountManager.finishInterruptedSignOut.
                api(libs.ktbuf.library)
            }
        }
        val jvmTest by getting {
            dependencies {
                implementation(kotlin("test"))
                implementation(libs.coroutines.test)
                implementation(libs.assertk)
                implementation(libs.ktbuf.library)
                implementation(libs.ktbuf.rpc)
                implementation(libs.ktbuf.server)
                implementation(libs.ktbuf.test)
                implementation(libs.ktstore.library)
                implementation(libs.ktor.server.core)
                implementation(libs.ktor.server.cio)
                implementation(libs.ktor.server.websockets)
                implementation(libs.lockers.server)
                implementation(libs.lockers.server.test)
                implementation(projects.socialLargeTest)
            }
        }
    }
}

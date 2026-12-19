plugins {
    id("social.kmp-library")
}

kotlin {
    sourceSets {
        val commonMain by getting {
            dependencies {
                // LoginV2Manager and its result types are the use cases' parameters and results.
                api(projects.loginV2Domain)
                // AccountManager: the account key the keyring carries, and the account switch.
                api(projects.accountDomain)
            }
        }
        val jvmTest by getting {
            // The fake login.v2 server and platform from login-v2-domain's tests.
            kotlin.srcDir("../domain/src/testFixtures/kotlin")
            dependencies {
                implementation(kotlin("test"))
                implementation(libs.coroutines.test)
                implementation(projects.socialCommonDomain)
                implementation(libs.ktcrypto.library)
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
            }
        }
    }
}

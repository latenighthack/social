plugins {
    id("social.kmp-library")
    // jvmGoTest: LoginV2GoLargeTest against the Go socialtestd (opt-in, like the S1 large tests).
    id("social.go-large-test")
}

kotlin {
    sourceSets {
        val commonMain by getting {
            dependencies {
                // The generated login.v2 stub and messages (Keyring, MethodInfo, LoginResult …) are the
                // manager's API types, so `api`.
                api(projects.loginCoreApi)
                // LoginPlatform + PrfOutput appear in the manager's API.
                api(projects.loginV2Platform)
                // DomainLifecycle (the manager supertype) and @SocialScope.
                api(projects.socialRuntime)
                // sign(key, 7L, content): the label-7 AccountAuthorization transcript.
                implementation(projects.socialCommonDomain)
                // RpcClient (providers) and KeyValueStore (constructor) are public parameters.
                api(libs.ktbuf.rpc)
                api(libs.ktstore.library)
                implementation(libs.ktbuf.library)
                implementation(libs.ktcrypto.library)
            }
        }
        val commonTest by getting {
            // The fake server and platform, shared with login-v2-usecase's tests.
            kotlin.srcDir("src/testFixtures/kotlin")
            dependencies {
                implementation(projects.socialCommonDomain)
                implementation(kotlin("test"))
                implementation(libs.coroutines.test)
            }
        }
        val jvmTest by getting {
            dependencies {
                implementation(projects.socialLargeTest)
                implementation(libs.ktbuf.rpc)
            }
        }
    }
}

plugins {
    id("social.kmp-library")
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
            dependencies {
                implementation(kotlin("test"))
                implementation(libs.coroutines.test)
            }
        }
        val jvmTest by getting {
            dependencies {
                implementation(libs.ktbuf.rpc)
            }
        }
    }
}

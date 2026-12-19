plugins {
    id("social.kmp-library")
    id("social.go-large-test")
}

kotlin {
    sourceSets {
        val commonMain by getting {
            dependencies {
                // MyProfilesManager publishes the avatar disclosure; Profile / ProfileId are in the API.
                api(projects.profilesDomain)
                // The RemoteAssets client and the durable uploader carry the ciphertext.
                api(projects.remoteContentDomain)
                // DomainLifecycle (the manager's supertype) + @SocialScope.
                api(projects.socialRuntime)
                // AES-256-GCM, SHA-256 and the RNG for per-variant content keys.
                implementation(libs.ktcrypto.library)
                implementation(libs.ktbuf.library)
                api(libs.ktstore.library)
            }
        }
        val jvmTest by getting {
            dependencies {
                implementation("org.xerial:sqlite-jdbc:3.45.3.0")
                implementation(kotlin("test"))
                implementation(libs.coroutines.test)
                implementation(libs.assertk)
                implementation(libs.ktbuf.library)
                implementation(libs.ktbuf.rpc)
                implementation(libs.ktstore.library)
                implementation(libs.ktor.client.cio)
                implementation(libs.lockers.server)
                implementation(libs.lockers.server.test)
                implementation(projects.socialLargeTest)
                // RelationshipsLargeTest wires contacts and rooms next to avatars, as an app does,
                // and signs a forged disclosure.
                implementation(projects.contactsDomain)
                implementation(projects.roomsDomain)
                implementation(projects.socialCommonDomain)
            }
        }
    }
}

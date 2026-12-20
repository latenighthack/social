plugins {
    id("social.kmp-library")
}

kotlin {
    sourceSets {
        val commonTest by getting {
            dependencies {
                implementation(kotlin("test"))
                implementation(libs.coroutines.test)
            }
        }
        val androidMain by getting {
            dependencies {
                // Passkeys: Credential Manager's WebAuthn JSON requests (with the `prf` extension).
                implementation(libs.androidx.credentials)
                implementation(libs.androidx.credentials.play.services.auth)
                // The platform secret: Block Store, cloud-backed when end-to-end encryption is on.
                implementation(libs.play.services.auth.blockstore)
            }
        }
    }
}

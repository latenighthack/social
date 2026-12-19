plugins {
    id("social.kmp-proto")
}

// login/v2/login_service.proto imports common/v1/signing.proto (SignedContent carries the
// account-key authorization). Expose that module's proto/ dir on protoc's import path and depend on
// its generated Kotlin (SignedContent appears in the v2 request types, so `api`). v1 imports nothing.
extra["protoImportProjects"] = listOf(":social-common-api")

kotlin { sourceSets { commonMain { dependencies { api(projects.socialCommonApi) } } } }

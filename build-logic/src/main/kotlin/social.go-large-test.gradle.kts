// Adds `jvmGoTest`: the module's jvmTest classes re-run against the Go `socialtestd` server.
// Opt in with -Psocial.goServer=true or SOCIAL_GO_SERVER=1; default builds never need Go.
// Apply after social.kmp-library (needs the `jvmTest` task).
val goServerEnabled = providers.gradleProperty("social.goServer").map { it.toBoolean() }
    .orElse(providers.environmentVariable("SOCIAL_GO_SERVER").map { it == "1" || it.equals("true", ignoreCase = true) })
    .orElse(false)

val jvmTest = tasks.named<Test>("jvmTest")

// jvmGoTest: Go server on memory storage. jvmGoSqliteTest: Go server on a file-backed SQLite store.
listOf("jvmGoTest" to "memory", "jvmGoSqliteTest" to "sqlite").forEach { (taskName, storage) ->
    tasks.register<Test>(taskName) {
        group = "verification"
        description = "Runs jvmTest against the Go socialtestd server on $storage storage (needs -Psocial.goServer=true or SOCIAL_GO_SERVER=1)."
        testClassesDirs = jvmTest.get().testClassesDirs
        classpath = jvmTest.get().classpath
        useJUnit()
        systemProperty("social.server", "go")
        systemProperty("social.go.storage", storage)
        systemProperty("social.repoRoot", rootDir.absolutePath)
        systemProperty("social.go.buildDir", rootProject.layout.buildDirectory.dir("go").get().asFile.absolutePath)
        providers.gradleProperty("social.go.modfile").orElse(providers.environmentVariable("SOCIAL_GO_MODFILE")).orNull
            ?.let { systemProperty("social.go.modfile", it) }
        // The Go binary is built from sources Gradle does not track, so never treat a run as up to date.
        outputs.upToDateWhen { false }
        doFirst {
            check(goServerEnabled.get()) { "$taskName needs -Psocial.goServer=true (or SOCIAL_GO_SERVER=1) and a Go toolchain" }
        }
    }
}

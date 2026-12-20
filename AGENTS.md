# social development

Preserve account/profile identity, manager lifecycles, shared-store ownership, and Fullhouse service wiring.

Read the build scripts and relevant tests before editing. Source examples:
- `read-receipts/domain/src/commonMain/kotlin/com/latenighthack/social/readreceipts/domain/ReadReceiptsManagerImpl.kt`
- `read-receipts/domain/src/commonMain/kotlin/com/latenighthack/social/readreceipts/domain/ReadReceiptsKeyspaces.kt`

## Secrets

Never interpolate or log proto messages that carry secrets (generated `toString()` prints bytes fields); log identifiers only. Keep keys, capability URLs and tokens out of telemetry, exception and assertion messages, and give non-generated types that hold raw secret bytes a redacting `toString`. `SecretLeakGuard` (testing/large) and the Go redaction tests guard this.

## Dependency development

Released builds do not consult global Maven Local. For paired Fullhouse work, use its `./fh deps resolve` and `./fh deps publish --library NAME`; configure explicit repository paths in Fullhouse's ignored `.fh/workspace.json`. The CLI passes `-PfhWorkspace` and an isolated `-Dmaven.repo.local`. Do not republish different bytes under the same version.

Use the repository Gradle wrapper and inspect target-specific test tasks. Run changed-library tests plus Fullhouse consumer verification for affected JVM, Android, JS and Apple variants. Builds and generators require separate worktrees for concurrent edits. Never edit generated bindings to fix their source generator.

Publication to external repositories and app/service releases are separate from local validation.

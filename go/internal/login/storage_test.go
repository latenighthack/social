package login

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
	"github.com/latenighthack/social/go/internal/pgtest"
)

// The suite runs on the host's in-memory storage by default. The storage tests below re-run the
// flows and the concurrency cases on file-backed SQLite and on PostgreSQL (an ephemeral local
// server from the PostgreSQL binaries on PATH or /opt/homebrew/bin, or LOGIN_TEST_PG_URL; see
// internal/pgtest), so both migrations and every query run on both dialects. Without PostgreSQL the
// Postgres run is skipped.

// storage, when set, is applied to every harness's host config.
var storage func(t *testing.T, c *lockers.Config)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Stop()
	os.Exit(code)
}

var crossStorage = []struct {
	name string
	fn   func(*testing.T)
}{
	{"SocialFlows", TestSocialFlows},
	{"SecondMethodSharesKeyring", TestSecondMethodSharesKeyring},
	{"PhoneFlow", TestPhoneFlow},
	{"PasskeyFlows", TestPasskeyFlows},
	{"SyncedPasskey", TestSyncedPasskey},
	{"TicketRules", TestTicketRules},
	{"SubjectCollision", TestSubjectCollision},
	{"ConcurrentBindsOfOneSubject", TestConcurrentBindsOfOneSubject},
	{"ConcurrentCreateAccount", TestConcurrentCreateAccount},
	{"AuthorizationVerification", TestAuthorizationVerification},
	{"RemoveMethodRules", TestRemoveMethodRules},
	{"RemoveLastUnlockRouteAndRevocation", TestRemoveLastUnlockRouteAndRevocation},
	{"KeyringCAS", TestKeyringCAS},
	{"PhoneSendCaps", TestPhoneSendCaps},
	{"PhoneAttemptsAndCodes", TestPhoneAttemptsAndCodes},
	{"PhoneConcurrency", TestPhoneConcurrency},
	{"PhoneReassignment", TestPhoneReassignment},
	{"PhoneReassignmentRace", TestPhoneReassignmentRace},
	{"PhoneSwapRace", TestPhoneSwapRace},
	{"PhoneTakeoverRace", TestPhoneTakeoverRace},
	{"PasskeyAssertionNegatives", TestPasskeyAssertionNegatives},
	{"PasskeyPRFOutputRejectedAndNotPersisted", TestPasskeyPRFOutputRejectedAndNotPersisted},
	{"RateLimits", TestRateLimits},
	{"IdleAfterFlows", TestIdleAfterFlows},
	{"IdentifiersNotStoredInPlaintext", TestIdentifiersNotStoredInPlaintext},
	{"RecoveryCodeFlow", TestRecoveryCodeFlow},
	{"RecoveryCodeWrongCode", TestRecoveryCodeWrongCode},
	{"RecoveryCodeRegenerateAndRemove", TestRecoveryCodeRegenerateAndRemove},
	{"RecoveryCodeLastRoute", TestRecoveryCodeLastRoute},
	{"RecoveryCodeValidation", TestRecoveryCodeValidation},
	{"RecoveryCodeOnePerAccountConstraint", TestRecoveryCodeOnePerAccountConstraint},
	{"RecoveryCodeRootRotation", TestRecoveryCodeRootRotation},
	{"RecoveryCodeRateLimits", TestRecoveryCodeRateLimits},
	{"RecoveryCodeConcurrentRecoveries", TestRecoveryCodeConcurrentRecoveries},
	{"RecoveryCodeRegenerateRace", TestRecoveryCodeRegenerateRace},
	{"RecoveryCodeConcurrentSets", TestRecoveryCodeConcurrentSets},
	{"RecoveryCodeRemoveRace", TestRecoveryCodeRemoveRace},
}

func runOn(t *testing.T, s func(*testing.T, *lockers.Config)) {
	storage = s
	t.Cleanup(func() { storage = nil })
	for _, c := range crossStorage {
		t.Run(c.name, c.fn)
	}
}

func TestOnSQLiteFile(t *testing.T) {
	runOn(t, func(t *testing.T, c *lockers.Config) {
		c.Storage, c.DSN = lockers.StorageSQLite, filepath.Join(t.TempDir(), "login.db")
	})
}

func TestOnPostgres(t *testing.T) {
	pgtest.Skip(t)
	runOn(t, func(t *testing.T, c *lockers.Config) {
		c.Storage, c.DSN = lockers.StoragePostgres, pgtest.DSN(t, "login")
	})
}

func hostStorage(t *testing.T) []lockerstest.Option {
	if storage == nil {
		return nil
	}
	s := storage
	return []lockerstest.Option{lockerstest.WithConfig(func(c *lockers.Config) { s(t, c) })}
}

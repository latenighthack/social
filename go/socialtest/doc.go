// Package socialtest provides test fakes and helpers for Social extensions running on the
// Lockers Go host: a fake Apple/Google OIDC issuer, an SMS sink, and a ktbuf unary RPC client.
// Host start-up and the fake clock come from lockerstest; this package does not duplicate them.
package socialtest

import (
	"testing"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
)

// Start boots an in-memory Lockers host on a fake clock with the given Social extensions
// registered, and shuts it down at test end. It is lockerstest.Start plus extensions.
func Start(t testing.TB, exts ...lockers.Extension) *lockerstest.Server {
	t.Helper()
	opts := make([]lockerstest.Option, 0, len(exts))
	for _, e := range exts {
		opts = append(opts, lockerstest.WithExtension(e))
	}
	return lockerstest.Start(t, opts...)
}

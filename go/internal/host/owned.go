package host

// OwnedScheduler returns the owner-routed scheduler for expiry and other single-owner work, and
// whether this node must run its own startup recovery. On a clustered host HostDeps.Owned runs a
// partition's handler only on its owner and invokes it once as recovery when the partition is
// acquired, so callers must not recover locally. On a standalone host Owned is the same scheduler
// as Wake (no acquisition callback), and older hosts may leave it nil; both recover in Start.
func OwnedScheduler(deps HostDeps) (sched WorkScheduler, recoverInStart bool) {
	if deps.Owned == nil {
		return deps.Wake, true
	}
	return deps.Owned, deps.Owned == deps.Wake
}

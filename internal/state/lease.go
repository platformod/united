// SPDX-License-Identifier: MPL-2.0

package state

import "time"

// Lease is the lock a logical state currently holds. Payload is Terraform's
// original lock body and is returned unchanged to repeat lock requests.
type Lease struct {
	ID         string
	Payload    string
	AcquiredAt time.Time
	ExpiresAt  time.Time
}

// Live reports whether the lease has not yet expired. A lease is not live at
// exactly its expiry instant.
func (l Lease) Live(now time.Time) bool {
	return now.Before(l.ExpiresAt)
}

// LockRequest is the parsed form of Terraform's lock body. Raw is the original
// body that must be returned to a repeat lock request.
type LockRequest struct {
	ID        string
	Operation string
	Version   string
	Created   string
	Info      string
	Path      string
	Who       string
	Raw       string
}

// LockOutcome is the result of a lock or unlock decision.
type LockOutcome string

const (
	// LockAcquired means a new lease was stored.
	LockAcquired LockOutcome = "acquired"
	// LockIdempotent means the same holder already owns a live lease.
	LockIdempotent LockOutcome = "idempotent"
	// LockContended means another holder owns a live lease.
	LockContended LockOutcome = "contended"
	// LockGone means the logical state is tombstoned or purged.
	LockGone LockOutcome = "gone"
	// LockInvalid means the lock request is malformed.
	LockInvalid LockOutcome = "invalid"
	// LockReleased means the matching holder released its lease.
	LockReleased LockOutcome = "released"
	// LockNotFound means there is no live lease to release.
	LockNotFound LockOutcome = "not_found"
	// LockMismatched means the release ID does not own the live lease.
	LockMismatched LockOutcome = "mismatched"
)

// Acquire decides a lock request against the current lease. A live lease held
// by the same ID is idempotent and returned unchanged. A live lease held by
// another ID is contended and also returned unchanged. An absent or expired
// lease is replaced by a fresh lease for req.
func Acquire(existing *Lease, req LockRequest, now time.Time, d time.Duration) (Lease, LockOutcome) {
	if existing != nil && existing.Live(now) {
		if existing.ID == req.ID {
			return *existing, LockIdempotent
		}

		return *existing, LockContended
	}

	return Lease{
		ID:         req.ID,
		Payload:    req.Raw,
		AcquiredAt: now,
		ExpiresAt:  now.Add(d),
	}, LockAcquired
}

// Release decides an unlock request against the current lease. Only the holder
// of a live lease may release it.
func Release(existing *Lease, id string, now time.Time) LockOutcome {
	if existing == nil || !existing.Live(now) {
		return LockNotFound
	}

	if existing.ID != id {
		return LockMismatched
	}

	return LockReleased
}

// SPDX-License-Identifier: MPL-2.0

package state_test

import (
	"strings"
	"testing"
	"time"

	"github.com/platformod/united/internal/apperr"
	"github.com/platformod/united/internal/state"
)

func TestNormalizeName(t *testing.T) {
	t.Run("accepts valid names", func(t *testing.T) {
		tests := []struct {
			name string
			in   string
			want string
		}{
			{name: "single character", in: "a", want: "a"},
			{name: "mixed separators", in: "a.b_c-d", want: "a.b_c-d"},
			{name: "255 characters", in: strings.Repeat("a", 255), want: strings.Repeat("a", 255)},
			{name: "lowercases", in: "MyState", want: "mystate"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := state.NormalizeName(tt.in)
				if err != nil {
					t.Fatalf("NormalizeName(%q) returned error: %v", tt.in, err)
				}

				if got != tt.want {
					t.Fatalf("NormalizeName(%q) = %q, want %q", tt.in, got, tt.want)
				}
			})
		}
	})

	t.Run("rejects invalid names", func(t *testing.T) {
		testNormalizeNameRejects(t)
	})
}

func testNormalizeNameRejects(t *testing.T) {
	t.Helper()

	tests := []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "256 characters", in: strings.Repeat("a", 256)},
		{name: "leading dot", in: ".abc"},
		{name: "leading hyphen", in: "-abc"},
		{name: "leading underscore", in: "_abc"},
		{name: "double dot", in: ".."},
		{name: "slash", in: "a/b"},
		{name: "backslash", in: `a\b`},
		{name: "space", in: "a b"},
		{name: "tab", in: "a\tb"},
		{name: "unicode", in: "café"},
		{name: "dotted capital I", in: "İ"},
		{name: "kelvin sign", in: "\u212A"},
		{name: "control character", in: "a\x00b"},
		{name: "newline", in: "a\nb"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := state.NormalizeName(tt.in)
			if err == nil {
				t.Fatalf("NormalizeName(%q) = %q, want error", tt.in, got)
			}

			if got != "" {
				t.Fatalf("NormalizeName(%q) returned %q with error, want empty string", tt.in, got)
			}

			if class := apperr.ClassOf(err); class != apperr.ClassValidation {
				t.Fatalf("NormalizeName(%q) error class = %q, want %q", tt.in, class, apperr.ClassValidation)
			}
		})
	}
}

func TestCanTransition(t *testing.T) {
	tests := []struct {
		name string
		from state.Status
		to   state.Status
		want bool
	}{
		{name: "empty to empty", from: state.StatusEmpty, to: state.StatusEmpty, want: true},
		{name: "empty to active", from: state.StatusEmpty, to: state.StatusActive, want: true},
		{name: "empty to tombstoned", from: state.StatusEmpty, to: state.StatusTombstoned, want: true},
		{name: "empty to purged", from: state.StatusEmpty, to: state.StatusPurged, want: false},
		{name: "active to active", from: state.StatusActive, to: state.StatusActive, want: true},
		{name: "active to tombstoned", from: state.StatusActive, to: state.StatusTombstoned, want: true},
		{name: "active to empty", from: state.StatusActive, to: state.StatusEmpty, want: false},
		{name: "active to purged", from: state.StatusActive, to: state.StatusPurged, want: false},
		{name: "tombstoned to tombstoned", from: state.StatusTombstoned, to: state.StatusTombstoned, want: true},
		{name: "tombstoned to active", from: state.StatusTombstoned, to: state.StatusActive, want: true},
		{name: "tombstoned to empty", from: state.StatusTombstoned, to: state.StatusEmpty, want: true},
		{name: "tombstoned to purged", from: state.StatusTombstoned, to: state.StatusPurged, want: true},
		{name: "purged to purged", from: state.StatusPurged, to: state.StatusPurged, want: false},
		{name: "purged to tombstoned", from: state.StatusPurged, to: state.StatusTombstoned, want: false},
		{name: "purged to active", from: state.StatusPurged, to: state.StatusActive, want: false},
		{name: "purged to empty", from: state.StatusPurged, to: state.StatusEmpty, want: false},
		{name: "unknown source", from: state.Status("unknown"), to: state.StatusActive, want: false},
		{name: "unknown destination", from: state.StatusEmpty, to: state.Status("unknown"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := state.CanTransition(tt.from, tt.to); got != tt.want {
				t.Fatalf("CanTransition(%q, %q) = %t, want %t", tt.from, tt.to, got, tt.want)
			}
		})
	}
}

func TestRetentionEligible(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.UTC)
	days := 30
	cutoff := now.AddDate(0, 0, -days)

	t.Run("nil timestamp", func(t *testing.T) {
		if state.RetentionEligible(nil, now, days) {
			t.Fatal("RetentionEligible(nil, ...) = true, want false")
		}
	})

	t.Run("non-positive window", func(t *testing.T) {
		at := cutoff.Add(-time.Hour)

		if state.RetentionEligible(&at, now, 0) {
			t.Fatal("RetentionEligible with zero days = true, want false")
		}

		if state.RetentionEligible(&at, now, -1) {
			t.Fatal("RetentionEligible with negative days = true, want false")
		}
	})

	t.Run("exactly at boundary", func(t *testing.T) {
		at := cutoff

		if state.RetentionEligible(&at, now, days) {
			t.Fatalf("RetentionEligible(%v, ...) = true at exact boundary, want false", at)
		}
	})

	t.Run("one second past boundary", func(t *testing.T) {
		at := cutoff.Add(-time.Second)

		if !state.RetentionEligible(&at, now, days) {
			t.Fatalf("RetentionEligible(%v, ...) = false one second past boundary, want true", at)
		}
	})

	t.Run("inside window", func(t *testing.T) {
		at := cutoff.Add(time.Hour)

		if state.RetentionEligible(&at, now, days) {
			t.Fatalf("RetentionEligible(%v, ...) = true inside window, want false", at)
		}
	})
}

func TestLeaseLive(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		expiresAt time.Time
		want      bool
	}{
		{name: "exactly at expiry", expiresAt: now, want: false},
		{name: "one nanosecond before expiry", expiresAt: now.Add(time.Nanosecond), want: true},
		{name: "already expired", expiresAt: now.Add(-time.Second), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lease := state.Lease{ID: "lock-a", ExpiresAt: tt.expiresAt}

			if got := lease.Live(now); got != tt.want {
				t.Fatalf("Lease{ExpiresAt: %v}.Live(%v) = %t, want %t", tt.expiresAt, now, got, tt.want)
			}
		})
	}
}

func TestAcquire(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.UTC)
	duration := 30 * time.Minute
	req := state.LockRequest{ID: "lock-a", Raw: "payload-a"}
	liveSame := state.Lease{
		ID:         "lock-a",
		Payload:    "original",
		AcquiredAt: now.Add(-time.Minute),
		ExpiresAt:  now.Add(time.Hour),
	}
	liveOther := state.Lease{
		ID:         "lock-b",
		Payload:    "original",
		AcquiredAt: now.Add(-time.Minute),
		ExpiresAt:  now.Add(time.Hour),
	}

	tests := []struct {
		name     string
		existing *state.Lease
		req      state.LockRequest
		want     state.Lease
		outcome  state.LockOutcome
	}{
		{
			name:     "no existing lease",
			existing: nil,
			req:      req,
			want:     state.Lease{ID: req.ID, Payload: req.Raw, AcquiredAt: now, ExpiresAt: now.Add(duration)},
			outcome:  state.LockAcquired,
		},
		{
			name:     "live same ID",
			existing: &liveSame,
			req:      state.LockRequest{ID: "lock-a", Raw: "replacement"},
			want:     liveSame,
			outcome:  state.LockIdempotent,
		},
		{
			name:     "live different ID",
			existing: &liveOther,
			req:      req,
			want:     liveOther,
			outcome:  state.LockContended,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, outcome := state.Acquire(tt.existing, tt.req, now, duration)

			if outcome != tt.outcome {
				t.Fatalf("Acquire(%s) outcome = %q, want %q", tt.name, outcome, tt.outcome)
			}

			assertLease(t, got, tt.want)
		})
	}

	testAcquireExpired(t, now, duration, req)
}

func testAcquireExpired(t *testing.T, now time.Time, duration time.Duration, req state.LockRequest) {
	t.Helper()

	for _, tt := range []struct {
		name       string
		existingID string
	}{
		{name: "expired same ID", existingID: "lock-a"},
		{name: "expired different ID", existingID: "lock-b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			existing := state.Lease{
				ID:         tt.existingID,
				Payload:    "original",
				AcquiredAt: now.Add(-time.Hour),
				ExpiresAt:  now,
			}

			got, outcome := state.Acquire(&existing, req, now, duration)

			if outcome != state.LockAcquired {
				t.Fatalf("Acquire(expired) outcome = %q, want %q", outcome, state.LockAcquired)
			}

			assertLease(t, got, state.Lease{
				ID:         req.ID,
				Payload:    req.Raw,
				AcquiredAt: now,
				ExpiresAt:  now.Add(duration),
			})
		})
	}
}

func TestRelease(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.UTC)
	live := state.Lease{ID: "lock-a", ExpiresAt: now.Add(time.Hour)}
	expired := state.Lease{ID: "lock-a", ExpiresAt: now}
	other := state.Lease{ID: "lock-b", ExpiresAt: now.Add(time.Hour)}

	tests := []struct {
		name     string
		existing *state.Lease
		id       string
		want     state.LockOutcome
	}{
		{name: "matching live ID", existing: &live, id: "lock-a", want: state.LockReleased},
		{name: "mismatched live ID", existing: &other, id: "lock-a", want: state.LockMismatched},
		{name: "absent lease", existing: nil, id: "lock-a", want: state.LockNotFound},
		{name: "expired lease", existing: &expired, id: "lock-a", want: state.LockNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := state.Release(tt.existing, tt.id, now); got != tt.want {
				t.Fatalf("Release(%+v, %q) = %q, want %q", tt.existing, tt.id, got, tt.want)
			}
		})
	}
}

func assertLease(t *testing.T, got, want state.Lease) {
	t.Helper()

	if got.ID != want.ID {
		t.Errorf("lease ID = %q, want %q", got.ID, want.ID)
	}

	if got.Payload != want.Payload {
		t.Errorf("lease Payload = %q, want %q", got.Payload, want.Payload)
	}

	if !got.AcquiredAt.Equal(want.AcquiredAt) {
		t.Errorf("lease AcquiredAt = %v, want %v", got.AcquiredAt, want.AcquiredAt)
	}

	if !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Errorf("lease ExpiresAt = %v, want %v", got.ExpiresAt, want.ExpiresAt)
	}
}

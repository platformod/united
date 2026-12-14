// SPDX-License-Identifier: MPL-2.0

// Package store is United's PocketBase adapter for groups, credentials,
// states, versions, locks, memberships, and audit events. It is part of the
// adapter layer and may import the PocketBase framework.
package store

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"golang.org/x/crypto/bcrypt"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/state"
)

// passwordHashCost matches terraform_credentials.password in the schema. The
// dummy hash below must use the same cost so an unknown username is as
// expensive to check as a real one.
const passwordHashCost = 10

// Actor identifies who performed an operation for the audit trail.
type Actor struct {
	Type      string
	ID        string
	RequestID string
}

// Credential is the authenticated Terraform credential plus the status of its
// group. GroupStatus lets the HTTP layer return 403 for a suspended group.
type Credential struct {
	ID          string
	GroupID     string
	Username    string
	Enabled     bool
	GroupStatus string
}

// Store reads and writes United's domain records through PocketBase.
type Store struct {
	app    core.App
	cfg    *config.Config
	logger *slog.Logger
	clock  state.Clock

	// failNextAudit makes the next audit write fail. Only TestFailNextAudit
	// sets it so rollback tests can inject one failure.
	failNextAudit bool
	// testAfterVersionSave runs after a version save and before the publishing
	// transaction commits. Only export_test.go sets it.
	testAfterVersionSave func()
	// credentialGuards holds one non-blocking guard per credential so two
	// mutations of the same credential never interleave.
	credentialGuards credentialGuardSet
}

// New returns a Store bound to app. A nil logger disables store logging, and a
// nil clock falls back to the system clock.
func New(app core.App, cfg *config.Config, logger *slog.Logger, clock state.Clock) *Store {
	if clock == nil {
		clock = systemClock{}
	}

	return &Store{
		app:    app,
		cfg:    cfg,
		logger: logger,
		clock:  clock,
	}
}

// systemClock is the production Clock implementation.
type systemClock struct{}

// Now returns the current time in UTC.
func (systemClock) Now() time.Time {
	return time.Now().UTC()
}

// invalidCredentialHash is a bcrypt hash of a fixed value. Unknown usernames
// are checked against it so the response time does not reveal whether a
// username exists. It is generated lazily and never leaves this package.
var invalidCredentialHash = sync.OnceValue(func() core.PasswordFieldValue {
	hash, err := bcrypt.GenerateFromPassword([]byte("united invalid credential"), passwordHashCost)
	if err != nil {
		return core.PasswordFieldValue{}
	}

	return core.PasswordFieldValue{Hash: string(hash)}
})

// randomToken returns n random bytes as unpadded base64url. The encoding is
// URL-safe and within the credential password schema's 32-71 character limits
// for n = 32.
func randomToken(n int) (string, error) {
	buf := make([]byte, n)

	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("store: read random bytes: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(buf), nil
}

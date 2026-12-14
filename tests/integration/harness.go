// SPDX-License-Identifier: MPL-2.0

// Package integration builds migrated PocketBase test apps for United's
// integration tests. It is part of the adapter layer because it imports the
// PocketBase framework and the composition root.
package integration

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/hooks"
	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
)

const (
	// testMasterKeyBytes is the required master key size.
	testMasterKeyBytes = 32

	// testPBEncryptionKey is the 32-character key PocketBase uses to encrypt
	// _params at rest in tests. It is not a secret.
	testPBEncryptionKey = "0123456789abcdef0123456789abcdef"

	// testMasterKeyGeneration matches the generation seeded by migrations.
	testMasterKeyGeneration = 1

	// testMaxStateSize mirrors the production default of 15 MB.
	testMaxStateSize = 15000000

	// testLockLeaseDuration mirrors the production default of 35 minutes.
	testLockLeaseDuration = 35 * time.Minute
)

// NewApp returns a migrated PocketBase test app with United's composition root
// registered, plus the deps the root was built from. The caller must not use
// the app after the test finishes; cleanup is registered automatically.
func NewApp(t *testing.T) (*pbtests.TestApp, *wire.Deps) {
	t.Helper()

	app, err := pbtests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}

	t.Cleanup(app.Cleanup)

	cfg := &config.Config{
		MasterKey:           testMasterKey(),
		MasterKeyGeneration: testMasterKeyGeneration,
		PBEncryptionKey:     testPBEncryptionKey,
		MaxStateSize:        testMaxStateSize,
		DataDir:             t.TempDir(),
		LogLevel:            slog.LevelInfo,
		LockLeaseDuration:   testLockLeaseDuration,
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := &wire.Deps{Config: cfg, Logger: logger}

	if err := wire.Register(app, *deps); err != nil {
		t.Fatalf("wire.Register() error = %v", err)
	}

	return app, deps
}

// NewHookedStore returns a store bound to app and registers United's hooks, so
// a test exercises the same record validators as serve. NewApp registers only
// the OnServe callback, which a test app never triggers.
func NewHookedStore(app core.App, deps *wire.Deps, clock state.Clock) *store.Store {
	st := store.New(app, deps.Config, deps.Logger, clock)
	hooks.Register(app, st, deps.Logger)

	return st
}

// testMasterKey returns 32 deterministic bytes for the master key.
func testMasterKey() []byte {
	key := make([]byte, testMasterKeyBytes)
	for i := range key {
		key[i] = byte(i)
	}

	return key
}

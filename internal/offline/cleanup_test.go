// SPDX-License-Identifier: MPL-2.0

package offline_test

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/jobs"
)

// orphanCount is one more than the default brake threshold.
const orphanCount = 101

// seedOrphans uploads n old, unreferenced state files and returns their keys.
func seedOrphans(t *testing.T, app core.App, n int) []string {
	t.Helper()

	collection, err := app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	fsys, err := app.NewFilesystem()
	if err != nil {
		t.Fatalf("open filesystem: %v", err)
	}

	defer func() { _ = fsys.Close() }()

	old := time.Now().UTC().Add(-48 * time.Hour)
	keys := make([]string, 0, n)

	for i := range n {
		key := fmt.Sprintf("%s/orphan%03d/state.json", collection.Id, i)
		if err := fsys.Upload([]byte("orphan-envelope"), key); err != nil {
			t.Fatalf("upload orphan %q: %v", key, err)
		}

		path := filepath.Join(app.DataDir(), core.LocalStorageDirName, filepath.FromSlash(key))
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("age orphan %q: %v", key, err)
		}

		keys = append(keys, key)
	}

	return keys
}

// orphanExists reports whether a local storage key exists.
func orphanExists(t *testing.T, app core.App, key string) bool {
	t.Helper()

	path := filepath.Join(app.DataDir(), core.LocalStorageDirName, filepath.FromSlash(key))

	_, err := os.Stat(path)
	if err == nil {
		return true
	}

	if os.IsNotExist(err) {
		return false
	}

	t.Fatalf("stat orphan %q: %v", key, err)

	return false
}

// discardLogger keeps offline command operational events out of test output.
func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// TestForcedCleanupIgnoresBrake proves the non-forced scan brakes above the
// threshold and the offline forced run deletes every candidate.
func TestForcedCleanupIgnoresBrake(t *testing.T) {
	f := newOfflineFixture(t)

	keys := seedOrphans(t, f.app, orphanCount)

	summary, err := jobs.RunOrphanReconciliationOnce(
		context.Background(),
		jobs.Deps{App: f.app, Config: f.deps.Config, Logger: discardLogger()},
		false,
	)
	if err != nil {
		t.Fatalf("non-forced scan error = %v", err)
	}

	if !summary.Braked {
		t.Fatalf("non-forced summary = %+v, want braked", summary)
	}

	if summary.Deleted != 0 {
		t.Errorf("non-forced summary deleted = %d, want 0", summary.Deleted)
	}

	out, errOut, err := runOffline(t, f.depsFor(), "cleanup", "--orphans", "--force")
	if err != nil {
		t.Fatalf("forced cleanup error = %v; stderr = %q", err, errOut)
	}

	for _, key := range keys {
		if orphanExists(t, f.app, key) {
			t.Errorf("candidate %q survived the forced cleanup", key)
		}
	}

	want := fmt.Sprintf(
		"orphans: listed=%d candidates=%d deleted=%d skipped=0 failed=0 braked=false",
		orphanCount, orphanCount, orphanCount,
	)
	if !strings.Contains(out, want) {
		t.Errorf("cleanup stdout = %q, want it to contain %q", out, want)
	}
}

// TestForcedCleanupNoAudit proves forced cleanup writes no audit event.
func TestForcedCleanupNoAudit(t *testing.T) {
	f := newOfflineFixture(t)

	keys := seedOrphans(t, f.app, 1)

	before, err := f.app.CountRecords("audit_events")
	if err != nil {
		t.Fatalf("count audit_events: %v", err)
	}

	_, errOut, err := runOffline(t, f.depsFor(), "cleanup", "--orphans", "--force")
	if err != nil {
		t.Fatalf("forced cleanup error = %v; stderr = %q", err, errOut)
	}

	after, err := f.app.CountRecords("audit_events")
	if err != nil {
		t.Fatalf("count audit_events: %v", err)
	}

	if after != before {
		t.Errorf("audit_events rows = %d, want the unchanged %d", after, before)
	}

	if orphanExists(t, f.app, keys[0]) {
		t.Error("orphan survived forced cleanup")
	}
}

// TestCleanupRequiresOrphans proves cleanup rejects a missing --orphans and a
// bare --force.
func TestCleanupRequiresOrphans(t *testing.T) {
	f := newOfflineFixture(t)

	for _, args := range [][]string{
		{"cleanup"},
		{"cleanup", "--force"},
	} {
		_, _, err := runOffline(t, f.depsFor(), args...)
		if err == nil {
			t.Fatalf("%v error = nil, want a flag validation failure", args)
		}

		if !strings.Contains(err.Error(), "--orphans") {
			t.Errorf("%v error = %q, want it to mention --orphans", args, err)
		}
	}
}

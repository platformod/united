// SPDX-License-Identifier: MPL-2.0

package offline_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/platformod/united/internal/offline"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const (
	// offlineFixtureActor labels the superuser that seeds verify fixtures.
	offlineFixtureActor = "offline-fixture"
)

// offlineFixture is one migrated app with a store and an active group.
type offlineFixture struct {
	app     core.App
	deps    *wire.Deps
	store   *store.Store
	groupID string
}

// newOfflineFixture builds a migrated app and one active group.
func newOfflineFixture(t *testing.T) *offlineFixture {
	t.Helper()

	app, wireDeps := integration.NewApp(t)

	if err := wire.KeyGate(app, wireDeps.Config); err != nil {
		t.Fatalf("wire.KeyGate() error = %v", err)
	}

	st := store.New(app, wireDeps.Config, nil, nil)

	group, _, err := st.CreateGroup(context.Background(), store.Actor{
		Type: "superuser",
		ID:   offlineFixtureActor,
	}, "verify-group")
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	return &offlineFixture{
		app:     app,
		deps:    wireDeps,
		store:   st,
		groupID: group.ID,
	}
}

// depsFor returns the offline command dependencies.
func (f *offlineFixture) depsFor() offline.Deps {
	return offline.Deps{App: f.app, Config: f.deps.Config}
}

// publish stores one version under the fixture group.
func (f *offlineFixture) publish(t *testing.T, name string, n int) store.Version {
	t.Helper()

	version, err := f.store.Publish(
		context.Background(),
		f.groupID,
		name,
		[]byte(fmt.Sprintf(`{"state":%q,"version":%d}`, name, n)),
		"",
		store.Actor{Type: "superuser", ID: offlineFixtureActor},
	)
	if err != nil {
		t.Fatalf("Publish(%q) error = %v", name, err)
	}

	return version
}

// tombstone marks one state deleted while retaining its versions.
func (f *offlineFixture) tombstone(t *testing.T, name string) {
	t.Helper()

	if err := f.store.Tombstone(
		context.Background(),
		f.groupID,
		name,
		"",
		store.Actor{Type: "superuser", ID: offlineFixtureActor},
	); err != nil {
		t.Fatalf("Tombstone(%q) error = %v", name, err)
	}
}

// versionFile returns the local path of one version's encrypted file.
func (f *offlineFixture) versionFile(t *testing.T, version store.Version) string {
	t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	return filepath.Join(
		f.app.DataDir(),
		core.LocalStorageDirName,
		collection.Id,
		version.ID,
		version.FileName,
	)
}

// dbSnapshot captures the state metadata a verify run must not change.
func (f *offlineFixture) dbSnapshot(t *testing.T) map[string]string {
	t.Helper()

	snapshot := map[string]string{}

	versions, err := f.app.FindAllRecords("state_versions")
	if err != nil {
		t.Fatalf("list state_versions: %v", err)
	}

	for _, record := range versions {
		snapshot["version/"+record.Id] = strings.Join([]string{
			record.GetString("logical_state"),
			record.GetString("file"),
			fmt.Sprintf("%d", record.GetInt64("plaintext_bytes")),
			record.GetString("sha256"),
			record.GetString("non_current_at"),
		}, "|")
	}

	states, err := f.app.FindAllRecords("logical_states")
	if err != nil {
		t.Fatalf("list logical_states: %v", err)
	}

	for _, record := range states {
		snapshot["state/"+record.Id] = strings.Join([]string{
			record.GetString("group"),
			record.GetString("name"),
			record.GetString("status"),
			record.GetString("current_version"),
			record.GetString("tombstoned_at"),
		}, "|")
	}

	return snapshot
}

// fileSnapshot captures the digest of every stored file.
func (f *offlineFixture) fileSnapshot(t *testing.T) map[string]string {
	t.Helper()

	root := filepath.Join(f.app.DataDir(), core.LocalStorageDirName)
	snapshot := map[string]string{}
	paths := []string{}

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if !entry.IsDir() {
			paths = append(paths, path)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk storage: %v", err)
	}

	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %q: %v", path, err)
		}

		relative, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatalf("relative path for %q: %v", path, err)
		}

		digest := sha256.Sum256(body)
		snapshot[relative] = hex.EncodeToString(digest[:])
	}

	return snapshot
}

// TestVerifyAllVersions proves verify checks current, superseded, and
// tombstoned history and reports a clean summary.
func TestVerifyAllVersions(t *testing.T) {
	f := newOfflineFixture(t)

	first := f.publish(t, "prod", 1)
	second := f.publish(t, "prod", 2)
	retained := f.publish(t, "legacy", 1)

	f.tombstone(t, "legacy")

	out, errOut, err := runOffline(t, f.depsFor(), "verify")
	if err != nil {
		t.Fatalf("verify error = %v; stderr = %q", err, errOut)
	}

	if errOut != "" {
		t.Fatalf("verify stderr = %q, want empty", errOut)
	}

	if !strings.Contains(out, "verified 3 versions: 0 failed") {
		t.Fatalf("verify stdout = %q, want a clean three-version summary", out)
	}

	for _, version := range []store.Version{first, second, retained} {
		if strings.Contains(out, version.ID) {
			t.Errorf("verify reported healthy version %q as a failure", version.ID)
		}
	}
}

// TestVerifyReportsOnly proves tampering with a retained file makes verify
// report that version and change no metadata or file.
func TestVerifyReportsOnly(t *testing.T) {
	f := newOfflineFixture(t)

	f.publish(t, "prod", 1)
	retained := f.publish(t, "legacy", 1)

	f.tombstone(t, "legacy")

	dbBefore := f.dbSnapshot(t)

	path := f.versionFile(t, retained)
	if err := os.WriteFile(path, []byte("tampered-envelope"), 0o600); err != nil {
		t.Fatalf("tamper retained version: %v", err)
	}

	filesBefore := f.fileSnapshot(t)

	out, _, err := runOffline(t, f.depsFor(), "verify")
	if err == nil {
		t.Fatal("verify with a tampered version error = nil, want a failure")
	}

	want := fmt.Sprintf("version %s state %s group %s failed: ", retained.ID, retained.StateID, f.groupID)
	if !strings.Contains(out, want) {
		t.Errorf("verify stdout = %q, want it to contain %q", out, want)
	}

	if !strings.Contains(out, "verified 2 versions: 1 failed") {
		t.Errorf("verify stdout = %q, want a one-failure summary", out)
	}

	dbAfter := f.dbSnapshot(t)
	if fmt.Sprint(dbAfter) != fmt.Sprint(dbBefore) {
		t.Errorf("verify changed metadata:\nbefore %v\nafter  %v", dbBefore, dbAfter)
	}

	filesAfter := f.fileSnapshot(t)
	if fmt.Sprint(filesAfter) != fmt.Sprint(filesBefore) {
		t.Error("verify changed stored file bytes")
	}
}

// TestVerifyNoOTel proves verify succeeds with an unreachable OTLP endpoint and
// leaves the global providers untouched.
func TestVerifyNoOTel(t *testing.T) {
	tracer := otel.GetTracerProvider()
	meter := otel.GetMeterProvider()

	t.Cleanup(func() {
		otel.SetTracerProvider(tracer)
		otel.SetMeterProvider(meter)
	})

	otel.SetTracerProvider(tracenoop.NewTracerProvider())
	otel.SetMeterProvider(metricnoop.NewMeterProvider())

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")

	beforeTracer := otel.GetTracerProvider()
	beforeMeter := otel.GetMeterProvider()

	f := newOfflineFixture(t)
	f.publish(t, "prod", 1)

	out, errOut, err := runOffline(t, f.depsFor(), "verify")
	if err != nil {
		t.Fatalf("verify error = %v; stderr = %q", err, errOut)
	}

	if !strings.Contains(out, "verified 1 versions: 0 failed") {
		t.Fatalf("verify stdout = %q, want a clean summary", out)
	}

	if got := otel.GetTracerProvider(); got != beforeTracer {
		t.Fatal("verify replaced the global tracer provider")
	}

	if got := otel.GetMeterProvider(); got != beforeMeter {
		t.Fatal("verify replaced the global meter provider")
	}
}

// SPDX-License-Identifier: MPL-2.0

package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/filesystem"

	"github.com/platformod/united/internal/jobs"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/tests/integration"
)

// Orphan-scan operational events from the telemetry registry.
const (
	orphanRunEvent         = "united.orphan_scan.run"
	orphanBrakeEvent       = "united.orphan_scan.brake"
	orphanItemFailureEvent = "united.orphan_scan.item_failure"

	orphanFixturePassword = "orphan-fixture-password-1234567890"
)

// orphanBaseTime pins the clock for local-filesystem tests.
var orphanBaseTime = time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)

// orphanClock is a mutable state.Clock for the scan's age comparison.
type orphanClock struct {
	now time.Time
}

// Now returns the pinned instant.
func (c *orphanClock) Now() time.Time { return c.now }

// Set moves the clock to t.
func (c *orphanClock) Set(t time.Time) { c.now = t }

// orphanFixture is one migrated app, a filesystem reachable through both the
// fixture and app.NewFilesystem, and a group that can publish committed state.
type orphanFixture struct {
	t            *testing.T
	app          *pbtests.TestApp
	deps         jobs.Deps
	clock        *orphanClock
	store        *store.Store
	logs         *bytes.Buffer
	fs           *filesystem.System
	collectionID string
	groupID      string
	ownerID      string
}

// newOrphanFixture builds a local-filesystem fixture pinned to orphanBaseTime.
func newOrphanFixture(t *testing.T) *orphanFixture {
	t.Helper()

	return newOrphanFixtureAt(t, orphanBaseTime, nil)
}

// newOrphanFixtureAt builds a fixture at now. configure runs after the app is
// bootstrapped and before the fixture filesystem is opened, so it can switch to
// S3 settings.
func newOrphanFixtureAt(t *testing.T, now time.Time, configure func(*testing.T, *pbtests.TestApp)) *orphanFixture {
	t.Helper()

	app, wireDeps := integration.NewApp(t)

	if configure != nil {
		configure(t, app)
	}

	clock := &orphanClock{now: now}
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	deps := jobs.Deps{App: app, Logger: logger, Clock: clock, Config: wireDeps.Config}

	fsys, err := app.NewFilesystem()
	if err != nil {
		t.Fatalf("NewFilesystem() error = %v", err)
	}

	t.Cleanup(func() { _ = fsys.Close() })

	collection, err := app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		t.Fatalf("find state_versions collection: %v", err)
	}

	f := &orphanFixture{
		t:            t,
		app:          app,
		deps:         deps,
		clock:        clock,
		store:        store.New(app, deps.Config, deps.Logger, clock),
		logs:         logs,
		fs:           fsys,
		collectionID: collection.Id,
	}

	owner := f.createUser("orphan-owner@example.test")
	f.ownerID = owner.Id
	f.groupID = f.createGroup("orphan-group")

	return f
}

// createUser saves one verified user.
func (f *orphanFixture) createUser(email string) *core.Record {
	f.t.Helper()

	users, err := f.app.FindCollectionByNameOrId("users")
	if err != nil {
		f.t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail(email)
	record.SetPassword(orphanFixturePassword)
	record.Set("verified", true)

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save user: %v", err)
	}

	return record
}

// createGroup creates one group through the governed store path.
func (f *orphanFixture) createGroup(name string) string {
	f.t.Helper()

	group, _, err := f.store.CreateGroup(context.Background(), store.Actor{
		Type: "user",
		ID:   f.ownerID,
	}, name)
	if err != nil {
		f.t.Fatalf("CreateGroup(%q) error = %v", name, err)
	}

	return group.ID
}

// publish writes one committed version through the store, so its file is
// referenced by a state_versions row.
func (f *orphanFixture) publish(name, body string) store.Version {
	f.t.Helper()

	version, err := f.store.Publish(context.Background(), f.groupID, name, []byte(body), "", store.Actor{
		Type: "user",
		ID:   f.ownerID,
	})
	if err != nil {
		f.t.Fatalf("Publish(%q) error = %v", name, err)
	}

	return version
}

// versionKey returns a committed version's storage key.
func (f *orphanFixture) versionKey(version store.Version) string {
	return f.collectionID + "/" + version.ID + "/" + version.FileName
}

// createOrphan uploads one object under the state_versions prefix.
func (f *orphanFixture) createOrphan(recordID, filename string) string {
	f.t.Helper()

	key := f.collectionID + "/" + recordID + "/" + filename

	if err := f.fs.Upload([]byte("orphan-envelope"), key); err != nil {
		f.t.Fatalf("upload orphan %q: %v", key, err)
	}

	return key
}

// ageLocal sets a local object's modification time.
func (f *orphanFixture) ageLocal(key string, modTime time.Time) {
	f.t.Helper()

	path := filepath.Join(f.app.DataDir(), core.LocalStorageDirName, filepath.FromSlash(key))
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		f.t.Fatalf("age %q: %v", key, err)
	}
}

// commitVersionAt saves a state_versions record with a chosen ID, then points
// its file field at an existing object so collectionID/recordID/filename is
// committed. The raw update only simulates the race fixture; PocketBase
// randomizes uploaded filenames, so a normal Save cannot produce this state.
func (f *orphanFixture) commitVersionAt(recordID, stateID, filename string) {
	f.t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		f.t.Fatalf("find state_versions collection: %v", err)
	}

	body := "mid-run-envelope"

	file, err := filesystem.NewFileFromBytes([]byte(body), filename)
	if err != nil {
		f.t.Fatalf("build committed file: %v", err)
	}

	record := core.NewRecord(collection)
	record.Id = recordID
	record.Set("logical_state", stateID)
	record.Set("file", file)
	record.Set("plaintext_bytes", int64(len(body)))
	record.Set("sha256", strings.Repeat("b", 64))

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save mid-run version: %v", err)
	}

	if _, err := f.app.DB().
		NewQuery("UPDATE state_versions SET file = {:file} WHERE id = {:id}").
		Bind(dbx.Params{"file": filename, "id": recordID}).
		Execute(); err != nil {
		f.t.Fatalf("point mid-run version at %q: %v", filename, err)
	}
}

// exists reports whether a storage key is present.
func (f *orphanFixture) exists(key string) bool {
	f.t.Helper()

	ok, err := f.fs.Exists(key)
	if err != nil {
		f.t.Fatalf("exists %q: %v", key, err)
	}

	return ok
}

// setLimits shrinks the age guard, brake, and page size for one test.
func (f *orphanFixture) setLimits(minAge time.Duration, brakeMin, brakePercent, pageSize int) {
	f.t.Helper()

	restore := jobs.SetOrphanLimitsForTest(minAge, brakeMin, brakePercent, pageSize)
	f.t.Cleanup(restore)
}

// run executes one reconciliation pass.
func (f *orphanFixture) run(force bool) {
	f.t.Helper()

	jobs.RunOrphanReconciliation(context.Background(), f.deps, force)
}

// auditCount returns the number of audit_events rows.
func (f *orphanFixture) auditCount() int {
	f.t.Helper()

	count, err := f.app.CountRecords("audit_events")
	if err != nil {
		f.t.Fatalf("count audit_events: %v", err)
	}

	return int(count)
}

// orphanEvent is one captured operational record reduced to asserted fields.
type orphanEvent struct {
	Event      string `json:"otel.event.name"`
	Outcome    string `json:"united.outcome"`
	Listed     int    `json:"united.count.listed"`
	Candidates int    `json:"united.count.candidates"`
	Deleted    int    `json:"united.count.deleted"`
	Skipped    int    `json:"united.count.skipped"`
	Failed     int    `json:"united.count.failed"`
	Threshold  int    `json:"united.threshold"`
	RecordID   string `json:"united.record.id"`
	ErrorType  string `json:"error.type"`
}

// events decodes every captured operational record.
func (f *orphanFixture) events() []orphanEvent {
	f.t.Helper()

	var events []orphanEvent

	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		if line == "" {
			continue
		}

		var event orphanEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			f.t.Fatalf("decode log line %q: %v", line, err)
		}

		events = append(events, event)
	}

	return events
}

// runs returns every orphan scan run event in order.
func (f *orphanFixture) runs() []orphanEvent {
	f.t.Helper()

	var runs []orphanEvent

	for _, event := range f.events() {
		if event.Event == orphanRunEvent {
			runs = append(runs, event)
		}
	}

	return runs
}

// summary returns the single orphan scan run event.
func (f *orphanFixture) summary() orphanEvent {
	f.t.Helper()

	runs := f.runs()
	if len(runs) != 1 {
		f.t.Fatalf("orphan run events = %d, want 1 (events: %+v)", len(runs), f.events())
	}

	return runs[0]
}

// lastRun returns the final orphan scan run event.
func (f *orphanFixture) lastRun() orphanEvent {
	f.t.Helper()

	runs := f.runs()
	if len(runs) == 0 {
		f.t.Fatalf("no orphan run event (events: %+v)", f.events())
	}

	return runs[len(runs)-1]
}

// brakes returns every brake event.
func (f *orphanFixture) brakes() []orphanEvent {
	f.t.Helper()

	var brakes []orphanEvent

	for _, event := range f.events() {
		if event.Event == orphanBrakeEvent {
			brakes = append(brakes, event)
		}
	}

	return brakes
}

// itemFailures counts item-failure events.
func (f *orphanFixture) itemFailures() int {
	f.t.Helper()

	count := 0

	for _, event := range f.events() {
		if event.Event == orphanItemFailureEvent {
			count++
		}
	}

	return count
}

// seedCandidates creates n old orphan objects and returns their keys.
func (f *orphanFixture) seedCandidates(n int) []string {
	f.t.Helper()

	keys := make([]string, 0, n)

	for i := range n {
		key := f.createOrphan(fmt.Sprintf("orphan%03d", i), "state.json")
		f.ageLocal(key, orphanBaseTime.Add(-48*time.Hour))
		keys = append(keys, key)
	}

	return keys
}

// TestOrphanAgeGuard proves only objects older than the guard are candidates: a
// young orphan survives and an old orphan is deleted.
func TestOrphanAgeGuard(t *testing.T) {
	f := newOrphanFixture(t)

	young := f.createOrphan("youngrecord", "state.json")
	f.ageLocal(young, orphanBaseTime.Add(-time.Hour))

	old := f.createOrphan("oldrecord", "state.json")
	f.ageLocal(old, orphanBaseTime.Add(-48*time.Hour))

	f.run(false)

	if !f.exists(young) {
		t.Error("young orphan was deleted")
	}

	if f.exists(old) {
		t.Error("old orphan survived")
	}

	summary := f.summary()
	if summary.Listed != 2 || summary.Candidates != 1 || summary.Deleted != 1 {
		t.Errorf("summary = %+v, want listed 2, candidates 1, deleted 1", summary)
	}

	if summary.Failed != 0 || summary.Outcome != "success" {
		t.Errorf("summary = %+v, want a successful run", summary)
	}
}

// TestOrphanPrefixOnly proves the scan lists and deletes only under the
// state_versions collection prefix.
func TestOrphanPrefixOnly(t *testing.T) {
	f := newOrphanFixture(t)

	outside := "another-collection/record/state.json"
	if err := f.fs.Upload([]byte("outside"), outside); err != nil {
		t.Fatalf("upload outside object: %v", err)
	}

	f.ageLocal(outside, orphanBaseTime.Add(-48*time.Hour))

	root := "loose-file.json"
	if err := f.fs.Upload([]byte("loose"), root); err != nil {
		t.Fatalf("upload root object: %v", err)
	}

	f.ageLocal(root, orphanBaseTime.Add(-48*time.Hour))

	orphan := f.createOrphan("orphanrecord", "state.json")
	f.ageLocal(orphan, orphanBaseTime.Add(-48*time.Hour))

	f.run(false)

	if !f.exists(outside) {
		t.Error("object outside the collection prefix was deleted")
	}

	if !f.exists(root) {
		t.Error("root object outside the collection prefix was deleted")
	}

	if f.exists(orphan) {
		t.Error("orphan under the collection prefix survived")
	}

	if summary := f.summary(); summary.Listed != 1 {
		t.Errorf("listed = %d, want 1", summary.Listed)
	}
}

// TestOrphanCommittedSet proves a committed version's file survives even when
// old, and that the scan writes no audit event.
func TestOrphanCommittedSet(t *testing.T) {
	f := newOrphanFixture(t)

	committed := f.publish("prod", `{"version":4}`)
	f.ageLocal(f.versionKey(committed), orphanBaseTime.Add(-72*time.Hour))

	orphan := f.createOrphan("orphanrecord", "state.json")
	f.ageLocal(orphan, orphanBaseTime.Add(-48*time.Hour))

	before := f.auditCount()

	f.run(false)

	after := f.auditCount()
	if after != before {
		t.Errorf("audit_events rows = %d, want the unchanged %d", after, before)
	}

	if !f.exists(f.versionKey(committed)) {
		t.Error("committed version file was deleted")
	}

	if f.exists(orphan) {
		t.Error("orphan survived")
	}

	summary := f.summary()
	if summary.Listed != 2 || summary.Candidates != 1 || summary.Deleted != 1 {
		t.Errorf("summary = %+v, want listed 2, candidates 1, deleted 1", summary)
	}
}

// TestOrphanIdempotentDelete proves deleting an already-absent key succeeds.
func TestOrphanIdempotentDelete(t *testing.T) {
	f := newOrphanFixture(t)

	orphan := f.createOrphan("vanishingrecord", "state.json")
	f.ageLocal(orphan, orphanBaseTime.Add(-48*time.Hour))

	restore := jobs.SetOrphanBeforeDeleteForTest(func(key string) {
		if err := f.fs.Delete(key); err != nil {
			t.Errorf("remove candidate %q before delete: %v", key, err)
		}
	})
	t.Cleanup(restore)

	f.run(false)

	if f.exists(orphan) {
		t.Error("candidate still exists")
	}

	summary := f.summary()
	if summary.Deleted != 1 || summary.Failed != 0 {
		t.Errorf("summary = %+v, want deleted 1, failed 0", summary)
	}

	if failures := f.itemFailures(); failures != 0 {
		t.Errorf("item failure events = %d, want 0", failures)
	}
}

// TestOrphanScanPagesVersions proves the committed set spans every page: with a
// page size of two, five old committed versions all survive.
func TestOrphanScanPagesVersions(t *testing.T) {
	f := newOrphanFixture(t)
	f.setLimits(24*time.Hour, 100, 5, 2)

	keys := make([]string, 0, 5)

	for i := range 5 {
		version := f.publish("prod", fmt.Sprintf(`{"version":%d}`, i))
		key := f.versionKey(version)
		f.ageLocal(key, orphanBaseTime.Add(-48*time.Hour))
		keys = append(keys, key)
	}

	f.run(false)

	for _, key := range keys {
		if !f.exists(key) {
			t.Errorf("committed version %q was deleted", key)
		}
	}

	summary := f.summary()
	if summary.Listed != 5 || summary.Candidates != 0 || summary.Deleted != 0 {
		t.Errorf("summary = %+v, want listed 5, candidates 0, deleted 0", summary)
	}
}

// TestBrakeThreshold proves more than max(100, 5% of listed) candidates trips the
// brake, deletes nothing, and reports both counts.
func TestBrakeThreshold(t *testing.T) {
	f := newOrphanFixture(t)

	f.seedCandidates(101)

	f.run(false)

	summary := f.summary()
	if summary.Outcome != "braked" {
		t.Errorf("outcome = %q, want %q", summary.Outcome, "braked")
	}

	if summary.Listed != 101 || summary.Candidates != 101 || summary.Deleted != 0 {
		t.Errorf("summary = %+v, want listed 101, candidates 101, deleted 0", summary)
	}

	brakes := f.brakes()
	if len(brakes) != 1 {
		t.Fatalf("brake events = %d, want 1", len(brakes))
	}

	if brakes[0].Threshold != 100 {
		t.Errorf("threshold = %d, want 100", brakes[0].Threshold)
	}

	if brakes[0].Listed != 101 || brakes[0].Candidates != 101 {
		t.Errorf("brake event = %+v, want listed 101, candidates 101", brakes[0])
	}
}

// TestBrakeStopsAll proves a braked run leaves every candidate in place.
func TestBrakeStopsAll(t *testing.T) {
	f := newOrphanFixture(t)

	keys := f.seedCandidates(101)

	f.run(false)

	for _, key := range keys {
		if !f.exists(key) {
			t.Errorf("candidate %q was deleted under the brake", key)
		}
	}

	if summary := f.summary(); summary.Outcome != "braked" || summary.Deleted != 0 {
		t.Errorf("summary = %+v, want braked with zero deletes", summary)
	}
}

// TestForcedCleanup proves force bypasses the brake and deletes the candidates.
func TestForcedCleanup(t *testing.T) {
	f := newOrphanFixture(t)

	keys := f.seedCandidates(101)

	f.run(false)

	if summary := f.lastRun(); summary.Outcome != "braked" {
		t.Fatalf("unforced outcome = %q, want %q", summary.Outcome, "braked")
	}

	f.run(true)

	for _, key := range keys {
		if f.exists(key) {
			t.Errorf("candidate %q survived the forced run", key)
		}
	}

	summary := f.lastRun()
	if summary.Deleted != 101 || summary.Failed != 0 || summary.Outcome != "success" {
		t.Errorf("forced summary = %+v, want deleted 101 and success", summary)
	}
}

// TestOrphanMissingAppLogs proves a missing app dependency is visible instead
// of a silent return.
func TestOrphanMissingAppLogs(t *testing.T) {
	f := newOrphanFixture(t)

	deps := f.deps
	deps.App = nil

	jobs.RunOrphanReconciliation(context.Background(), deps, false)

	if !strings.Contains(f.logs.String(), "app dependency is missing") {
		t.Error("missing app dependency was not logged")
	}

	if runs := f.runs(); len(runs) != 0 {
		t.Errorf("orphan run events = %d, want 0", len(runs))
	}
}

// TestOrphanInterruptedReportsPartial proves a canceled run reports partial,
// counts the remaining candidates as skipped, and never claims success.
func TestOrphanInterruptedReportsPartial(t *testing.T) {
	f := newOrphanFixture(t)
	f.seedCandidates(3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	restore := jobs.SetOrphanBeforeDeleteForTest(func(string) { cancel() })
	t.Cleanup(restore)

	jobs.RunOrphanReconciliation(ctx, f.deps, false)

	summary := f.summary()
	if summary.Outcome != "partial" {
		t.Errorf("outcome = %q, want %q", summary.Outcome, "partial")
	}

	if summary.Candidates != 3 || summary.Deleted != 1 || summary.Skipped != 2 || summary.Failed != 0 {
		t.Errorf("summary = %+v, want candidates 3, deleted 1, skipped 2, failed 0", summary)
	}

	if summary.Deleted+summary.Skipped+summary.Failed != summary.Candidates {
		t.Errorf("deleted+skipped+failed = %d, want candidates %d",
			summary.Deleted+summary.Skipped+summary.Failed, summary.Candidates)
	}
}

// TestOrphanCommittedMidRunSkipped proves a candidate that becomes committed
// after the committed set is built is skipped and reported, not deleted.
func TestOrphanCommittedMidRunSkipped(t *testing.T) {
	f := newOrphanFixture(t)
	f.publish("prod", `{"version":4}`)

	logical, err := f.app.FindFirstRecordByFilter("logical_states", "")
	if err != nil {
		t.Fatalf("find logical state: %v", err)
	}

	const recordID = "committedltr001"

	candidate := f.createOrphan(recordID, "state.json")
	f.ageLocal(candidate, orphanBaseTime.Add(-48*time.Hour))

	committed := false

	restore := jobs.SetOrphanAfterCommittedSetForTest(func() {
		if committed {
			return
		}

		committed = true

		f.commitVersionAt(recordID, logical.Id, "state.json")
	})
	t.Cleanup(restore)

	f.run(false)

	summary := f.summary()
	if summary.Candidates != 1 || summary.Skipped != 1 || summary.Deleted != 0 || summary.Failed != 0 {
		t.Errorf("summary = %+v, want candidates 1, skipped 1, deleted 0, failed 0", summary)
	}

	if summary.Outcome != "success" {
		t.Errorf("outcome = %q, want %q", summary.Outcome, "success")
	}

	if !f.exists(candidate) {
		t.Error("candidate that became committed mid-run was deleted")
	}

	if summary.Deleted+summary.Skipped+summary.Failed != summary.Candidates {
		t.Errorf("deleted+skipped+failed = %d, want candidates %d",
			summary.Deleted+summary.Skipped+summary.Failed, summary.Candidates)
	}
}

// TestOrphanLocalAndS3 runs the same orphan-versus-committed scenario on local
// storage and, when one is configured and reachable, on LocalStack S3.
func TestOrphanLocalAndS3(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		f := newOrphanFixture(t)

		committed := f.publish("prod", `{"version":4}`)
		f.ageLocal(f.versionKey(committed), orphanBaseTime.Add(-72*time.Hour))

		old := f.createOrphan("oldrecord", "state.json")
		f.ageLocal(old, orphanBaseTime.Add(-48*time.Hour))

		young := f.createOrphan("youngrecord", "state.json")
		f.ageLocal(young, orphanBaseTime.Add(-time.Minute))

		f.run(false)

		assertStorageScenario(t, f, committed, old, young)
	})

	t.Run("s3", func(t *testing.T) {
		cfg, ok := localstackS3(t)
		if !ok {
			if strings.EqualFold(os.Getenv("UNITED_TEST_S3_REQUIRED"), "true") {
				t.Fatal("S3 backend is required by UNITED_TEST_S3_REQUIRED=true but is not available")
			}

			t.Skip("S3 backend is not available; set UNITED_TEST_S3_ENDPOINT and start LocalStack to run this subtest")
		}

		f := newOrphanFixtureAt(t, time.Now().UTC(), configureS3(cfg))
		committed := f.publish("prod", `{"version":4}`)

		old := f.createOrphan("oldrecord", "state.json")

		// S3 object ModTime is the upload time. Move the scan clock forward so
		// the object is more than the 24-hour guard old.
		f.clock.Set(time.Now().UTC().Add(48 * time.Hour))
		f.run(false)

		if f.exists(old) {
			t.Error("old S3 orphan survived")
		}

		if !f.exists(f.versionKey(committed)) {
			t.Error("committed S3 version file was deleted")
		}

		// A freshly written object is younger than the guard on the next run.
		young := f.createOrphan("youngrecord", "state.json")
		f.clock.Set(time.Now().UTC())
		f.run(false)

		if !f.exists(young) {
			t.Error("young S3 orphan was deleted")
		}
	})
}

// assertStorageScenario checks the shared local and S3 outcome.
func assertStorageScenario(t *testing.T, f *orphanFixture, committed store.Version, old, young string) {
	t.Helper()

	if !f.exists(f.versionKey(committed)) {
		t.Error("committed version file was deleted")
	}

	if f.exists(old) {
		t.Error("old orphan survived")
	}

	if !f.exists(young) {
		t.Error("young orphan was deleted")
	}

	summary := f.summary()
	if summary.Listed != 3 || summary.Candidates != 1 || summary.Deleted != 1 {
		t.Errorf("summary = %+v, want listed 3, candidates 1, deleted 1", summary)
	}
}

// s3TestConfig is the S3 endpoint the S3 subtest talks to.
type s3TestConfig struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	Secret    string
}

// localstackS3 resolves the S3 settings from the environment with LocalStack
// defaults and reports whether the endpoint and bucket are usable. It never
// fails the test; an unavailable backend is a skip with a logged reason.
func localstackS3(t *testing.T) (s3TestConfig, bool) {
	t.Helper()

	cfg := s3TestConfig{
		Endpoint:  envOr("UNITED_TEST_S3_ENDPOINT", "http://127.0.0.1:4566"),
		Bucket:    envOr("UNITED_TEST_S3_BUCKET", "united-test"),
		Region:    envOr("UNITED_TEST_S3_REGION", "us-east-1"),
		AccessKey: envOr("UNITED_TEST_S3_ACCESS_KEY", "test"),
		Secret:    envOr("UNITED_TEST_S3_SECRET", "test"),
	}

	parsed, err := url.Parse(cfg.Endpoint)
	if err != nil {
		t.Logf("S3 endpoint %q is invalid: %v", cfg.Endpoint, err)

		return cfg, false
	}

	conn, err := net.DialTimeout("tcp", parsed.Host, 300*time.Millisecond)
	if err != nil {
		t.Logf("S3 endpoint %s is not reachable: %v", cfg.Endpoint, err)

		return cfg, false
	}

	_ = conn.Close()

	request, err := http.NewRequest(http.MethodPut, strings.TrimRight(cfg.Endpoint, "/")+"/"+cfg.Bucket, nil)
	if err != nil {
		t.Logf("build S3 bucket request: %v", err)

		return cfg, false
	}

	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Logf("create S3 bucket %q: %v", cfg.Bucket, err)

		return cfg, false
	}

	defer func() { _ = response.Body.Close() }()

	switch response.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusConflict:
		return cfg, true
	default:
		t.Logf("create S3 bucket %q returned status %d", cfg.Bucket, response.StatusCode)

		return cfg, false
	}
}

// configureS3 switches the app's filesystem to the given S3 backend.
func configureS3(cfg s3TestConfig) func(*testing.T, *pbtests.TestApp) {
	return func(t *testing.T, app *pbtests.TestApp) {
		t.Helper()

		settings := app.Settings()
		settings.S3.Enabled = true
		settings.S3.Bucket = cfg.Bucket
		settings.S3.Region = cfg.Region
		settings.S3.Endpoint = cfg.Endpoint
		settings.S3.AccessKey = cfg.AccessKey
		settings.S3.Secret = cfg.Secret
		settings.S3.ForcePathStyle = true

		if err := app.Save(settings); err != nil {
			t.Fatalf("save S3 settings: %v", err)
		}
	}
}

// envOr returns the environment value or fallback.
func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

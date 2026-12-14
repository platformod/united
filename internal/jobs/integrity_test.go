// SPDX-License-Identifier: MPL-2.0

package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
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

const (
	integrityRunEvent     = "united.integrity_scan.run"
	integrityFailureEvent = "united.integrity_scan.failure"

	integrityFixturePassword = "integrity-fixture-password-1234567890"

	integrityOutcomeSuccess = "success"
	integrityOutcomePartial = "partial"

	integrityClassMissing = "missing"
	integrityClassDecrypt = "decrypt"
	integrityClassLength  = "length"
	integrityClassDigest  = "digest"
)

// integrityBaseTime pins the clock for integrity fixtures.
var integrityBaseTime = time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)

// integrityFixture is one migrated app plus a group that can publish state.
type integrityFixture struct {
	t            *testing.T
	app          *pbtests.TestApp
	deps         jobs.Deps
	clock        *cleanupClock
	store        *store.Store
	logs         *bytes.Buffer
	fs           *filesystem.System
	collectionID string
	groupID      string
	ownerID      string
}

// newIntegrityFixture builds a migrated app with a captured operational logger
// and resets the process-wide rotation cursor.
func newIntegrityFixture(t *testing.T) *integrityFixture {
	t.Helper()

	app, wireDeps := integration.NewApp(t)
	clock := &cleanupClock{now: integrityBaseTime}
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

	jobs.ResetIntegrityCursorForTest()
	t.Cleanup(jobs.ResetIntegrityCursorForTest)

	f := &integrityFixture{
		t:            t,
		app:          app,
		deps:         deps,
		clock:        clock,
		store:        integration.NewHookedStore(app, wireDeps, clock),
		logs:         logs,
		fs:           fsys,
		collectionID: collection.Id,
	}

	owner := f.createUser("integrity-owner@example.test")
	f.ownerID = owner.Id
	f.groupID = f.createGroup("integrity-group")

	return f
}

// createUser saves one verified user.
func (f *integrityFixture) createUser(email string) *core.Record {
	f.t.Helper()

	users, err := f.app.FindCollectionByNameOrId("users")
	if err != nil {
		f.t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail(email)
	record.SetPassword(integrityFixturePassword)
	record.Set("verified", true)

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save user: %v", err)
	}

	return record
}

// createGroup creates one group through the governed store path.
func (f *integrityFixture) createGroup(name string) string {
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

// publish writes one committed version through the store.
func (f *integrityFixture) publish(name, body string) store.Version {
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

// tombstone deletes the named state through the store.
func (f *integrityFixture) tombstone(name string) {
	f.t.Helper()

	if err := f.store.Tombstone(context.Background(), f.groupID, name, "", store.Actor{
		Type: "user",
		ID:   f.ownerID,
	}); err != nil {
		f.t.Fatalf("Tombstone(%q) error = %v", name, err)
	}
}

// createEmptyState reserves a logical state name with no version.
func (f *integrityFixture) createEmptyState(name string) string {
	f.t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		f.t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", f.groupID)
	record.Set("name", name)
	record.Set("status", "empty")

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save empty state: %v", err)
	}

	return record.Id
}

// stateRecord loads the logical state for name.
func (f *integrityFixture) stateRecord(name string) *core.Record {
	f.t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"logical_states",
		"group = {:group} && name = {:name}",
		dbx.Params{"group": f.groupID, "name": name},
	)
	if err != nil {
		f.t.Fatalf("find state %q: %v", name, err)
	}

	return record
}

// createPurgedState reserves a purged state with no version and no pointer.
func (f *integrityFixture) createPurgedState(name string) string {
	f.t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		f.t.Fatalf("find logical_states collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", f.groupID)
	record.Set("name", name)
	record.Set("status", "purged")
	record.Set("purged_at", f.clock.Now())

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save purged state: %v", err)
	}

	return record.Id
}

// versionKey returns a version's storage key.
func (f *integrityFixture) versionKey(version store.Version) string {
	return f.collectionID + "/" + version.ID + "/" + version.FileName
}

// deleteFile removes a version's stored object.
func (f *integrityFixture) deleteFile(version store.Version) {
	f.t.Helper()

	if err := f.fs.Delete(f.versionKey(version)); err != nil {
		f.t.Fatalf("delete version file %q: %v", version.ID, err)
	}
}

// overwriteFile replaces a version's stored object.
func (f *integrityFixture) overwriteFile(version store.Version, body string) {
	f.t.Helper()

	if err := f.fs.Upload([]byte(body), f.versionKey(version)); err != nil {
		f.t.Fatalf("overwrite version file %q: %v", version.ID, err)
	}
}

// setPlaintextBytes rewrites one version's recorded length.
func (f *integrityFixture) setPlaintextBytes(versionID string, size int64) {
	f.t.Helper()

	if _, err := f.app.DB().
		NewQuery("UPDATE state_versions SET plaintext_bytes = {:size} WHERE id = {:id}").
		Bind(dbx.Params{"size": size, "id": versionID}).
		Execute(); err != nil {
		f.t.Fatalf("update plaintext_bytes: %v", err)
	}
}

// setDigest rewrites one version's recorded digest.
func (f *integrityFixture) setDigest(versionID, digest string) {
	f.t.Helper()

	if _, err := f.app.DB().
		NewQuery("UPDATE state_versions SET sha256 = {:digest} WHERE id = {:id}").
		Bind(dbx.Params{"digest": digest, "id": versionID}).
		Execute(); err != nil {
		f.t.Fatalf("update sha256: %v", err)
	}
}

// setLimits shrinks the batch and budget for one test.
func (f *integrityFixture) setLimits(batch int, budget time.Duration) {
	f.t.Helper()

	restore := jobs.SetIntegrityLimitsForTest(batch, budget)
	f.t.Cleanup(restore)
}

// run executes one integrity scan.
func (f *integrityFixture) run() {
	f.t.Helper()

	jobs.RunIntegrityScan(context.Background(), f.deps)
}

// integrityEvent is one captured operational record reduced to asserted fields.
type integrityEvent struct {
	Message    string `json:"msg"`
	Event      string `json:"otel.event.name"`
	Outcome    string `json:"united.outcome"`
	Checked    int    `json:"united.count.checked"`
	Failed     int    `json:"united.count.failed"`
	Remaining  int    `json:"united.count.remaining"`
	DurationMS int64  `json:"united.duration_ms"`
	VersionID  string `json:"united.version.id"`
	StateID    string `json:"united.state.id"`
	GroupID    string `json:"united.group.id"`
}

// events decodes every captured operational record.
func (f *integrityFixture) events() []integrityEvent {
	f.t.Helper()

	var events []integrityEvent

	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		if line == "" {
			continue
		}

		var event integrityEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			f.t.Fatalf("decode log line %q: %v", line, err)
		}

		events = append(events, event)
	}

	return events
}

// runEvents returns every integrity run summary.
func (f *integrityFixture) runEvents() []integrityEvent {
	f.t.Helper()

	var runs []integrityEvent

	for _, event := range f.events() {
		if event.Event == integrityRunEvent {
			runs = append(runs, event)
		}
	}

	return runs
}

// summary returns the single run summary.
func (f *integrityFixture) summary() integrityEvent {
	f.t.Helper()

	runs := f.runEvents()
	if len(runs) != 1 {
		f.t.Fatalf("run summaries = %d, want 1", len(runs))
	}

	return runs[0]
}

// failures returns every integrity failure event.
func (f *integrityFixture) failures() []integrityEvent {
	f.t.Helper()

	var failures []integrityEvent

	for _, event := range f.events() {
		if event.Event == integrityFailureEvent {
			failures = append(failures, event)
		}
	}

	return failures
}

// count returns the number of records in collection.
func (f *integrityFixture) count(collection string) int {
	f.t.Helper()

	records, err := f.app.FindRecordsByFilter(collection, "", "", 0, 0)
	if err != nil {
		f.t.Fatalf("count %s: %v", collection, err)
	}

	return len(records)
}

// snapshotRows serializes every row of collection in ID order.
func (f *integrityFixture) snapshotRows(collection string) string {
	f.t.Helper()

	records, err := f.app.FindAllRecords(collection)
	if err != nil {
		f.t.Fatalf("snapshot %s: %v", collection, err)
	}

	sort.Slice(records, func(i, j int) bool { return records[i].Id < records[j].Id })

	rows := make([]map[string]any, len(records))

	for i, record := range records {
		rows[i] = record.FieldsData()
	}

	encoded, err := json.Marshal(rows)
	if err != nil {
		f.t.Fatalf("encode %s snapshot: %v", collection, err)
	}

	return string(encoded)
}

// snapshotFiles serializes every stored state object and its bytes.
func (f *integrityFixture) snapshotFiles() map[string]string {
	f.t.Helper()

	objects, err := f.fs.List(f.collectionID + "/")
	if err != nil {
		f.t.Fatalf("list state files: %v", err)
	}

	files := make(map[string]string, len(objects))

	for _, object := range objects {
		reader, err := f.fs.GetReader(object.Key)
		if err != nil {
			f.t.Fatalf("read state file %q: %v", object.Key, err)
		}

		body, readErr := io.ReadAll(reader)
		_ = reader.Close()

		if readErr != nil {
			f.t.Fatalf("read state file %q: %v", object.Key, readErr)
		}

		files[object.Key] = string(body)
	}

	return files
}

// assertFailure proves one failure event carries the class and IDs without
// leaking the state document.
func (f *integrityFixture) assertFailure(
	class, body string,
	version store.Version,
	stateID string,
) {
	f.t.Helper()

	failures := f.failures()
	if len(failures) != 1 {
		f.t.Fatalf("failure events = %d, want 1", len(failures))
	}

	failure := failures[0]

	if failure.Outcome != class {
		f.t.Errorf("failure outcome = %q, want %q", failure.Outcome, class)
	}

	if failure.VersionID != version.ID {
		f.t.Errorf("failure version_id = %q, want %q", failure.VersionID, version.ID)
	}

	if failure.StateID != stateID {
		f.t.Errorf("failure state_id = %q, want %q", failure.StateID, stateID)
	}

	if failure.GroupID != f.groupID {
		f.t.Errorf("failure group_id = %q, want %q", failure.GroupID, f.groupID)
	}

	if strings.Contains(f.logs.String(), body) {
		f.t.Error("failure log contains state bytes")
	}
}

// TestIntegrityFixtureRegistersValidators proves the fixture binds the
// production record validators, so a future tightening cannot silently pass
// integrity tests.
func TestIntegrityFixtureRegistersValidators(t *testing.T) {
	f := newIntegrityFixture(t)

	stateID := f.createEmptyState("reserved")

	record, err := f.app.FindRecordById("logical_states", stateID)
	if err != nil {
		t.Fatalf("find state %q: %v", stateID, err)
	}

	record.Set("status", "active")

	if err := f.app.Save(record); err == nil {
		t.Fatal("active state without a current version was accepted")
	}
}

// TestIntegrityChecksCurrentOnly proves only active current versions are
// checked. Superseded, tombstoned, purged, and empty states are skipped.
func TestIntegrityChecksCurrentOnly(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	// The active state is published twice so its first version is superseded.
	superseded := f.publish("prod", "integrity-prod-v1-body")
	f.publish("prod", "integrity-prod-v2-body")

	gone := f.publish("gone", "integrity-gone-body")
	f.tombstone("gone")

	f.createPurgedState("purged")
	f.createEmptyState("reserved")

	// Tamper with every version the scan must skip. A wrong check would emit a
	// failure event for one of them.
	f.deleteFile(superseded)
	f.deleteFile(gone)

	f.run()

	summary := f.summary()
	if summary.Checked != 1 {
		t.Errorf("checked = %d, want only the active state's current version", summary.Checked)
	}

	if summary.Failed != 0 {
		t.Errorf("failed = %d, want 0", summary.Failed)
	}

	if summary.Remaining != 0 {
		t.Errorf("remaining = %d, want 0", summary.Remaining)
	}

	if summary.Outcome != integrityOutcomeSuccess {
		t.Errorf("outcome = %q, want %q", summary.Outcome, integrityOutcomeSuccess)
	}

	if got := len(f.failures()); got != 0 {
		t.Errorf("failure events = %d, want 0", got)
	}
}

// TestIntegrityReportsMissing proves a deleted current version file is reported
// as missing.
func TestIntegrityReportsMissing(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	const body = "integrity-missing-body-do-not-log"

	version := f.publish("prod", body)
	stateID := f.stateRecord("prod").Id
	f.deleteFile(version)

	f.run()

	f.assertFailure(integrityClassMissing, body, version, stateID)

	summary := f.summary()
	if summary.Checked != 1 {
		t.Errorf("checked = %d, want 1", summary.Checked)
	}

	if summary.Failed != 1 {
		t.Errorf("failed = %d, want 1", summary.Failed)
	}

	if summary.Outcome != integrityOutcomePartial {
		t.Errorf("outcome = %q, want %q", summary.Outcome, integrityOutcomePartial)
	}
}

// TestIntegrityReportsDecrypt proves a tampered envelope is reported as a
// decrypt failure.
func TestIntegrityReportsDecrypt(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	const body = "integrity-decrypt-body-do-not-log"

	version := f.publish("prod", body)
	stateID := f.stateRecord("prod").Id
	f.overwriteFile(version, "tampered-envelope-not-a-ciphertext")

	f.run()

	f.assertFailure(integrityClassDecrypt, body, version, stateID)
}

// TestIntegrityReportsLength proves a changed plaintext length is reported as a
// length failure.
func TestIntegrityReportsLength(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	const body = "integrity-length-body-do-not-log"

	version := f.publish("prod", body)
	stateID := f.stateRecord("prod").Id
	f.setPlaintextBytes(version.ID, version.PlaintextBytes+1)

	f.run()

	f.assertFailure(integrityClassLength, body, version, stateID)
}

// TestIntegrityReportsDigest proves a changed digest is reported as a digest
// failure.
func TestIntegrityReportsDigest(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	const body = "integrity-digest-body-do-not-log"

	version := f.publish("prod", body)
	stateID := f.stateRecord("prod").Id
	f.setDigest(version.ID, strings.Repeat("0", 64))

	f.run()

	f.assertFailure(integrityClassDigest, body, version, stateID)
}

// TestIntegrityNeverMutates proves a failing scan changes no state row and no
// stored file.
func TestIntegrityNeverMutates(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	f.publish("healthy", "integrity-healthy-body")

	missing := f.publish("missing", "integrity-missing-body")
	f.deleteFile(missing)

	short := f.publish("short", "integrity-short-body")
	f.setPlaintextBytes(short.ID, short.PlaintextBytes+5)

	wrong := f.publish("wrong", "integrity-wrong-body")
	f.setDigest(wrong.ID, strings.Repeat("f", 64))

	statesBefore := f.snapshotRows("logical_states")
	versionsBefore := f.snapshotRows("state_versions")
	filesBefore := f.snapshotFiles()

	f.run()

	if got := f.snapshotRows("logical_states"); got != statesBefore {
		t.Error("logical_states rows changed during a scan")
	}

	if got := f.snapshotRows("state_versions"); got != versionsBefore {
		t.Error("state_versions rows changed during a scan")
	}

	filesAfter := f.snapshotFiles()

	if len(filesAfter) != len(filesBefore) {
		t.Fatalf("stored files = %d, want %d", len(filesAfter), len(filesBefore))
	}

	for key, body := range filesBefore {
		if filesAfter[key] != body {
			t.Errorf("stored file %q changed during a scan", key)
		}
	}

	summary := f.summary()
	if summary.Checked != 4 {
		t.Errorf("checked = %d, want 4", summary.Checked)
	}

	if summary.Failed != 3 {
		t.Errorf("failed = %d, want 3", summary.Failed)
	}
}

// TestIntegrityScheduled proves the cron registration from Task 4.1 is intact.
func TestIntegrityScheduled(t *testing.T) {
	app, deps := integration.NewApp(t)

	restore := jobs.SetIntegrityInitialDelayForTest(time.Hour)
	t.Cleanup(restore)

	jobs.Register(app, jobs.Deps{
		App:    app,
		Logger: discardLogger(),
		Clock:  deps.Clock,
		Config: deps.Config,
	})

	expression, ok := cronExpressions(t, app)["integrity-scan"]
	if !ok {
		t.Fatal("cron job \"integrity-scan\" is not registered")
	}

	if expression != "37 4 * * *" {
		t.Errorf("integrity-scan expression = %q, want %q", expression, "37 4 * * *")
	}
}

// TestIntegrityRunsAfterServe proves Register schedules the one-shot run shortly
// after serve and it emits a summary.
func TestIntegrityRunsAfterServe(t *testing.T) {
	app, deps := integration.NewApp(t)

	buf := &safeBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	restore := jobs.SetIntegrityInitialDelayForTest(0)
	t.Cleanup(restore)

	jobs.Register(app, jobs.Deps{
		App:    app,
		Logger: logger,
		Clock:  deps.Clock,
		Config: deps.Config,
	})

	waitForEvent(t, buf, integrityRunEvent, 5*time.Second)
}

// TestIntegrityBatchLimit proves one run checks at most the batch size, reports
// the remainder, and the next run resumes from the oldest unchecked state.
func TestIntegrityBatchLimit(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(1, time.Minute)

	versions := []store.Version{
		f.publish("one", "integrity-one-body"),
		f.publish("two", "integrity-two-body"),
		f.publish("three", "integrity-three-body"),
	}

	for _, version := range versions {
		f.deleteFile(version)
	}

	wantRemaining := []int{2, 1, 0}

	for run, remaining := range wantRemaining {
		f.run()

		runs := f.runEvents()
		if len(runs) != run+1 {
			t.Fatalf("run summaries = %d, want %d", len(runs), run+1)
		}

		summary := runs[run]
		if summary.Checked != 1 {
			t.Errorf("run %d checked = %d, want 1", run+1, summary.Checked)
		}

		if summary.Remaining != remaining {
			t.Errorf("run %d remaining = %d, want %d", run+1, summary.Remaining, remaining)
		}

		if summary.Outcome != integrityOutcomePartial {
			t.Errorf("run %d outcome = %q, want %q", run+1, summary.Outcome, integrityOutcomePartial)
		}
	}

	checkedIDs := make(map[string]struct{})

	for _, failure := range f.failures() {
		checkedIDs[failure.VersionID] = struct{}{}
	}

	if len(checkedIDs) != len(versions) {
		t.Fatalf("distinct checked versions = %d, want %d", len(checkedIDs), len(versions))
	}

	// A fourth run wraps to the start of the rotation.
	f.run()

	runs := f.runEvents()
	if got := runs[len(runs)-1].Remaining; got != 2 {
		t.Errorf("wrapped run remaining = %d, want 2", got)
	}
}

// TestIntegrityBudget proves the wall-clock budget stops the scan before any
// check and reports a partial run.
func TestIntegrityBudget(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Nanosecond)

	f.publish("one", "integrity-budget-one")
	f.publish("two", "integrity-budget-two")

	statesBefore := f.snapshotRows("logical_states")
	versionsBefore := f.snapshotRows("state_versions")

	f.run()

	summary := f.summary()
	if summary.Checked != 0 {
		t.Errorf("checked = %d, want 0", summary.Checked)
	}

	if summary.Failed != 0 {
		t.Errorf("failed = %d, want 0", summary.Failed)
	}

	if summary.Remaining != 2 {
		t.Errorf("remaining = %d, want 2", summary.Remaining)
	}

	if summary.Outcome != integrityOutcomePartial {
		t.Errorf("outcome = %q, want %q", summary.Outcome, integrityOutcomePartial)
	}

	if got := f.snapshotRows("logical_states"); got != statesBefore {
		t.Error("logical_states rows changed during a budget-stopped scan")
	}

	if got := f.snapshotRows("state_versions"); got != versionsBefore {
		t.Error("state_versions rows changed during a budget-stopped scan")
	}
}

// TestIntegrityPassingScan proves a healthy scan checks every current version,
// emits one success summary, and emits no failure events.
func TestIntegrityPassingScan(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	f.publish("one", "integrity-passing-one")
	f.publish("two", "integrity-passing-two")

	f.run()

	summary := f.summary()
	if summary.Checked != 2 {
		t.Errorf("checked = %d, want 2", summary.Checked)
	}

	if summary.Failed != 0 {
		t.Errorf("failed = %d, want 0", summary.Failed)
	}

	if summary.Remaining != 0 {
		t.Errorf("remaining = %d, want 0", summary.Remaining)
	}

	if summary.Outcome != integrityOutcomeSuccess {
		t.Errorf("outcome = %q, want %q", summary.Outcome, integrityOutcomeSuccess)
	}

	if got := len(f.failures()); got != 0 {
		t.Errorf("failure events = %d, want 0", got)
	}
}

// TestIntegrityWritesNoAudit proves the scan writes no audit_events row.
func TestIntegrityWritesNoAudit(t *testing.T) {
	f := newIntegrityFixture(t)
	f.setLimits(100, time.Minute)

	f.publish("prod", "integrity-no-audit-body")

	before := f.count("audit_events")

	f.run()

	if after := f.count("audit_events"); after != before {
		t.Errorf("audit_events rows = %d, want the unchanged %d", after, before)
	}
}

// safeBuffer is a mutex-protected log sink safe to read while the one-shot scan
// writes.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p under the lock.
func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// String returns the buffered content under the lock.
func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// waitForEvent waits for the named event to appear in the buffer.
func waitForEvent(t *testing.T, buf *safeBuffer, event string, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), event) {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("event %q did not appear within %s", event, timeout)
}

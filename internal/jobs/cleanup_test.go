// SPDX-License-Identifier: MPL-2.0

package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

const (
	cleanupRunEvent         = "united.cleanup.run"
	cleanupItemFailureEvent = "united.cleanup.item_failure"

	cleanupPhaseGroupPurge       = "group_purge"
	cleanupPhaseVersionRetention = "version_retention"

	cleanupCredentialPassword = "cleanup-fixture-password-1234567890"
)

var cleanupBaseTime = time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)

// cleanupClock is a mutable state.Clock so a test controls eligibility.
type cleanupClock struct {
	now time.Time
}

// Now returns the pinned instant.
func (c *cleanupClock) Now() time.Time { return c.now }

// Set moves the clock to t.
func (c *cleanupClock) Set(t time.Time) { c.now = t }

// cleanupFixture is one migrated app plus the jobs dependencies a run needs.
type cleanupFixture struct {
	t     *testing.T
	app   *pbtests.TestApp
	deps  jobs.Deps
	clock *cleanupClock
	store *store.Store
	logs  *bytes.Buffer
}

// newCleanupFixture builds a migrated app, a mutable clock, and a captured
// operational logger.
func newCleanupFixture(t *testing.T) *cleanupFixture {
	t.Helper()

	app, wireDeps := integration.NewApp(t)
	clock := &cleanupClock{now: cleanupBaseTime}
	logs := &bytes.Buffer{}

	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	deps := jobs.Deps{App: app, Logger: logger, Clock: clock, Config: wireDeps.Config}

	return &cleanupFixture{
		t:     t,
		app:   app,
		deps:  deps,
		clock: clock,
		store: integration.NewHookedStore(app, wireDeps, clock),
		logs:  logs,
	}
}

// run executes one retention-cleanup pass.
func (f *cleanupFixture) run() {
	f.t.Helper()

	jobs.RunRetentionCleanup(context.Background(), f.deps)
}

// setLimits shrinks the batch sizes and budget for this test.
func (f *cleanupFixture) setLimits(groups, versions int, budget time.Duration) {
	f.t.Helper()

	restore := jobs.SetCleanupLimitsForTest(groups, versions, budget)
	f.t.Cleanup(restore)
}

// setBeforeItem installs the pre-transaction hook for version retention.
func (f *cleanupFixture) setBeforeItem(hook func()) {
	f.t.Helper()

	restore := jobs.SetCleanupBeforeItemForTest(hook)
	f.t.Cleanup(restore)
}

// setBeforeGroup installs the pre-transaction hook for group purge.
func (f *cleanupFixture) setBeforeGroup(hook func()) {
	f.t.Helper()

	restore := jobs.SetCleanupBeforeGroupForTest(hook)
	f.t.Cleanup(restore)
}

// createUser saves one verified user.
func (f *cleanupFixture) createUser(email string) *core.Record {
	f.t.Helper()

	users, err := f.app.FindCollectionByNameOrId("users")
	if err != nil {
		f.t.Fatalf("find users collection: %v", err)
	}

	record := core.NewRecord(users)
	record.SetEmail(email)
	record.SetPassword(cleanupCredentialPassword)
	record.Set("verified", true)

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save user: %v", err)
	}

	return record
}

// cleanupGroup is one group created through the store plus its credential.
type cleanupGroup struct {
	id       string
	name     string
	username string
	ownerID  string
}

// createGroup creates one group through the governed store path. The owner
// membership is created because the actor is a user.
func (f *cleanupFixture) createGroup(name string) cleanupGroup {
	f.t.Helper()

	owner := f.createUser(name + "-owner@example.test")

	group, _, err := f.store.CreateGroup(context.Background(), store.Actor{
		Type: "user",
		ID:   owner.Id,
	}, name)
	if err != nil {
		f.t.Fatalf("CreateGroup(%q) error = %v", name, err)
	}

	credential, err := f.app.FindFirstRecordByFilter(
		"terraform_credentials",
		"group = {:group}",
		dbx.Params{"group": group.ID},
	)
	if err != nil {
		f.t.Fatalf("find group credential: %v", err)
	}

	return cleanupGroup{
		id:       group.ID,
		name:     name,
		username: credential.GetString("username"),
		ownerID:  owner.Id,
	}
}

// retire marks a group pending retirement at requestedAt.
func (f *cleanupFixture) retire(groupID string, requestedAt time.Time) {
	f.t.Helper()

	record := f.record("groups", groupID)
	record.Set("status", "pending_retirement")
	record.Set("retirement_from_status", "active")
	record.Set("retirement_requested_at", requestedAt)
	f.save(record)
}

// cancelRetirement applies the stored result of a retirement cancel.
func (f *cleanupFixture) cancelRetirement(groupID string) {
	f.t.Helper()

	record := f.record("groups", groupID)
	record.Set("status", "active")
	record.Set("retirement_from_status", "")
	record.Set("retirement_requested_at", "")
	f.save(record)
}

// restoreState applies the stored result of an owner restoration: the pointer
// version becomes current and the state returns to active.
func (f *cleanupFixture) restoreState(stateID, versionID string) {
	f.t.Helper()

	version := f.record("state_versions", versionID)
	version.Set("non_current_at", "")
	f.save(version)

	stateRecord := f.record("logical_states", stateID)
	stateRecord.Set("status", "active")
	stateRecord.Set("tombstoned_at", "")
	f.save(stateRecord)
}

// setRetention changes a group's retention policy.
func (f *cleanupFixture) setRetention(groupID string, days int) {
	f.t.Helper()

	record := f.record("groups", groupID)
	record.Set("retention_days", days)
	f.save(record)
}

// seedVersion describes one version to insert.
type seedVersion struct {
	nonCurrentAt *time.Time
}

// seedState creates one logical state and its versions. It returns the state ID
// and the version IDs in insertion order. A nil nonCurrentAt makes the version
// current. pointer is the index of the state's current_version, or -1 for none.
func (f *cleanupFixture) seedState(
	groupID, name, status string,
	pointer int,
	versions []seedVersion,
) (string, []string) {
	f.t.Helper()

	states, err := f.app.FindCollectionByNameOrId("logical_states")
	if err != nil {
		f.t.Fatalf("find logical_states collection: %v", err)
	}

	stateRecord := core.NewRecord(states)
	stateRecord.Set("group", groupID)
	stateRecord.Set("name", name)
	stateRecord.Set("status", "empty")
	f.save(stateRecord)

	versionsCollection, err := f.app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		f.t.Fatalf("find state_versions collection: %v", err)
	}

	ids := make([]string, 0, len(versions))

	for _, version := range versions {
		file, err := filesystem.NewFileFromBytes([]byte("cleanup-envelope"), "state.json")
		if err != nil {
			f.t.Fatalf("build version file: %v", err)
		}

		record := core.NewRecord(versionsCollection)
		record.Set("logical_state", stateRecord.Id)
		record.Set("file", file)
		record.Set("plaintext_bytes", int64(len("cleanup-envelope")))
		record.Set("sha256", strings.Repeat("a", 64))

		if version.nonCurrentAt != nil {
			record.Set("non_current_at", *version.nonCurrentAt)
		}

		f.save(record)

		ids = append(ids, record.Id)
	}

	stateRecord.Set("status", status)

	if pointer >= 0 && pointer < len(ids) {
		stateRecord.Set("current_version", ids[pointer])
	}

	f.save(stateRecord)

	return stateRecord.Id, ids
}

// seedInvitation inserts one pending invitation directly.
func (f *cleanupFixture) seedInvitation(groupID, userID, invitedBy string) string {
	f.t.Helper()

	user := f.record("users", userID)

	collection, err := f.app.FindCollectionByNameOrId("group_invitations")
	if err != nil {
		f.t.Fatalf("find group_invitations collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", groupID)
	record.Set("user", userID)
	record.Set("email", user.GetString("email"))
	record.Set("invited_by", invitedBy)
	record.Set("status", "pending")
	record.Set("expires_at", f.clock.Now().AddDate(0, 0, 7))
	f.save(record)

	return record.Id
}

// record loads a record or fails the test.
func (f *cleanupFixture) record(collection, id string) *core.Record {
	f.t.Helper()

	record, err := f.app.FindRecordById(collection, id)
	if err != nil {
		f.t.Fatalf("find %s record %q: %v", collection, id, err)
	}

	return record
}

// save stores a record or fails the test.
func (f *cleanupFixture) save(record *core.Record) {
	f.t.Helper()

	if err := f.app.Save(record); err != nil {
		f.t.Fatalf("save %s record: %v", record.Collection().Name, err)
	}
}

// exists reports whether a record still exists.
func (f *cleanupFixture) exists(collection, id string) bool {
	f.t.Helper()

	_, err := f.app.FindRecordById(collection, id)

	return err == nil
}

// count returns the number of records matching filter.
func (f *cleanupFixture) count(collection, filter string, params dbx.Params) int {
	f.t.Helper()

	records, err := f.app.FindRecordsByFilter(collection, filter, "", 0, 0, params)
	if err != nil {
		f.t.Fatalf("count %s: %v", collection, err)
	}

	return len(records)
}

// audits returns the events of one type for a group.
func (f *cleanupFixture) audits(groupID, eventType string) []*core.Record {
	f.t.Helper()

	return f.records(
		"audit_events",
		"group_id = {:group} && event_type = {:type}",
		dbx.Params{"group": groupID, "type": eventType},
	)
}

// records returns every record matching filter.
func (f *cleanupFixture) records(collection, filter string, params dbx.Params) []*core.Record {
	f.t.Helper()

	records, err := f.app.FindRecordsByFilter(collection, filter, "created,id", 0, 0, params)
	if err != nil {
		f.t.Fatalf("find %s: %v", collection, err)
	}

	return records
}

// failAuditOn makes saving one audit event type fail.
func (f *cleanupFixture) failAuditOn(eventType string) {
	f.t.Helper()

	f.app.OnRecordCreate("audit_events").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("event_type") == eventType {
			return errors.New("injected audit failure")
		}

		return e.Next()
	})
}

// cleanupEvent is one captured operational record reduced to asserted fields.
type cleanupEvent struct {
	Message    string `json:"msg"`
	Event      string `json:"otel.event.name"`
	Outcome    string `json:"united.outcome"`
	Phase      string `json:"united.phase"`
	Scanned    int    `json:"united.count.scanned"`
	Deleted    int    `json:"united.count.deleted"`
	Skipped    int    `json:"united.count.skipped"`
	Failed     int    `json:"united.count.failed"`
	Remaining  int    `json:"united.count.remaining"`
	DurationMS int64  `json:"united.duration_ms"`
	BudgetHit  bool   `json:"united.budget_hit"`
	GroupID    string `json:"united.group.id"`
	VersionID  string `json:"united.version.id"`
	ErrorType  string `json:"error.type"`
}

// events decodes every captured operational record.
func (f *cleanupFixture) events() []cleanupEvent {
	f.t.Helper()

	var events []cleanupEvent

	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		if line == "" {
			continue
		}

		var event cleanupEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			f.t.Fatalf("decode log line %q: %v", line, err)
		}

		events = append(events, event)
	}

	return events
}

// summaries returns the run summaries for one phase.
func (f *cleanupFixture) summaries(phase string) []cleanupEvent {
	f.t.Helper()

	var summaries []cleanupEvent

	for _, event := range f.events() {
		if event.Event == cleanupRunEvent && event.Phase == phase {
			summaries = append(summaries, event)
		}
	}

	return summaries
}

// summary returns the single run summary for one phase.
func (f *cleanupFixture) summary(phase string) cleanupEvent {
	f.t.Helper()

	summaries := f.summaries(phase)
	if len(summaries) != 1 {
		f.t.Fatalf("%s summaries = %d, want 1 (events: %+v)", phase, len(summaries), f.events())
	}

	return summaries[0]
}

// ptrTime returns a pointer to t.
func ptrTime(t time.Time) *time.Time { return &t }

// TestCleanupFixtureRegistersValidators proves the fixture binds the production
// record validators, so a future tightening cannot silently pass cleanup tests.
func TestCleanupFixtureRegistersValidators(t *testing.T) {
	f := newCleanupFixture(t)

	group := f.createGroup("active")
	stateID, _ := f.seedState(group.id, "prod", "active", 0, []seedVersion{{}})

	record := f.record("logical_states", stateID)
	record.Set("status", "purged")

	if err := f.app.Save(record); err == nil {
		t.Fatal("invalid active-to-purged transition was accepted")
	}
}

// TestPurgeBeforeRetention proves an eligible group is purged as a whole before
// the version phase runs, so its versions never get per-version cleanup.
func TestPurgeBeforeRetention(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("retiring")
	f.retire(group.id, f.clock.Now().AddDate(0, 0, -40))

	_, _ = f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	f.run()

	if f.exists("groups", group.id) {
		t.Error("eligible group still exists")
	}

	if got := f.count("retired_groups", "group_id = {:group}", dbx.Params{"group": group.id}); got != 1 {
		t.Errorf("retired marker rows = %d, want 1", got)
	}

	if got := f.count("audit_events", `event_type = "state_restoration_target_removed"`, nil); got != 0 {
		t.Errorf("state_restoration_target_removed events = %d, want 0", got)
	}

	summaries := f.events()

	var phases []string

	for _, event := range summaries {
		if event.Event == cleanupRunEvent {
			phases = append(phases, event.Phase)
		}
	}

	if len(phases) < 2 || phases[0] != cleanupPhaseGroupPurge || phases[1] != cleanupPhaseVersionRetention {
		t.Fatalf("run phases = %v, want group purge then version retention", phases)
	}
}

// TestBatchLimits proves each phase processes at most its batch size.
func TestBatchLimits(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(2, 2, time.Minute)

	for i := range 3 {
		group := f.createGroup("retiring-" + string(rune('a'+i)))
		f.retire(group.id, f.clock.Now().AddDate(0, 0, -40-i))
		f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
			{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
		})
	}

	active := f.createGroup("active")

	f.seedState(active.id, "prod", "active", 0, []seedVersion{
		{},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -50))},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -49))},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -48))},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -47))},
	})

	f.run()

	groupSummary := f.summary(cleanupPhaseGroupPurge)
	if groupSummary.Deleted != 2 {
		t.Errorf("groups deleted = %d, want 2", groupSummary.Deleted)
	}

	if groupSummary.Remaining != 1 {
		t.Errorf("groups remaining = %d, want 1", groupSummary.Remaining)
	}

	if got := f.count("retired_groups", "", nil); got != 2 {
		t.Errorf("retired markers = %d, want 2", got)
	}

	versionSummary := f.summary(cleanupPhaseVersionRetention)
	if versionSummary.Deleted != 2 {
		t.Errorf("versions deleted = %d, want 2", versionSummary.Deleted)
	}

	if versionSummary.Remaining != 3 {
		t.Errorf("versions remaining = %d, want 3", versionSummary.Remaining)
	}
}

// TestBudgetStops proves a zero budget stops both phases before any destructive
// work and reports a partial run.
func TestBudgetStops(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Nanosecond)

	group := f.createGroup("retiring")
	f.retire(group.id, f.clock.Now().AddDate(0, 0, -40))

	_, versions := f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	active := f.createGroup("active")

	_, activeVersions := f.seedState(active.id, "prod", "active", 0, []seedVersion{
		{},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	f.run()

	if !f.exists("groups", group.id) {
		t.Error("group was purged under a zero budget")
	}

	if !f.exists("state_versions", versions[0]) {
		t.Error("version was deleted under a zero budget")
	}

	if !f.exists("state_versions", activeVersions[1]) {
		t.Error("active group version was deleted under a zero budget")
	}

	for _, phase := range []string{cleanupPhaseGroupPurge, cleanupPhaseVersionRetention} {
		summary := f.summary(phase)
		if !summary.BudgetHit {
			t.Errorf("%s budget_hit = false, want true", phase)
		}

		if summary.Outcome != "partial" {
			t.Errorf("%s outcome = %q, want %q", phase, summary.Outcome, "partial")
		}

		if summary.Deleted != 0 {
			t.Errorf("%s deleted = %d, want 0", phase, summary.Deleted)
		}
	}
}

// TestOldestFirst proves both phases remove the oldest item first.
func TestOldestFirst(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(1, 1, time.Minute)

	older := f.createGroup("older")
	f.retire(older.id, f.clock.Now().AddDate(0, 0, -60))

	newer := f.createGroup("newer")
	f.retire(newer.id, f.clock.Now().AddDate(0, 0, -50))

	active := f.createGroup("active")

	_, versions := f.seedState(active.id, "prod", "active", 0, []seedVersion{
		{},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -60))},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -50))},
	})

	f.run()

	if f.exists("groups", older.id) {
		t.Error("older eligible group was not purged first")
	}

	if !f.exists("groups", newer.id) {
		t.Error("newer eligible group was purged ahead of the older one")
	}

	if f.exists("state_versions", versions[1]) {
		t.Error("oldest version was not deleted")
	}

	if !f.exists("state_versions", versions[2]) {
		t.Error("newer version was deleted ahead of the older one")
	}
}

// TestRemainingCount proves the summary reports the eligible remainder.
func TestRemainingCount(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(1, 2, time.Minute)

	for i := range 3 {
		group := f.createGroup("retiring-" + string(rune('a'+i)))
		f.retire(group.id, f.clock.Now().AddDate(0, 0, -40-i))
	}

	active := f.createGroup("active")

	seeds := []seedVersion{{}}
	for i := range 5 {
		seeds = append(seeds, seedVersion{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -50-i))})
	}

	f.seedState(active.id, "prod", "active", 0, seeds)

	f.run()

	if got := f.summary(cleanupPhaseGroupPurge).Remaining; got != 2 {
		t.Errorf("groups remaining = %d, want 2", got)
	}

	if got := f.summary(cleanupPhaseVersionRetention).Remaining; got != 3 {
		t.Errorf("versions remaining = %d, want 3", got)
	}
}

// TestCleanupMissingAppLogs proves a missing app dependency is visible instead
// of a silent return.
func TestCleanupMissingAppLogs(t *testing.T) {
	f := newCleanupFixture(t)

	deps := f.deps
	deps.App = nil

	jobs.RunRetentionCleanup(context.Background(), deps)

	if !strings.Contains(f.logs.String(), "app dependency is missing") {
		t.Error("missing app dependency was not logged")
	}

	if !strings.Contains(f.logs.String(), `"job":"retention-cleanup"`) {
		t.Error("missing app dependency log does not carry the retention job ID")
	}

	for _, event := range f.events() {
		if event.Event == cleanupRunEvent {
			t.Errorf("cleanup run event emitted for a missing app: %+v", event)
		}
	}
}

// TestRecheckPreventsRemoval proves a policy extension committed after selection
// but before the transaction prevents removal and is reported as skipped.
func TestRecheckPreventsRemoval(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("active")

	_, versions := f.seedState(group.id, "prod", "active", 0, []seedVersion{
		{},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	extended := false

	f.setBeforeItem(func() {
		if extended {
			return
		}

		extended = true

		f.setRetention(group.id, 365)
	})

	f.run()

	if !f.exists("state_versions", versions[1]) {
		t.Error("version was removed after a policy extension")
	}

	summary := f.summary(cleanupPhaseVersionRetention)
	if summary.Deleted != 0 {
		t.Errorf("versions deleted = %d, want 0", summary.Deleted)
	}

	if summary.Skipped != 1 {
		t.Errorf("versions skipped = %d, want 1", summary.Skipped)
	}
}

// TestRetirementCancelPreventsPurge proves a cancellation committed after
// candidate selection but before the purge transaction prevents the purge.
func TestRetirementCancelPreventsPurge(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("retiring")
	f.retire(group.id, f.clock.Now().AddDate(0, 0, -40))

	cancelled := false

	f.setBeforeGroup(func() {
		if cancelled {
			return
		}

		cancelled = true

		f.cancelRetirement(group.id)
	})

	f.run()

	if !f.exists("groups", group.id) {
		t.Fatal("cancelled group was purged")
	}

	if got := f.record("groups", group.id).GetString("status"); got != "active" {
		t.Errorf("group status = %q, want %q", got, "active")
	}

	if got := f.count("retired_groups", "group_id = {:group}", dbx.Params{"group": group.id}); got != 0 {
		t.Errorf("retired markers = %d, want 0", got)
	}

	if got := f.audits(group.id, "group_purged"); len(got) != 0 {
		t.Errorf("group_purged events = %d, want 0", len(got))
	}

	summary := f.summary(cleanupPhaseGroupPurge)
	if summary.Deleted != 0 || summary.Skipped != 1 {
		t.Errorf("group summary deleted = %d, skipped = %d, want 0 and 1", summary.Deleted, summary.Skipped)
	}
}

// TestRestorationPreventsVersionRemoval proves a restoration committed after
// candidate selection but before the removal transaction prevents the removal.
func TestRestorationPreventsVersionRemoval(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("active")

	stateID, versions := f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -1))},
	})

	restored := false

	f.setBeforeItem(func() {
		if restored {
			return
		}

		restored = true

		f.restoreState(stateID, versions[0])
	})

	f.run()

	if !f.exists("state_versions", versions[0]) {
		t.Error("restored version was removed")
	}

	stateRecord := f.record("logical_states", stateID)
	if got := stateRecord.GetString("status"); got != "active" {
		t.Errorf("state status = %q, want %q", got, "active")
	}

	if got := stateRecord.GetString("current_version"); got != versions[0] {
		t.Errorf("current_version = %q, want %q", got, versions[0])
	}

	if got := f.audits(group.id, "state_restoration_target_removed"); len(got) != 0 {
		t.Errorf("state_restoration_target_removed events = %d, want 0", len(got))
	}

	summary := f.summary(cleanupPhaseVersionRetention)
	if summary.Deleted != 0 || summary.Skipped != 1 {
		t.Errorf("version summary deleted = %d, skipped = %d, want 0 and 1", summary.Deleted, summary.Skipped)
	}
}

// TestTombstonedPointerClear proves removing a tombstoned state's pointer
// version clears the pointer, audits the loss, and keeps the state restorable
// only from its remaining history.
func TestTombstonedPointerClear(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("active")

	stateID, versions := f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -1))},
	})

	f.run()

	if f.exists("state_versions", versions[0]) {
		t.Error("pointer version was not removed")
	}

	if !f.exists("state_versions", versions[1]) {
		t.Error("younger retained version was removed")
	}

	stateRecord := f.record("logical_states", stateID)
	if got := stateRecord.GetString("current_version"); got != "" {
		t.Errorf("current_version = %q, want empty", got)
	}

	if got := stateRecord.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	events := f.audits(group.id, "state_restoration_target_removed")
	if len(events) != 1 {
		t.Fatalf("state_restoration_target_removed events = %d, want 1", len(events))
	}

	details := decodeCleanupDetails(t, events[0])
	if got := details["state_name"]; got != "prod" {
		t.Errorf("audit state_name = %v, want %q", got, "prod")
	}

	if got := details["version_id"]; got != versions[0] {
		t.Errorf("audit version_id = %v, want %q", got, versions[0])
	}
}

// TestPurgedTransition proves removing the last version purges a tombstone,
// while an empty tombstone and an active state's current version are untouched.
func TestPurgedTransition(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("active")

	tombstoneID, tombstoneVersions := f.seedState(group.id, "gone", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	emptyID, _ := f.seedState(group.id, "empty", "tombstoned", -1, nil)

	activeID, activeVersions := f.seedState(group.id, "prod", "active", 0, []seedVersion{
		{},
	})

	f.run()

	purged := f.record("logical_states", tombstoneID)
	if got := purged.GetString("status"); got != "purged" {
		t.Errorf("last-version state status = %q, want %q", got, "purged")
	}

	if got := purged.GetDateTime("purged_at"); got.IsZero() {
		t.Error("purged_at is empty")
	}

	if got := purged.GetString("current_version"); got != "" {
		t.Errorf("purged current_version = %q, want empty", got)
	}

	if f.exists("state_versions", tombstoneVersions[0]) {
		t.Error("last tombstoned version still exists")
	}

	if got := f.record("logical_states", emptyID).GetString("status"); got != "tombstoned" {
		t.Errorf("empty tombstone status = %q, want %q", got, "tombstoned")
	}

	activeRecord := f.record("logical_states", activeID)
	if got := activeRecord.GetString("status"); got != "active" {
		t.Errorf("active state status = %q, want %q", got, "active")
	}

	if !f.exists("state_versions", activeVersions[0]) {
		t.Error("active state's current version was removed")
	}
}

// TestLastVersionClearsPointerAndPurges proves removing a tombstoned state's
// last version clears the pointer, audits the loss, and transitions the state
// to purged in one run.
func TestLastVersionClearsPointerAndPurges(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("active")

	stateID, versions := f.seedState(group.id, "gone", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	f.run()

	if f.exists("state_versions", versions[0]) {
		t.Error("last tombstoned version still exists")
	}

	stateRecord := f.record("logical_states", stateID)

	if got := stateRecord.GetString("status"); got != "purged" {
		t.Errorf("state status = %q, want %q", got, "purged")
	}

	if got := stateRecord.GetDateTime("purged_at"); got.IsZero() {
		t.Error("purged_at is empty")
	}

	if got := stateRecord.GetString("current_version"); got != "" {
		t.Errorf("current_version = %q, want empty", got)
	}

	events := f.audits(group.id, "state_restoration_target_removed")
	if len(events) != 1 {
		t.Fatalf("state_restoration_target_removed events = %d, want 1", len(events))
	}

	if got := decodeCleanupDetails(t, events[0])["version_id"]; got != versions[0] {
		t.Errorf("audit version_id = %v, want %q", got, versions[0])
	}
}

// TestGroupPurgeCascade proves group purge removes the namespace, access
// records, credential, states, and versions and leaves the retired marker.
//
//nolint:cyclop // The assertions are one linear cascade proof.
func TestGroupPurgeCascade(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("retiring")
	f.retire(group.id, f.clock.Now().AddDate(0, 0, -40))

	invitee := f.createUser("invitee@example.test")
	invitationID := f.seedInvitation(group.id, invitee.Id, group.ownerID)

	stateID, versionIDs := f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	f.run()

	if f.exists("groups", group.id) {
		t.Error("group still exists")
	}

	if f.exists("logical_states", stateID) {
		t.Error("logical state still exists")
	}

	for _, versionID := range versionIDs {
		if f.exists("state_versions", versionID) {
			t.Errorf("version %q still exists", versionID)
		}
	}

	if f.exists("group_invitations", invitationID) {
		t.Error("invitation still exists")
	}

	if got := f.count("group_memberships", "group = {:group}", dbx.Params{"group": group.id}); got != 0 {
		t.Errorf("memberships = %d, want 0", got)
	}

	if got := f.count("terraform_credentials", "group = {:group}", dbx.Params{"group": group.id}); got != 0 {
		t.Errorf("credentials = %d, want 0", got)
	}

	markers := f.records("retired_groups", "group_id = {:group}", dbx.Params{"group": group.id})
	if len(markers) != 1 {
		t.Fatalf("retired markers = %d, want 1", len(markers))
	}

	if got := markers[0].GetString("credential_username"); got != group.username {
		t.Errorf("marker credential_username = %q, want %q", got, group.username)
	}

	if got := f.audits(group.id, "group_purged"); len(got) != 1 {
		t.Errorf("group_purged events = %d, want 1", len(got))
	}
}

// TestGroupPurgeAudit proves the purge writes exactly one actor-and-subject
// bearing event with no secret material.
//
//nolint:cyclop // The assertions are one linear audit-shape proof.
func TestGroupPurgeAudit(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("retiring")
	f.retire(group.id, f.clock.Now().AddDate(0, 0, -40))

	f.run()

	events := f.audits(group.id, "group_purged")
	if len(events) != 1 {
		t.Fatalf("group_purged events = %d, want 1", len(events))
	}

	event := events[0]

	if got := event.GetString("actor_type"); got != "system" {
		t.Errorf("actor_type = %q, want %q", got, "system")
	}

	if got := event.GetString("actor_id"); got == "" {
		t.Error("actor_id is empty")
	}

	if got := event.GetString("subject_type"); got != "group" {
		t.Errorf("subject_type = %q, want %q", got, "group")
	}

	if got := event.GetString("subject_id"); got != group.id {
		t.Errorf("subject_id = %q, want %q", got, group.id)
	}

	if got := event.GetString("group_id"); got != group.id {
		t.Errorf("group_id = %q, want %q", got, group.id)
	}

	details := decodeCleanupDetails(t, event)
	if len(details) != 1 {
		t.Errorf("details keys = %v, want only credential_username", details)
	}

	if got := details["credential_username"]; got != group.username {
		t.Errorf("details credential_username = %v, want %q", got, group.username)
	}

	raw := event.GetString("details")
	for _, secret := range []string{"wrapped_key", "password", "master", "sentinel", "ciphertext"} {
		if strings.Contains(raw, secret) {
			t.Errorf("audit details contain %q", secret)
		}
	}
}

// TestVersionAuditFailureRollsBack proves a failed pointer audit rolls back the
// version deletion and pointer clear.
//
//nolint:cyclop // The assertions are one linear rollback proof.
func TestVersionAuditFailureRollsBack(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("active")

	stateID, versions := f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -40))},
	})

	f.failAuditOn("state_restoration_target_removed")

	f.run()

	if !f.exists("state_versions", versions[0]) {
		t.Error("version was deleted despite the audit failure")
	}

	stateRecord := f.record("logical_states", stateID)
	if got := stateRecord.GetString("current_version"); got != versions[0] {
		t.Errorf("current_version = %q, want %q", got, versions[0])
	}

	if got := stateRecord.GetString("status"); got != "tombstoned" {
		t.Errorf("state status = %q, want %q", got, "tombstoned")
	}

	if got := f.audits(group.id, "state_restoration_target_removed"); len(got) != 0 {
		t.Errorf("audit rows = %d, want 0", len(got))
	}

	summary := f.summary(cleanupPhaseVersionRetention)
	if summary.Failed != 1 {
		t.Errorf("versions failed = %d, want 1", summary.Failed)
	}

	if summary.Outcome != "failed" {
		t.Errorf("outcome = %q, want %q", summary.Outcome, "failed")
	}

	failures := 0

	for _, event := range f.events() {
		if event.Event == cleanupItemFailureEvent {
			failures++

			if event.VersionID != versions[0] {
				t.Errorf("failure version_id = %q, want %q", event.VersionID, versions[0])
			}
		}
	}

	if failures != 1 {
		t.Errorf("item failure events = %d, want 1", failures)
	}
}

// TestGroupPurgeAuditFailureRollsBack proves a failed group_purged audit rolls
// back the marker, cascades, and deletes.
func TestGroupPurgeAuditFailureRollsBack(t *testing.T) {
	f := newCleanupFixture(t)
	f.setLimits(10, 1000, time.Minute)

	group := f.createGroup("retiring")
	f.retire(group.id, f.clock.Now().AddDate(0, 0, -40))

	// Young versions are not retention-eligible, so the version phase cannot
	// delete them after the group purge rolls back.
	stateID, versionIDs := f.seedState(group.id, "prod", "tombstoned", 0, []seedVersion{
		{nonCurrentAt: ptrTime(f.clock.Now().AddDate(0, 0, -1))},
	})

	f.failAuditOn("group_purged")

	f.run()

	if !f.exists("groups", group.id) {
		t.Error("group was purged despite the audit failure")
	}

	if !f.exists("logical_states", stateID) {
		t.Error("logical state was deleted despite the audit failure")
	}

	if !f.exists("state_versions", versionIDs[0]) {
		t.Error("version was deleted despite the audit failure")
	}

	if got := f.count("retired_groups", "group_id = {:group}", dbx.Params{"group": group.id}); got != 0 {
		t.Errorf("retired markers = %d, want 0", got)
	}

	if got := f.count("terraform_credentials", "group = {:group}", dbx.Params{"group": group.id}); got != 1 {
		t.Errorf("credentials = %d, want 1", got)
	}

	if got := f.audits(group.id, "group_purged"); len(got) != 0 {
		t.Errorf("group_purged events = %d, want 0", len(got))
	}

	summary := f.summary(cleanupPhaseGroupPurge)
	if summary.Failed != 1 {
		t.Errorf("groups failed = %d, want 1", summary.Failed)
	}

	if summary.Outcome != "failed" {
		t.Errorf("outcome = %q, want %q", summary.Outcome, "failed")
	}
}

// decodeCleanupDetails decodes one audit event's details.
func decodeCleanupDetails(t *testing.T, record *core.Record) map[string]any {
	t.Helper()

	details := map[string]any{}
	if raw := record.GetString("details"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &details); err != nil {
			t.Fatalf("decode audit details: %v", err)
		}
	}

	return details
}

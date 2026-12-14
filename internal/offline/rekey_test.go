// SPDX-License-Identifier: MPL-2.0

package offline_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/offline"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/wire"
	"github.com/platformod/united/tests/integration"
)

const (
	// rekeyFixtureActor is the superuser label used to seed fixture groups.
	rekeyFixtureActor = "offline-fixture"
	// rekeyNewKeySeed is the first byte of the replacement master key. It never
	// overlaps the fixture master key, which starts at zero.
	rekeyNewKeySeed = 64
)

// rekeyFixture is one migrated app with an initialized sentinel and zero or
// more active groups.
type rekeyFixture struct {
	app      core.App
	deps     offline.Deps
	store    *store.Store
	groupIDs map[string]string
	oldText  string
	newText  string
	oldKey   []byte
	newKey   []byte
}

// newRekeyFixture builds a migrated app, seeds the key sentinel through the
// production key gate, and creates one active group per name.
func newRekeyFixture(t *testing.T, names ...string) *rekeyFixture {
	t.Helper()

	app, wireDeps := integration.NewApp(t)

	if err := wire.KeyGate(app, wireDeps.Config); err != nil {
		t.Fatalf("wire.KeyGate() error = %v", err)
	}

	oldKey := append([]byte(nil), wireDeps.Config.MasterKey...)

	newKey, err := crypto.ParseMasterKey(testMasterKey(rekeyNewKeySeed))
	if err != nil {
		t.Fatalf("parse replacement key: %v", err)
	}

	st := store.New(app, wireDeps.Config, wireDeps.Logger, nil)
	ids := make(map[string]string, len(names))

	for _, name := range names {
		group, _, err := st.CreateGroup(context.Background(), store.Actor{
			Type: "superuser",
			ID:   rekeyFixtureActor,
		}, name)
		if err != nil {
			t.Fatalf("CreateGroup(%q) error = %v", name, err)
		}

		ids[name] = group.ID
	}

	return &rekeyFixture{
		app:      app,
		deps:     offline.Deps{App: app, Config: wireDeps.Config, Logger: wireDeps.Logger},
		store:    st,
		groupIDs: ids,
		oldText:  base64.StdEncoding.EncodeToString(oldKey),
		newText:  testMasterKey(rekeyNewKeySeed),
		oldKey:   oldKey,
		newKey:   newKey,
	}
}

// run executes the rekey command against the fixture.
func (f *rekeyFixture) run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()

	return runOffline(t, f.deps, args...)
}

// group loads one fixture group record.
func (f *rekeyFixture) group(t *testing.T, groupID string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("groups", groupID)
	if err != nil {
		t.Fatalf("find group %q: %v", groupID, err)
	}

	return record
}

// wrapped returns one group's stored wrapped key.
func (f *rekeyFixture) wrapped(t *testing.T, groupID string) string {
	t.Helper()

	return f.group(t, groupID).GetString("wrapped_key")
}

// settings loads the single system_settings record.
func (f *rekeyFixture) settings(t *testing.T) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		t.Fatalf("load system_settings: %v", err)
	}

	return record
}

// generation returns the stored master key generation.
func (f *rekeyFixture) generation(t *testing.T) int {
	t.Helper()

	return f.settings(t).GetInt("master_key_generation")
}

// sentinel returns the stored key sentinel ciphertext.
func (f *rekeyFixture) sentinel(t *testing.T) string {
	t.Helper()

	return f.settings(t).GetString("key_sentinel")
}

// auditEvents returns the stored events of one type.
func (f *rekeyFixture) auditEvents(t *testing.T, eventType string) []*core.Record {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"audit_events",
		"event_type = {:event_type}",
		"",
		0,
		0,
		dbx.Params{"event_type": eventType},
	)
	if err != nil {
		t.Fatalf("list %q audit events: %v", eventType, err)
	}

	return records
}

// auditDetails decodes one event's stored details payload.
func auditDetails(t *testing.T, record *core.Record) map[string]any {
	t.Helper()

	details := map[string]any{}
	if raw := record.GetString("details"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &details); err != nil {
			t.Fatalf("decode audit details: %v", err)
		}
	}

	return details
}

// rekeyState captures the columns a rolled-back rekey must restore.
type rekeyState struct {
	wrapped    map[string]string
	generation int
	sentinel   string
}

// captureState snapshots every group wrapped key plus the settings.
func (f *rekeyFixture) captureState(t *testing.T) rekeyState {
	t.Helper()

	wrapped := make(map[string]string, len(f.groupIDs))
	for name, groupID := range f.groupIDs {
		wrapped[name] = f.wrapped(t, groupID)
	}

	return rekeyState{
		wrapped:    wrapped,
		generation: f.generation(t),
		sentinel:   f.sentinel(t),
	}
}

// assertStateUnchanged proves a failed rekey changed no wrapped key, the
// generation, or the sentinel.
func (f *rekeyFixture) assertStateUnchanged(t *testing.T, want rekeyState) {
	t.Helper()

	for name, groupID := range f.groupIDs {
		if got := f.wrapped(t, groupID); got != want.wrapped[name] {
			t.Errorf("group %q wrapped key changed after a failed rekey", name)
		}
	}

	if got := f.generation(t); got != want.generation {
		t.Errorf("master_key_generation = %d, want %d after a failed rekey", got, want.generation)
	}

	if got := f.sentinel(t); got != want.sentinel {
		t.Error("sentinel changed after a failed rekey")
	}
}

// TestRekeyAllOrNothing proves a failure at the final audit step, or on an
// undecryptable group key, rolls back every group key, the sentinel, the
// generation, and the audit event.
func TestRekeyAllOrNothing(t *testing.T) {
	t.Run("audit failure rolls back every write", func(t *testing.T) {
		f := newRekeyFixture(t, "alpha", "beta")
		before := f.captureState(t)

		// Fail the last step: every group and the settings have already been
		// saved when the audit write runs inside the same transaction.
		f.store.TestFailNextAudit()

		_, _, _, err := f.store.RekeyAll(
			context.Background(),
			store.Actor{Type: "offline_operator", ID: testActor},
			f.oldKey,
			f.newKey,
		)
		if err == nil {
			t.Fatal("RekeyAll with an injected audit failure error = nil, want a failure")
		}

		f.assertStateUnchanged(t, before)

		if got := len(f.auditEvents(t, "master_key_rekeyed")); got != 0 {
			t.Errorf("master_key_rekeyed events = %d, want 0 after rollback", got)
		}
	})

	t.Run("undecryptable group key rolls back earlier groups", func(t *testing.T) {
		f := newRekeyFixture(t, "alpha", "beta")

		betaID := f.groupIDs["beta"]

		// Corrupt one wrapped key so unwrapping fails after the transaction
		// opens, possibly after an earlier group was already re-wrapped.
		broken := f.group(t, betaID)
		broken.Set("wrapped_key", "corrupted-wrapped-key")

		if err := f.app.Save(broken); err != nil {
			t.Fatalf("corrupt wrapped key: %v", err)
		}

		before := f.captureState(t)

		_, _, err := f.run(t,
			"rekey",
			"--old-key", f.oldText,
			"--new-key", f.newText,
			"--actor", testActor,
		)
		if err == nil {
			t.Fatal("rekey with a corrupted wrapped key error = nil, want a failure")
		}

		f.assertStateUnchanged(t, before)

		if got := f.wrapped(t, betaID); got != "corrupted-wrapped-key" {
			t.Error("rollback did not restore the corrupted group's wrapped key")
		}

		if got := len(f.auditEvents(t, "master_key_rekeyed")); got != 0 {
			t.Errorf("master_key_rekeyed events = %d, want 0 after rollback", got)
		}
	})
}

// TestRekeyAdvancesGeneration proves a successful rekey bumps the generation by
// one, re-wraps every group under the new key, and leaves state documents
// encrypted under the unchanged group data key.
//
//nolint:cyclop // The test reads as one end-to-end proof.
func TestRekeyAdvancesGeneration(t *testing.T) {
	f := newRekeyFixture(t, "alpha", "beta")

	ctx := context.Background()
	plaintext := []byte(`{"serial":1,"terraform_version":"1.9.0"}`)

	if _, err := f.store.Publish(ctx, f.groupIDs["alpha"], "prod", plaintext, "", store.Actor{
		Type: "superuser",
		ID:   rekeyFixtureActor,
	}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}

	out, errOut, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--actor", testActor,
	)
	if err != nil {
		t.Fatalf("rekey error = %v; stderr = %q", err, errOut)
	}

	if want := "rekeyed 2 groups: generation 1 -> 2"; !strings.Contains(out, want) {
		t.Errorf("rekey stdout = %q, want it to contain %q", out, want)
	}

	if got := f.generation(t); got != 2 {
		t.Errorf("master_key_generation = %d, want 2", got)
	}

	for name, groupID := range f.groupIDs {
		wrapped := f.wrapped(t, groupID)

		if _, err := crypto.UnwrapGroupKey(wrapped, f.newKey); err != nil {
			t.Errorf("group %q does not unwrap with the new key: %v", name, err)
		}

		if _, err := crypto.UnwrapGroupKey(wrapped, f.oldKey); err == nil {
			t.Errorf("group %q still unwraps with the old key", name)
		}
	}

	if err := crypto.CheckSentinel(f.newKey, f.sentinel(t)); err != nil {
		t.Errorf("sentinel does not verify with the new key: %v", err)
	}

	// Documents are not rewritten: a store configured with the new master key
	// unwraps the unchanged group data key and decrypts the original version.
	newConfig := *f.deps.Config
	newConfig.MasterKey = f.newKey

	body, _, err := store.New(f.app, &newConfig, nil, nil).ReadState(ctx, f.groupIDs["alpha"], "prod")
	if err != nil {
		t.Fatalf("ReadState() after rekey error = %v", err)
	}

	if !bytes.Equal(body, plaintext) {
		t.Errorf("ReadState() after rekey = %q, want %q", body, plaintext)
	}
}

// TestRekeyReencryptsSentinel proves the stored sentinel is re-encrypted under
// the new key and no longer verifies under the old one.
func TestRekeyReencryptsSentinel(t *testing.T) {
	f := newRekeyFixture(t, "alpha")

	_, _, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--actor", testActor,
	)
	if err != nil {
		t.Fatalf("rekey error = %v", err)
	}

	sentinel := f.sentinel(t)

	if err := crypto.CheckSentinel(f.newKey, sentinel); err != nil {
		t.Errorf("sentinel does not verify with the new key: %v", err)
	}

	if err := crypto.CheckSentinel(f.oldKey, sentinel); err == nil {
		t.Error("sentinel still verifies with the old key")
	}
}

// TestRekeyRejectsBadKeys proves a malformed, wrong-length, or identical key
// pair is rejected without changing the database.
func TestRekeyRejectsBadKeys(t *testing.T) {
	shortKey := base64.StdEncoding.EncodeToString(make([]byte, 31))
	longKey := base64.StdEncoding.EncodeToString(make([]byte, 33))

	tests := []struct {
		name   string
		oldKey string
		newKey string
	}{
		{name: "malformed old", oldKey: "not-base64!!", newKey: testMasterKey(rekeyNewKeySeed)},
		{name: "malformed new", oldKey: testMasterKey(0), newKey: "not-base64!!"},
		{name: "short old", oldKey: shortKey, newKey: testMasterKey(rekeyNewKeySeed)},
		{name: "long new", oldKey: testMasterKey(0), newKey: longKey},
		{name: "identical", oldKey: testMasterKey(0), newKey: testMasterKey(0)},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newRekeyFixture(t, "alpha")
			groupID := f.groupIDs["alpha"]

			wrappedBefore := f.wrapped(t, groupID)
			generationBefore := f.generation(t)
			sentinelBefore := f.sentinel(t)

			_, _, err := f.run(t,
				"rekey",
				"--old-key", test.oldKey,
				"--new-key", test.newKey,
				"--actor", testActor,
			)
			if err == nil {
				t.Fatal("rekey with a bad key error = nil, want a failure")
			}

			if got := f.wrapped(t, groupID); got != wrappedBefore {
				t.Error("group wrapped key changed after a rejected key")
			}

			if got := f.generation(t); got != generationBefore {
				t.Errorf("master_key_generation = %d, want %d", got, generationBefore)
			}

			if got := f.sentinel(t); got != sentinelBefore {
				t.Error("sentinel changed after a rejected key")
			}

			if got := len(f.auditEvents(t, "master_key_rekeyed")); got != 0 {
				t.Errorf("master_key_rekeyed events = %d, want 0", got)
			}
		})
	}
}

// TestRekeyAudit proves exactly one master_key_rekeyed event records the actor,
// the generation transition, and the host, and carries no key material.
//
//nolint:cyclop // The event assertions read as one proof.
func TestRekeyAudit(t *testing.T) {
	f := newRekeyFixture(t, "alpha", "beta")

	_, _, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--actor", testActor,
	)
	if err != nil {
		t.Fatalf("rekey error = %v", err)
	}

	events := f.auditEvents(t, "master_key_rekeyed")
	if len(events) != 1 {
		t.Fatalf("master_key_rekeyed events = %d, want 1", len(events))
	}

	event := events[0]
	if got := event.GetString("actor_type"); got != "offline_operator" {
		t.Errorf("actor_type = %q, want offline_operator", got)
	}

	if got := event.GetString("actor_id"); got != testActor {
		t.Errorf("actor_id = %q, want %q", got, testActor)
	}

	details := auditDetails(t, event)

	host, err := os.Hostname()
	if err != nil {
		host = ""
	}

	if got := details["from_generation"]; got != float64(1) {
		t.Errorf("from_generation = %v, want 1", got)
	}

	if got := details["to_generation"]; got != float64(2) {
		t.Errorf("to_generation = %v, want 2", got)
	}

	if got := details["host"]; got != host {
		t.Errorf("host = %v, want %q", got, host)
	}

	if len(details) != 3 {
		t.Errorf("details keys = %v, want exactly from_generation, to_generation, host", details)
	}

	serialized := event.GetString("details")
	for _, secret := range []string{f.oldText, f.newText, f.wrapped(t, f.groupIDs["alpha"])} {
		if strings.Contains(serialized, secret) {
			t.Error("audit details contain key material or ciphertext")
		}
	}
}

// TestRepairOneGroup proves scoped repair re-wraps only the target group and
// records one group_key_repaired event.
//
//nolint:cyclop,funlen // The test reads as one scoped-repair proof.
func TestRepairOneGroup(t *testing.T) {
	f := newRekeyFixture(t, "alpha", "beta", "gamma")

	target := f.groupIDs["beta"]

	targetWrappedBefore := f.wrapped(t, target)

	targetKey, err := crypto.UnwrapGroupKey(targetWrappedBefore, f.oldKey)
	if err != nil {
		t.Fatalf("unwrap target key: %v", err)
	}

	untouched := map[string]string{}
	for _, name := range []string{"alpha", "gamma"} {
		untouched[name] = f.wrapped(t, f.groupIDs[name])
	}

	out, errOut, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--group", target,
		"--actor", testActor,
	)
	if err != nil {
		t.Fatalf("repair error = %v; stderr = %q", err, errOut)
	}

	if want := "repaired group " + target; !strings.Contains(out, want) {
		t.Errorf("repair stdout = %q, want it to contain %q", out, want)
	}

	targetWrappedAfter := f.wrapped(t, target)
	if targetWrappedAfter == targetWrappedBefore {
		t.Error("target wrapped key did not change")
	}

	repairedKey, err := crypto.UnwrapGroupKey(targetWrappedAfter, f.newKey)
	if err != nil {
		t.Fatalf("target does not unwrap with the new key: %v", err)
	}

	if repairedKey != targetKey {
		t.Error("repair changed the group data key")
	}

	if _, err := crypto.UnwrapGroupKey(targetWrappedAfter, f.oldKey); err == nil {
		t.Error("target still unwraps with the old key")
	}

	for name, before := range untouched {
		if got := f.wrapped(t, f.groupIDs[name]); got != before {
			t.Errorf("group %q was re-wrapped by a scoped repair", name)
		}
	}

	events := f.auditEvents(t, "group_key_repaired")
	if len(events) != 1 {
		t.Fatalf("group_key_repaired events = %d, want 1", len(events))
	}

	event := events[0]
	if got := event.GetString("group_id"); got != target {
		t.Errorf("group_key_repaired group_id = %q, want %q", got, target)
	}

	if got := event.GetString("actor_type"); got != "offline_operator" {
		t.Errorf("actor_type = %q, want offline_operator", got)
	}

	details := auditDetails(t, event)

	host, err := os.Hostname()
	if err != nil {
		host = ""
	}

	if got := details["host"]; got != host {
		t.Errorf("host = %v, want %q", got, host)
	}
}

// TestRepairDoesNotAdvanceGeneration proves scoped repair leaves the generation
// and sentinel untouched.
func TestRepairDoesNotAdvanceGeneration(t *testing.T) {
	f := newRekeyFixture(t, "alpha")

	generationBefore := f.generation(t)
	sentinelBefore := f.sentinel(t)

	_, _, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--group", f.groupIDs["alpha"],
		"--actor", testActor,
	)
	if err != nil {
		t.Fatalf("repair error = %v", err)
	}

	if got := f.generation(t); got != generationBefore {
		t.Errorf("master_key_generation = %d, want %d", got, generationBefore)
	}

	if got := f.sentinel(t); got != sentinelBefore {
		t.Error("scoped repair changed the sentinel")
	}
}

// TestRepairRefusesRetired proves an ID that exists only as a retired_groups
// marker is ineligible and writes no audit event.
func TestRepairRefusesRetired(t *testing.T) {
	f := newRekeyFixture(t, "alpha")

	retiredID := "retired-group-only"

	collection, err := f.app.FindCollectionByNameOrId("retired_groups")
	if err != nil {
		t.Fatalf("find retired_groups collection: %v", err)
	}

	now := time.Now().UTC()
	marker := core.NewRecord(collection)
	marker.Set("group_id", retiredID)
	marker.Set("credential_username", "tf-retired")
	marker.Set("created", now)
	marker.Set("retirement_requested_at", now)
	marker.Set("purged_at", now)

	if err := f.app.Save(marker); err != nil {
		t.Fatalf("save retired marker: %v", err)
	}

	_, _, err = f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--group", retiredID,
		"--actor", testActor,
	)
	if !errors.Is(err, store.ErrGroupNotFound) {
		t.Fatalf("repair of a retired group error = %v, want %v", err, store.ErrGroupNotFound)
	}

	if got := len(f.auditEvents(t, "group_key_repaired")); got != 0 {
		t.Errorf("group_key_repaired events = %d, want 0", got)
	}

	if got := len(f.auditEvents(t, "master_key_rekeyed")); got != 0 {
		t.Errorf("master_key_rekeyed events = %d, want 0 from a repair", got)
	}
}

// TestRepairRefusesMissingWrappedKey proves repair fails closed when a group
// row has no wrapped key, and writes neither repair nor rekey audit events.
func TestRepairRefusesMissingWrappedKey(t *testing.T) {
	f := newRekeyFixture(t, "alpha")
	groupID := f.groupIDs["alpha"]

	// The schema marks wrapped_key required, so only a direct row update can
	// reach the defensive empty-key branch.
	if _, err := f.app.DB().
		NewQuery("UPDATE groups SET wrapped_key = '' WHERE id = {:id}").
		Bind(dbx.Params{"id": groupID}).
		Execute(); err != nil {
		t.Fatalf("clear wrapped key: %v", err)
	}

	before := f.captureState(t)

	_, _, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--group", groupID,
		"--actor", testActor,
	)
	if !errors.Is(err, store.ErrGroupKeyMissing) {
		t.Fatalf("repair without a wrapped key error = %v, want %v", err, store.ErrGroupKeyMissing)
	}

	f.assertStateUnchanged(t, before)

	if got := len(f.auditEvents(t, "group_key_repaired")); got != 0 {
		t.Errorf("group_key_repaired events = %d, want 0", got)
	}

	if got := len(f.auditEvents(t, "master_key_rekeyed")); got != 0 {
		t.Errorf("master_key_rekeyed events = %d, want 0 from a repair", got)
	}
}

// TestRepairRefusesUndecryptableKey proves repair fails closed when the target
// wrapped key cannot be decrypted with the old master key.
func TestRepairRefusesUndecryptableKey(t *testing.T) {
	f := newRekeyFixture(t, "alpha")
	groupID := f.groupIDs["alpha"]

	broken := f.group(t, groupID)
	broken.Set("wrapped_key", "corrupted-wrapped-key")

	if err := f.app.Save(broken); err != nil {
		t.Fatalf("corrupt wrapped key: %v", err)
	}

	before := f.captureState(t)

	_, _, err := f.run(t,
		"rekey",
		"--old-key", f.oldText,
		"--new-key", f.newText,
		"--group", groupID,
		"--actor", testActor,
	)
	if err == nil {
		t.Fatal("repair of an undecryptable wrapped key error = nil, want a failure")
	}

	f.assertStateUnchanged(t, before)

	if got := f.wrapped(t, groupID); got != "corrupted-wrapped-key" {
		t.Error("repair changed an undecryptable wrapped key")
	}

	if got := len(f.auditEvents(t, "group_key_repaired")); got != 0 {
		t.Errorf("group_key_repaired events = %d, want 0", got)
	}

	if got := len(f.auditEvents(t, "master_key_rekeyed")); got != 0 {
		t.Errorf("master_key_rekeyed events = %d, want 0 from a repair", got)
	}
}

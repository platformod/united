// SPDX-License-Identifier: MPL-2.0

package store

import (
	"errors"
	"fmt"

	"github.com/pocketbase/pocketbase/core"
)

// auditSchemaVersion is the version of the audit event payload shape.
const auditSchemaVersion = 1

// auditEvent is the input to writeAudit. Details must never contain a secret,
// a password, a key, or a state document.
type auditEvent struct {
	Type        string
	Actor       Actor
	SubjectType string
	SubjectID   string
	GroupID     string
	Details     any
}

// writeAudit appends one audit event through app, which may be a transaction
// app. It routes through the Store so tests can inject one audit failure and
// prove that the surrounding transaction rolls back.
func (s *Store) writeAudit(app core.App, event auditEvent) error {
	if s.failNextAudit {
		s.failNextAudit = false

		return errors.New("store: injected audit failure")
	}

	return writeAudit(app, event)
}

// writeAudit appends one audit event through app, which may be a transaction
// app.
func writeAudit(app core.App, event auditEvent) error {
	collection, err := app.FindCollectionByNameOrId("audit_events")
	if err != nil {
		return fmt.Errorf("store: find audit_events collection: %w", err)
	}

	record := core.NewRecord(collection)
	record.Set("event_type", event.Type)
	record.Set("schema_version", auditSchemaVersion)
	record.Set("actor_type", event.Actor.Type)
	record.Set("actor_id", event.Actor.ID)
	record.Set("subject_type", event.SubjectType)
	record.Set("subject_id", event.SubjectID)
	record.Set("group_id", event.GroupID)
	record.Set("request_id", event.Actor.RequestID)

	if event.Details != nil {
		record.Set("details", event.Details)
	}

	if err := app.Save(record); err != nil {
		return fmt.Errorf("store: save audit event: %w", err)
	}

	return nil
}

// SPDX-License-Identifier: MPL-2.0

package jobs

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/pocketbase/pocketbase/tools/filesystem/blob"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/telemetry"
)

// Orphan-scan operational events from the telemetry registry.
const (
	orphanRunEvent         = "united.orphan_scan.run"
	orphanBrakeEvent       = "united.orphan_scan.brake"
	orphanItemFailureEvent = "united.orphan_scan.item_failure"
)

// scanOutcomes are the registry's declared outcomes for united.orphan_scan.run.
const (
	orphanOutcomeSuccess = "success"
	orphanOutcomePartial = "partial"
	orphanOutcomeBraked  = "braked"
	orphanOutcomeFailed  = "failed"
)

// What percentage is measured against.
const orphanPercentDenominator = 100

var (
	// orphanMinAge is the fixed age guard. A listed object younger than this is
	// never a candidate, independent of lease, size, or retention policy.
	orphanMinAge = 24 * time.Hour
	// orphanBrakeMin is the smallest candidate count that trips the brake.
	orphanBrakeMin = 100
	// orphanBrakePercent is the listed-object percentage that trips the brake
	// when it exceeds orphanBrakeMin.
	orphanBrakePercent = 5
	// orphanPageSize bounds how many state_versions rows the committed-key scan
	// holds at once.
	orphanPageSize = 1000

	// orphanBeforeDelete is a test seam. It runs after a key is chosen as an
	// uncommitted candidate and immediately before its delete. It is nil in
	// production.
	orphanBeforeDelete func(key string)
	// orphanAfterCommittedSet is a test seam. It runs after the committed-key
	// set is built and before candidates are selected. It is nil in production.
	orphanAfterCommittedSet func()
)

// orphanScanResult carries one run's counters into its events.
type orphanScanResult struct {
	listed      int
	candidates  int
	deleted     int
	skipped     int
	failed      int
	braked      bool
	interrupted bool
}

// OrphanSummary reports one reconciliation run's counters. The offline forced
// cleanup prints it; the cron callback discards it.
type OrphanSummary struct {
	Listed     int
	Candidates int
	Deleted    int
	Skipped    int
	Failed     int
	Braked     bool
}

// summary converts the internal counters into the public result.
func (r orphanScanResult) summary() OrphanSummary {
	return OrphanSummary{
		Listed:     r.listed,
		Candidates: r.candidates,
		Deleted:    r.deleted,
		Skipped:    r.skipped,
		Failed:     r.failed,
		Braked:     r.braked,
	}
}

// outcome classifies the run from its counters and brake state.
func (r orphanScanResult) outcome() string {
	switch {
	case r.failed > 0:
		return orphanOutcomeFailed
	case r.braked:
		return orphanOutcomeBraked
	case r.interrupted:
		return orphanOutcomePartial
	default:
		return orphanOutcomeSuccess
	}
}

// RunOrphanReconciliation scans the state_versions storage prefix for objects
// that no version record references and deletes those older than the fixed age
// guard. A non-forced run brakes before deleting when the candidate set exceeds
// max(orphanBrakeMin, orphanBrakePercent of listed). The cron callback delegates
// here and discards the summary.
func RunOrphanReconciliation(ctx context.Context, deps Deps, force bool) {
	_, _ = RunOrphanReconciliationOnce(ctx, deps, force)
}

// RunOrphanReconciliationOnce runs one reconciliation pass and returns its
// counters. Only the offline forced cleanup passes force=true; it reuses this
// path with the brake disabled. A refused single-flight run returns a zero
// summary without an error.
func RunOrphanReconciliationOnce(ctx context.Context, deps Deps, force bool) (OrphanSummary, error) {
	guard := guardsFor(deps).orphan

	release, ok := guard.Try()
	if !ok {
		return OrphanSummary{}, nil
	}

	defer release()

	if ctx == nil {
		ctx = guard.Context()
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	if deps.App == nil {
		logger.LogAttrs(ctx, slog.LevelError,
			"orphan reconciliation skipped: app dependency is missing",
			slog.String("job", orphanReconciliationID),
		)

		return OrphanSummary{}, errors.New("jobs: orphan reconciliation: app dependency is missing")
	}

	start := time.Now()
	result, threshold, err := scanOrphans(ctx, deps.App, deps.Clock, logger, force)

	if result.braked {
		emitOrphanBrake(ctx, logger, result, threshold)
	}

	telemetry.Event(ctx, logger, orphanRunEvent, result.outcome(),
		slog.Int("united.count.listed", result.listed),
		slog.Int("united.count.candidates", result.candidates),
		slog.Int("united.count.deleted", result.deleted),
		slog.Int("united.count.skipped", result.skipped),
		slog.Int("united.count.failed", result.failed),
		slog.Int64("united.duration_ms", time.Since(start).Milliseconds()),
	)

	return result.summary(), err
}

// scanOrphans lists the collection prefix, builds the committed-key set, and
// deletes eligible candidates. It returns the run's counters, the brake
// threshold it applied, and a fatal scan error.
func scanOrphans(
	ctx context.Context,
	app core.App,
	clock state.Clock,
	logger *slog.Logger,
	force bool,
) (orphanScanResult, int, error) {
	result := orphanScanResult{}

	fsys, prefix, err := openStateVersionsFilesystem(app)
	if err != nil {
		result.failed = 1

		return result, 0, err
	}

	defer func() { _ = fsys.Close() }()

	objects, err := fsys.List(prefix)
	if err != nil {
		result.failed = 1

		return result, 0, err
	}

	result.listed = len(objects)

	committed, err := committedStateFiles(app, prefix, orphanPageSize)
	if err != nil {
		result.failed = 1

		return result, 0, err
	}

	if orphanAfterCommittedSet != nil {
		orphanAfterCommittedSet()
	}

	candidates := orphanCandidates(objects, committed, orphanCutoff(clock))
	result.candidates = len(candidates)

	threshold := orphanBrakeThreshold(result.listed, orphanBrakeMin, orphanBrakePercent)
	if !force && result.candidates > threshold {
		result.braked = true

		return result, threshold, nil
	}

	result.deleted, result.failed, result.skipped, result.interrupted = deleteOrphans(
		ctx, app, fsys, prefix, candidates, logger,
	)

	return result, threshold, nil
}

// openStateVersionsFilesystem opens one filesystem handle for the run and
// resolves the collection's storage prefix. The caller closes the filesystem.
func openStateVersionsFilesystem(app core.App) (*filesystem.System, string, error) {
	collection, err := app.FindCollectionByNameOrId("state_versions")
	if err != nil {
		return nil, "", err
	}

	fsys, err := app.NewFilesystem()
	if err != nil {
		return nil, "", err
	}

	return fsys, collection.Id + "/", nil
}

// orphanCutoff returns the oldest modification time still treated as young.
func orphanCutoff(clock state.Clock) time.Time {
	now := time.Now().UTC()
	if clock != nil {
		now = clock.Now()
	}

	return now.Add(-orphanMinAge)
}

// orphanCandidates selects listed keys absent from the committed set that are
// older than the cutoff.
func orphanCandidates(
	objects []*blob.ListObject,
	committed map[string]struct{},
	cutoff time.Time,
) []string {
	candidates := make([]string, 0, len(objects))

	for _, object := range objects {
		if object == nil || object.Key == "" {
			continue
		}

		if _, ok := committed[object.Key]; ok {
			continue
		}

		if !object.ModTime.Before(cutoff) {
			continue
		}

		candidates = append(candidates, object.Key)
	}

	return candidates
}

// committedStateFiles builds the committed-key set in pages of at most pageSize
// state_versions rows. It holds only the resulting key strings.
func committedStateFiles(app core.App, prefix string, pageSize int) (map[string]struct{}, error) {
	if pageSize <= 0 {
		pageSize = 1
	}

	keys := make(map[string]struct{})

	for offset := 0; ; {
		records, err := app.FindRecordsByFilter("state_versions", "", "id", pageSize, offset)
		if err != nil {
			return nil, err
		}

		for _, record := range records {
			name := record.GetString("file")
			if name == "" {
				continue
			}

			keys[prefix+record.Id+"/"+name] = struct{}{}
		}

		if len(records) < pageSize {
			return keys, nil
		}

		offset += len(records)
	}
}

// deleteOrphans deletes every candidate, honoring context cancellation between
// items. A missing object is success, a version record that appeared after the
// committed set was built is skipped, and a remaining candidate after
// cancellation is skipped so the counters reconcile with the candidate count.
func deleteOrphans(
	ctx context.Context,
	app core.App,
	fsys *filesystem.System,
	prefix string,
	candidates []string,
	logger *slog.Logger,
) (int, int, int, bool) {
	deleted, failed, skipped := 0, 0, 0
	interrupted := false

	for index, key := range candidates {
		if ctx.Err() != nil {
			skipped += len(candidates) - index
			interrupted = true

			break
		}

		recordID := orphanRecordID(prefix, key)

		committed, err := versionFileCommitted(app, recordID, prefix, key)
		if err != nil {
			failed++

			emitOrphanItemFailure(ctx, logger, recordID, err)

			continue
		}

		if committed {
			skipped++

			continue
		}

		if orphanBeforeDelete != nil {
			orphanBeforeDelete(key)
		}

		err = fsys.Delete(key)
		switch {
		case err == nil, errors.Is(err, filesystem.ErrNotFound):
			deleted++
		default:
			failed++

			emitOrphanItemFailure(ctx, logger, recordID, err)
		}
	}

	return deleted, failed, skipped, interrupted
}

// versionFileCommitted reports whether the key is still the stored file of its
// state_versions record.
func versionFileCommitted(app core.App, recordID, prefix, key string) (bool, error) {
	if recordID == "" {
		return false, nil
	}

	record, err := app.FindRecordById("state_versions", recordID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}

		return false, err
	}

	name := record.GetString("file")
	if name == "" {
		return false, nil
	}

	return prefix+recordID+"/"+name == key, nil
}

// orphanRecordID extracts the record ID segment from a key under the prefix.
func orphanRecordID(prefix, key string) string {
	rest := strings.TrimPrefix(key, prefix)
	if rest == key {
		return ""
	}

	id, _, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}

	return id
}

// orphanBrakeThreshold is max(minimum, percent of listed).
func orphanBrakeThreshold(listed, minimum, percent int) int {
	scaled := 0
	if listed > 0 && percent > 0 {
		scaled = listed * percent / orphanPercentDenominator
	}

	if scaled < minimum {
		return minimum
	}

	return scaled
}

// emitOrphanBrake writes the brake event with both counts and the threshold.
func emitOrphanBrake(ctx context.Context, logger *slog.Logger, result orphanScanResult, threshold int) {
	telemetry.Event(ctx, logger, orphanBrakeEvent, orphanOutcomeBraked,
		slog.Int("united.count.listed", result.listed),
		slog.Int("united.count.candidates", result.candidates),
		slog.Int("united.threshold", threshold),
	)
}

// emitOrphanItemFailure writes one per-item failure with the record ID and an
// error class, never an error message or object content.
func emitOrphanItemFailure(
	ctx context.Context,
	logger *slog.Logger,
	recordID string,
	err error,
) {
	attrs := []slog.Attr{slog.String("error.type", cleanupErrorType(err))}

	if recordID != "" {
		attrs = append(attrs, slog.String("united.record.id", recordID))
	}

	telemetry.Event(ctx, logger, orphanItemFailureEvent, "failed", attrs...)
}

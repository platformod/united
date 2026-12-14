// SPDX-License-Identifier: MPL-2.0

// Package telemetry defines United's operational event and metric catalog.
//
// The registry is the single source of truth for signal names, levels, units,
// outcomes, and attributes. Adding a signal is one entry in this file. It is
// part of the PocketBase-free domain core and imports only the standard
// library.
package telemetry

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// EventSpec describes one operational event.
type EventSpec struct {
	// Name is the stable dotted event name, attached as otel.event.name.
	Name string
	// Level is the fallback severity for every outcome not listed in
	// OutcomeLevels.
	Level slog.Level
	// OutcomeLevels overrides Level for outcomes whose severity differs from
	// the fallback. It is nil when Level covers every outcome. Every key must
	// be declared in Outcomes.
	OutcomeLevels map[string]slog.Level
	// Outcomes is the bounded set of united.outcome values for the event.
	Outcomes []string
	// Attributes is the allowlisted set of attribute names the event may carry.
	Attributes []string
	// Description explains when the event is emitted. Free-form text is human
	// context only; Name and outcome are the machine contract.
	Description string
}

// MetricSpec describes one metric instrument.
type MetricSpec struct {
	// Name is the stable dotted instrument name. Durations are seconds and
	// counters never append _total.
	Name string
	// Kind is one of counter, histogram, or gauge.
	Kind string
	// Unit is the instrument unit. Counters use "1"; histograms and gauges
	// require a non-empty unit such as "s" or "By".
	Unit string
	// Attributes is the bounded set of attribute names the instrument carries.
	// The metric catalog never includes group, state, credential, or lock
	// identifiers.
	Attributes []string
	// Description explains what the instrument measures.
	Description string
}

// Signal naming rules. Names are lower-case, dot-delimited segments of
// alphanumerics joined by single underscores. The seed catalog contains
// two-segment names such as united.panic and underscored segments such as
// orphan_scan, so the rule permits both. The http.server.* and pb.* prefixes
// are approved for standard HTTP instruments and mirrored PocketBase values.
const (
	signalNameSegment = `[a-z0-9]+(?:_[a-z0-9]+)*`
	unitedPrefix      = `united\.`
	approvedPrefix    = `(?:http\.server|pb)\.`
)

var (
	unitedSignalName   = regexp.MustCompile(`^` + unitedPrefix + signalNameSegment + `(?:\.` + signalNameSegment + `)*$`)
	approvedSignalName = regexp.MustCompile(`^` + approvedPrefix + signalNameSegment + `(?:\.` + signalNameSegment + `)*$`)
)

// forbiddenMetricAttributes are identifiers that must never appear as metric
// attributes because they would expose state content, group or credential
// identity, lock material, or state size to an unbounded label set. Each name
// is also rejected with its united. prefix.
var forbiddenMetricAttributes = map[string]struct{}{
	"state.document": {},
	"state.name":     {},
	"group.id":       {},
	"credential.id":  {},
	"lock.id":        {},
	"lock.payload":   {},
	"state.bytes":    {},
}

var (
	registryMu     sync.RWMutex
	eventRegistry  = seedEvents()
	metricRegistry = seedMetrics()
)

// RegisterEvent adds an event to the registry. It appends without validating,
// so repeated registration remains visible to Validate. Call Validate after
// registration to reject duplicates and malformed descriptors.
func RegisterEvent(spec EventSpec) {
	registryMu.Lock()
	defer registryMu.Unlock()

	eventRegistry = append(eventRegistry, cloneEvent(spec))
}

// RegisterMetric adds a metric to the registry. It appends without validating,
// so repeated registration remains visible to Validate. Call Validate after
// registration to reject duplicates and malformed descriptors.
func RegisterMetric(spec MetricSpec) {
	registryMu.Lock()
	defer registryMu.Unlock()

	metricRegistry = append(metricRegistry, cloneMetric(spec))
}

// Events returns a copy of the registered events, sorted by name. Mutating the
// result, including its slices and OutcomeLevels maps, does not affect the
// registry.
func Events() []EventSpec {
	events := snapshotEvents()

	sort.Slice(events, func(i, j int) bool { return events[i].Name < events[j].Name })

	return events
}

// Metrics returns a copy of the registered metrics, sorted by name. Mutating
// the result, including its slices, does not affect the registry.
func Metrics() []MetricSpec {
	metrics := snapshotMetrics()

	sort.Slice(metrics, func(i, j int) bool { return metrics[i].Name < metrics[j].Name })

	return metrics
}

// CheckOutcome reports whether outcome is declared by the named event. It
// returns an error for an unknown event or an outcome the event does not
// declare.
func CheckOutcome(name, outcome string) error {
	registryMu.RLock()
	defer registryMu.RUnlock()

	for _, event := range eventRegistry {
		if event.Name != name {
			continue
		}

		for _, declared := range event.Outcomes {
			if declared == outcome {
				return nil
			}
		}

		return fmt.Errorf("telemetry: event %q does not declare outcome %q", name, outcome)
	}

	return fmt.Errorf("telemetry: unknown event %q", name)
}

// LookupEvent returns a copy of the named event. The boolean reports whether
// the event is registered. Mutating the returned spec, including its slices and
// OutcomeLevels map, does not affect the registry.
func LookupEvent(name string) (EventSpec, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()

	for _, event := range eventRegistry {
		if event.Name == name {
			return cloneEvent(event), true
		}
	}

	return EventSpec{}, false
}

// Validate checks the registered catalog for duplicates, malformed names,
// invalid metric kinds or units, forbidden metric attributes, and incomplete
// outcome declarations. It returns nil when the catalog is valid.
func Validate() error {
	errs := validateEvents(snapshotEvents())
	errs = append(errs, validateMetrics(snapshotMetrics())...)

	return errors.Join(errs...)
}

// reset restores the seeded catalog. It exists for tests only.
func reset() {
	registryMu.Lock()
	defer registryMu.Unlock()

	eventRegistry = seedEvents()
	metricRegistry = seedMetrics()
}

func snapshotEvents() []EventSpec {
	registryMu.RLock()
	defer registryMu.RUnlock()

	return cloneEvents(eventRegistry)
}

func snapshotMetrics() []MetricSpec {
	registryMu.RLock()
	defer registryMu.RUnlock()

	return cloneMetrics(metricRegistry)
}

func validateEvents(events []EventSpec) []error {
	var errs []error

	names := make(map[string]struct{}, len(events))

	for _, event := range events {
		if _, duplicate := names[event.Name]; duplicate {
			errs = append(errs, fmt.Errorf("telemetry: duplicate event name %q", event.Name))
		}

		names[event.Name] = struct{}{}
		errs = append(errs, validateEvent(event)...)
	}

	return errs
}

func validateEvent(event EventSpec) []error {
	var errs []error

	if !validSignalName(event.Name) {
		errs = append(errs, fmt.Errorf("telemetry: malformed event name %q", event.Name))
	}

	declared := make(map[string]struct{}, len(event.Outcomes))
	if len(event.Outcomes) == 0 {
		errs = append(errs, fmt.Errorf("telemetry: event %q has no outcomes", event.Name))
	}

	for _, outcome := range event.Outcomes {
		if outcome == "" {
			errs = append(errs, fmt.Errorf("telemetry: event %q has an empty outcome", event.Name))

			continue
		}

		if _, duplicate := declared[outcome]; duplicate {
			errs = append(errs, fmt.Errorf("telemetry: event %q has duplicate outcome %q", event.Name, outcome))
		}

		declared[outcome] = struct{}{}
	}

	for outcome := range event.OutcomeLevels {
		if _, ok := declared[outcome]; !ok {
			errs = append(errs, fmt.Errorf(
				"telemetry: event %q level for outcome %q is not a declared outcome", event.Name, outcome))
		}
	}

	return errs
}

func validateMetrics(metrics []MetricSpec) []error {
	var errs []error

	names := make(map[string]struct{}, len(metrics))

	for _, metric := range metrics {
		if _, duplicate := names[metric.Name]; duplicate {
			errs = append(errs, fmt.Errorf("telemetry: duplicate metric name %q", metric.Name))
		}

		names[metric.Name] = struct{}{}
		errs = append(errs, validateMetric(metric)...)
	}

	return errs
}

func validateMetric(metric MetricSpec) []error {
	var errs []error

	if !validSignalName(metric.Name) {
		errs = append(errs, fmt.Errorf("telemetry: malformed metric name %q", metric.Name))
	}

	switch metric.Kind {
	case "counter":
		if metric.Unit != "1" {
			errs = append(errs, fmt.Errorf(
				"telemetry: counter %q has unit %q, want %q", metric.Name, metric.Unit, "1"))
		}
	case "histogram", "gauge":
		if metric.Unit == "" {
			errs = append(errs, fmt.Errorf("telemetry: %s %q requires a unit", metric.Kind, metric.Name))
		}
	default:
		errs = append(errs, fmt.Errorf(
			"telemetry: metric %q has kind %q, want counter, histogram, or gauge", metric.Name, metric.Kind))
	}

	for _, attribute := range metric.Attributes {
		if isForbiddenMetricAttribute(attribute) {
			errs = append(errs, fmt.Errorf(
				"telemetry: metric %q attribute %q is forbidden", metric.Name, attribute))
		}
	}

	return errs
}

func validSignalName(name string) bool {
	return unitedSignalName.MatchString(name) || approvedSignalName.MatchString(name)
}

func isForbiddenMetricAttribute(name string) bool {
	if _, forbidden := forbiddenMetricAttributes[name]; forbidden {
		return true
	}

	if strings.HasPrefix(name, "united.") {
		_, forbidden := forbiddenMetricAttributes[strings.TrimPrefix(name, "united.")]

		return forbidden
	}

	return false
}

func cloneEvent(spec EventSpec) EventSpec {
	spec.Outcomes = append([]string(nil), spec.Outcomes...)
	spec.Attributes = append([]string(nil), spec.Attributes...)

	if spec.OutcomeLevels != nil {
		levels := make(map[string]slog.Level, len(spec.OutcomeLevels))
		for outcome, level := range spec.OutcomeLevels {
			levels[outcome] = level
		}

		spec.OutcomeLevels = levels
	}

	return spec
}

func cloneEvents(specs []EventSpec) []EventSpec {
	clones := make([]EventSpec, len(specs))
	for i, spec := range specs {
		clones[i] = cloneEvent(spec)
	}

	return clones
}

func cloneMetric(spec MetricSpec) MetricSpec {
	spec.Attributes = append([]string(nil), spec.Attributes...)

	return spec
}

func cloneMetrics(specs []MetricSpec) []MetricSpec {
	clones := make([]MetricSpec, len(specs))
	for i, spec := range specs {
		clones[i] = cloneMetric(spec)
	}

	return clones
}

// seedEvents is the initial event catalog from #561. Adding an event is one
// entry in this table.
//
//nolint:funlen,maintidx // The catalog is a flat table; splitting it would hide entries from the reader.
func seedEvents() []EventSpec {
	return []EventSpec{
		{
			Name:  "united.auth.terraform",
			Level: slog.LevelDebug,
			OutcomeLevels: map[string]slog.Level{
				"unknown_identity":    slog.LevelWarn,
				"bad_password":        slog.LevelWarn,
				"disabled_credential": slog.LevelWarn,
				"suspended_group":     slog.LevelWarn,
				"pending_retirement":  slog.LevelWarn,
			},
			Outcomes: []string{
				"success",
				"unknown_identity",
				"bad_password",
				"disabled_credential",
				"suspended_group",
				"pending_retirement",
			},
			Attributes: []string{
				"client.address",
				"united.username",
				"united.credential.id",
				"http.route",
			},
			Description: "A Terraform credential validation succeeded or failed. Success is DEBUG; every failure is WARN.",
		},
		{
			Name:  "united.state.read",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"not_found":    slog.LevelDebug,
				"unauthorized": slog.LevelWarn,
				"forbidden":    slog.LevelWarn,
				"gone":         slog.LevelWarn,
				"error":        slog.LevelError,
			},
			Outcomes: []string{"success", "not_found", "unauthorized", "forbidden", "gone", "error"},
			Attributes: []string{
				"united.group.id",
				"united.state.name",
				"united.bytes",
				"united.duration_ms",
			},
			Description: "A state document read completed. Success is INFO, a missing state is DEBUG, " +
				"an expected rejection is WARN, and an internal failure is ERROR.",
		},
		{
			Name:  "united.state.write",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"conflict":  slog.LevelWarn,
				"locked":    slog.LevelWarn,
				"gone":      slog.LevelWarn,
				"invalid":   slog.LevelWarn,
				"too_large": slog.LevelWarn,
				"error":     slog.LevelError,
			},
			Outcomes: []string{"success", "conflict", "locked", "gone", "invalid", "too_large", "error"},
			Attributes: []string{
				"united.group.id",
				"united.state.name",
				"united.bytes",
				"united.duration_ms",
			},
			Description: "A state document write completed. Success is INFO, an expected rejection is WARN, " +
				"and an internal failure is ERROR.",
		},
		{
			Name:  "united.state.delete",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"not_found": slog.LevelWarn,
				"locked":    slog.LevelWarn,
				"error":     slog.LevelError,
			},
			Outcomes: []string{"success", "not_found", "locked", "error"},
			Attributes: []string{
				"united.group.id",
				"united.state.name",
				"united.duration_ms",
			},
			Description: "A state delete completed. Success is INFO, an expected rejection is WARN, " +
				"and an internal failure is ERROR.",
		},
		{
			Name:  "united.lock.acquire",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"idempotent": slog.LevelDebug,
				"contended":  slog.LevelWarn,
				"gone":       slog.LevelWarn,
				"invalid":    slog.LevelWarn,
				"error":      slog.LevelError,
			},
			Outcomes: []string{"acquired", "idempotent", "contended", "gone", "invalid", "error"},
			Attributes: []string{
				"united.group.id",
				"united.state.name",
				"united.duration_ms",
			},
			Description: "A state lock acquisition completed. Acquisition is INFO, an idempotent repeat " +
				"is DEBUG, an expected rejection is WARN, and an internal failure is ERROR.",
		},
		{
			Name:  "united.lock.release",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"mismatched": slog.LevelWarn,
				"error":      slog.LevelError,
			},
			Outcomes: []string{"released", "not_found", "mismatched", "error"},
			Attributes: []string{
				"united.group.id",
				"united.state.name",
			},
			Description: "A state lock release completed. Release and an absent lock are INFO, " +
				"a mismatched lock is WARN, and an internal failure is ERROR.",
		},
		{
			Name:        "united.lock.expire",
			Level:       slog.LevelInfo,
			Outcomes:    []string{"expired"},
			Attributes:  []string{"united.group.id", "united.state.name"},
			Description: "An expired state lock was reaped.",
		},
		{
			Name:  "united.lock.force_unlock",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"not_found": slog.LevelWarn,
				"error":     slog.LevelError,
			},
			Outcomes: []string{"released", "not_found", "error"},
			Attributes: []string{
				"united.group.id",
				"united.state.name",
			},
			Description: "A forced state unlock completed. Release is INFO, an absent lock is WARN, " +
				"and an internal failure is ERROR.",
		},
		{
			Name:  "united.cleanup.run",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"partial": slog.LevelWarn,
				"failed":  slog.LevelError,
			},
			Outcomes: []string{"success", "partial", "failed"},
			Attributes: []string{
				"united.phase",
				"united.count.scanned",
				"united.count.deleted",
				"united.count.skipped",
				"united.count.failed",
				"united.count.remaining",
				"united.duration_ms",
				"united.budget_hit",
			},
			Description: "A cleanup run finished. Success is INFO, a partial run is WARN, and a failed run is ERROR.",
		},
		{
			Name:        "united.cleanup.skipped",
			Level:       slog.LevelInfo,
			Outcomes:    []string{"overlap", "shutdown"},
			Attributes:  []string{"united.phase"},
			Description: "A cleanup run was skipped because another run overlapped or shutdown started.",
		},
		{
			Name:     "united.cleanup.item_failure",
			Level:    slog.LevelError,
			Outcomes: []string{"failed"},
			Attributes: []string{
				"united.phase",
				"united.group.id",
				"united.version.id",
				"error.type",
			},
			Description: "One cleanup item failed to delete.",
		},
		{
			Name:  "united.orphan_scan.run",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"partial": slog.LevelWarn,
				"braked":  slog.LevelError,
				"failed":  slog.LevelError,
			},
			Outcomes: []string{"success", "partial", "braked", "failed"},
			Attributes: []string{
				"united.count.listed",
				"united.count.candidates",
				"united.count.deleted",
				"united.count.skipped",
				"united.count.failed",
				"united.duration_ms",
			},
			Description: "An orphan scan finished. Success is INFO; an interrupted run is WARN; " +
				"a reconciliation brake or an internal failure is ERROR.",
		},
		{
			Name:     "united.orphan_scan.brake",
			Level:    slog.LevelError,
			Outcomes: []string{"braked"},
			Attributes: []string{
				"united.count.listed",
				"united.count.candidates",
				"united.threshold",
			},
			Description: "Orphan deletion stopped because the candidate set exceeded the reconciliation brake.",
		},
		{
			Name:     "united.orphan_scan.item_failure",
			Level:    slog.LevelError,
			Outcomes: []string{"failed"},
			Attributes: []string{
				"united.record.id",
				"error.type",
			},
			Description: "One orphaned state object failed to delete.",
		},
		{
			Name:  "united.integrity_scan.run",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"partial": slog.LevelError,
				"failed":  slog.LevelError,
			},
			Outcomes: []string{"success", "partial", "failed"},
			Attributes: []string{
				"united.count.checked",
				"united.count.failed",
				"united.count.remaining",
				"united.duration_ms",
			},
			Description: "A state integrity scan finished. Success is INFO; a partial or failed scan is ERROR.",
		},
		{
			Name:     "united.integrity_scan.failure",
			Level:    slog.LevelError,
			Outcomes: []string{"missing", "decrypt", "length", "digest"},
			Attributes: []string{
				"united.version.id",
				"united.state.id",
				"united.group.id",
			},
			Description: "One state version failed an integrity check.",
		},
		{
			Name:     "united.storage.delete_failure",
			Level:    slog.LevelWarn,
			Outcomes: []string{"failed"},
			Attributes: []string{
				"united.record.id",
				"error.type",
			},
			Description: "A post-commit encrypted state object deletion failed.",
		},
		{
			Name:  "united.startup.validation",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"key_mismatch":     slog.LevelError,
				"sentinel_failure": slog.LevelError,
			},
			Outcomes:   []string{"success", "key_mismatch", "sentinel_failure"},
			Attributes: []string{"united.key_generation"},
			Description: "The startup key-generation and sentinel gate ran. Success is INFO; " +
				"a mismatch or sentinel failure is ERROR.",
		},
		{
			Name:        "united.startup.ready",
			Level:       slog.LevelInfo,
			Outcomes:    []string{"ready"},
			Attributes:  []string{"united.build.version", "united.key_generation", "united.telemetry.enabled"},
			Description: "The service finished startup validation and is ready to serve.",
		},
		{
			Name:        "united.shutdown",
			Level:       slog.LevelInfo,
			Outcomes:    []string{"shutdown"},
			Attributes:  []string{"united.reason", "united.flush_result"},
			Description: "The service is shutting down and reports the flush result.",
		},
		{
			Name:  "united.telemetry.init",
			Level: slog.LevelInfo,
			OutcomeLevels: map[string]slog.Level{
				"failure": slog.LevelError,
			},
			Outcomes:    []string{"success", "failure"},
			Attributes:  []string{"united.telemetry.signals", "united.telemetry.exporters"},
			Description: "Telemetry initialisation resolved the enabled signals and exporters. Failure is ERROR.",
		},
		{
			Name:        "united.telemetry.export_failure",
			Level:       slog.LevelWarn,
			Outcomes:    []string{"failed"},
			Attributes:  []string{"united.signal", "error.type"},
			Description: "An OpenTelemetry exporter reported a failure.",
		},
		{
			Name:     "united.panic",
			Level:    slog.LevelError,
			Outcomes: []string{"panic"},
			Attributes: []string{
				"exception.type",
				"exception.message",
				"exception.stacktrace",
			},
			Description: "A recovered panic was reported with a sanitised message and stack trace.",
		},
		{
			Name:     "united.pocketbase.log",
			Level:    slog.LevelInfo,
			Outcomes: []string{"mirrored"},
			Attributes: []string{
				"pb.type",
				"pb.method",
				"url.path",
				"pb.status",
				"pb.exec_time_ms",
				"pb.auth",
				"pb.user_ip",
				"pb.remote_ip",
				"pb.error",
				"united.request.id",
			},
			Description: "A safe subset of a PocketBase _logs row was mirrored. The effective level " +
				"follows the source row; Level is the fallback.",
		},
		{
			Name:        "united.config.invalid",
			Level:       slog.LevelError,
			Outcomes:    []string{"invalid"},
			Attributes:  []string{"united.config.field", "error.type"},
			Description: "Configuration validation failed before the logger or PocketBase was ready. Bootstrap stdout only.",
		},
	}
}

// seedMetrics is the initial metric catalog from #561. Adding a metric is one
// entry in this table.
//
//nolint:funlen // The catalog is a flat table; splitting it would hide entries from the reader.
func seedMetrics() []MetricSpec {
	return []MetricSpec{
		{
			Name:        "http.server.request.duration",
			Kind:        "histogram",
			Unit:        "s",
			Attributes:  []string{"http.route", "http.request.method", "http.response.status_code"},
			Description: "Duration of inbound HTTP requests.",
		},
		{
			Name:        "http.server.request.body.size",
			Kind:        "histogram",
			Unit:        "By",
			Attributes:  []string{"http.route", "http.request.method"},
			Description: "Size of inbound HTTP request bodies.",
		},
		{
			Name:        "http.server.response.body.size",
			Kind:        "histogram",
			Unit:        "By",
			Attributes:  []string{"http.route", "http.request.method", "http.response.status_code"},
			Description: "Size of outbound HTTP response bodies.",
		},
		{
			Name:        "united.state.operations",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"operation", "outcome"},
			Description: "State operations by operation and outcome.",
		},
		{
			Name:        "united.state.operation.duration",
			Kind:        "histogram",
			Unit:        "s",
			Attributes:  []string{"operation", "outcome"},
			Description: "Duration of state operations by operation and outcome.",
		},
		{
			Name:        "united.state.document.size",
			Kind:        "histogram",
			Unit:        "By",
			Attributes:  []string{"operation"},
			Description: "Size of state documents by operation.",
		},
		{
			Name:        "united.auth.attempts",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"outcome"},
			Description: "Terraform credential validation attempts by outcome.",
		},
		{
			Name:        "united.lock.operations",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"operation", "outcome"},
			Description: "State lock operations by operation and outcome.",
		},
		{
			Name:        "united.cleanup.runs",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"phase", "outcome"},
			Description: "Cleanup runs by phase and outcome.",
		},
		{
			Name:        "united.cleanup.run.duration",
			Kind:        "histogram",
			Unit:        "s",
			Attributes:  []string{"phase"},
			Description: "Duration of cleanup runs by phase.",
		},
		{
			Name:        "united.cleanup.items",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"phase", "result"},
			Description: "Cleanup items by phase and result.",
		},
		{
			Name:        "united.cleanup.backlog",
			Kind:        "gauge",
			Unit:        "1",
			Attributes:  []string{"phase"},
			Description: "Cleanup-eligible backlog by phase.",
		},
		{
			Name:        "united.cleanup.last_success_age",
			Kind:        "gauge",
			Unit:        "s",
			Attributes:  []string{"phase"},
			Description: "Age of the last successful cleanup run by phase.",
		},
		{
			Name:        "united.orphan_scan.runs",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"outcome"},
			Description: "Orphan scan runs by outcome.",
		},
		{
			Name:        "united.orphan_scan.objects",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"result"},
			Description: "Orphan scan objects by result.",
		},
		{
			Name:        "united.orphan_scan.brake",
			Kind:        "counter",
			Unit:        "1",
			Description: "Orphan scan reconciliation brakes.",
		},
		{
			Name:        "united.orphan_scan.last_success_age",
			Kind:        "gauge",
			Unit:        "s",
			Description: "Age of the last successful orphan scan.",
		},
		{
			Name:        "united.integrity_scan.runs",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"outcome"},
			Description: "State integrity scan runs by outcome.",
		},
		{
			Name:        "united.integrity_scan.versions",
			Kind:        "counter",
			Unit:        "1",
			Attributes:  []string{"result"},
			Description: "State integrity scan versions by result.",
		},
		{
			Name:        "united.integrity_scan.duration",
			Kind:        "histogram",
			Unit:        "s",
			Description: "Duration of state integrity scans.",
		},
		{
			Name:        "united.integrity_scan.last_success_age",
			Kind:        "gauge",
			Unit:        "s",
			Description: "Age of the last successful state integrity scan.",
		},
		{
			Name:        "united.storage.delete_failures",
			Kind:        "counter",
			Unit:        "1",
			Description: "Post-commit encrypted state object deletion failures.",
		},
	}
}

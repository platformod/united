// SPDX-License-Identifier: MPL-2.0

package telemetry_test

import (
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/platformod/united/internal/telemetry"
)

// resetRegistry restores the seeded catalog before each test and leaves the
// package-level registry clean for the next test.
func resetRegistry(t *testing.T) {
	t.Helper()

	telemetry.ResetForTest()
	t.Cleanup(telemetry.ResetForTest)
}

func testEvent(name string) telemetry.EventSpec {
	return telemetry.EventSpec{
		Name:        name,
		Level:       slog.LevelInfo,
		Outcomes:    []string{"success"},
		Attributes:  []string{"united.group.id"},
		Description: "test event",
	}
}

func testMetric(name, kind, unit string) telemetry.MetricSpec {
	return telemetry.MetricSpec{
		Name:        name,
		Kind:        kind,
		Unit:        unit,
		Attributes:  []string{"united.operation"},
		Description: "test metric",
	}
}

func findEvent(t *testing.T, name string) telemetry.EventSpec {
	t.Helper()

	for _, event := range telemetry.Events() {
		if event.Name == name {
			return event
		}
	}

	t.Fatalf("event %q is not in the registry", name)

	return telemetry.EventSpec{}
}

func TestRegistryRejectsDuplicate(t *testing.T) {
	t.Run("event", func(t *testing.T) {
		resetRegistry(t)

		telemetry.RegisterEvent(testEvent("united.test.event"))
		telemetry.RegisterEvent(testEvent("united.test.event"))

		err := telemetry.Validate()
		if err == nil {
			t.Fatal("Validate() = nil, want a duplicate event error")
		}

		if !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("Validate() error = %q, want it to mention a duplicate", err)
		}
	})

	t.Run("metric", func(t *testing.T) {
		resetRegistry(t)

		telemetry.RegisterMetric(testMetric("united.test.metric", "counter", "1"))
		telemetry.RegisterMetric(testMetric("united.test.metric", "counter", "1"))

		err := telemetry.Validate()
		if err == nil {
			t.Fatal("Validate() = nil, want a duplicate metric error")
		}

		if !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("Validate() error = %q, want it to mention a duplicate", err)
		}
	})
}

func TestRegistryRejectsMalformedName(t *testing.T) {
	badNames := []string{
		"",
		"united",
		"united.",
		"united..read",
		"United.state.read",
		"united.State.read",
		"united.state.Read",
		"other.event.name",
		"http.server",
	}

	for _, name := range badNames {
		t.Run("event_"+strings.ReplaceAll(name, ".", "_"), func(t *testing.T) {
			resetRegistry(t)
			telemetry.RegisterEvent(testEvent(name))

			if err := telemetry.Validate(); err == nil {
				t.Fatalf("Validate() = nil for event name %q, want a malformed-name error", name)
			}
		})

		t.Run("metric_"+strings.ReplaceAll(name, ".", "_"), func(t *testing.T) {
			resetRegistry(t)
			telemetry.RegisterMetric(testMetric(name, "counter", "1"))

			if err := telemetry.Validate(); err == nil {
				t.Fatalf("Validate() = nil for metric name %q, want a malformed-name error", name)
			}
		})
	}

	t.Run("approved prefixes", func(t *testing.T) {
		resetRegistry(t)

		telemetry.RegisterEvent(testEvent("pb.cron.run"))
		telemetry.RegisterEvent(testEvent("http.server.request"))
		telemetry.RegisterMetric(testMetric("pb.cron.duration", "histogram", "s"))

		if err := telemetry.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want approved http.server.* and pb.* names to pass", err)
		}
	})
}

func TestRegistryRequiresUnitForHistogramAndGauge(t *testing.T) {
	tests := []struct {
		kind    string
		unit    string
		wantErr bool
	}{
		{kind: "histogram", unit: "", wantErr: true},
		{kind: "gauge", unit: "", wantErr: true},
		{kind: "counter", unit: "", wantErr: true},
		{kind: "counter", unit: "seconds", wantErr: true},
		{kind: "histogram", unit: "s", wantErr: false},
		{kind: "gauge", unit: "1", wantErr: false},
		{kind: "counter", unit: "1", wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.kind+"_"+tt.unit, func(t *testing.T) {
			resetRegistry(t)
			telemetry.RegisterMetric(testMetric("united.test.metric", tt.kind, tt.unit))

			err := telemetry.Validate()
			if tt.wantErr && err == nil {
				t.Fatalf("Validate() = nil for %s with unit %q, want an error", tt.kind, tt.unit)
			}

			if !tt.wantErr && err != nil {
				t.Fatalf("Validate() = %v for %s with unit %q, want nil", err, tt.kind, tt.unit)
			}
		})
	}

	t.Run("unknown kind", func(t *testing.T) {
		resetRegistry(t)
		telemetry.RegisterMetric(testMetric("united.test.metric", "summary", "1"))

		if err := telemetry.Validate(); err == nil {
			t.Fatal("Validate() = nil for kind summary, want an error")
		}
	})
}

func TestRegistryRejectsUndeclaredOutcome(t *testing.T) {
	t.Run("check outcome", func(t *testing.T) {
		resetRegistry(t)
		telemetry.RegisterEvent(telemetry.EventSpec{
			Name:     "united.test.event",
			Level:    slog.LevelInfo,
			Outcomes: []string{"success", "failure"},
			OutcomeLevels: map[string]slog.Level{
				"failure": slog.LevelError,
			},
			Description: "test event",
		})

		for _, outcome := range []string{"success", "failure"} {
			if err := telemetry.CheckOutcome("united.test.event", outcome); err != nil {
				t.Fatalf("CheckOutcome(%q) = %v, want nil", outcome, err)
			}
		}

		if err := telemetry.CheckOutcome("united.test.event", "missing"); err == nil {
			t.Fatal("CheckOutcome() = nil for an undeclared outcome, want an error")
		}

		if err := telemetry.CheckOutcome("united.test.unknown", "success"); err == nil {
			t.Fatal("CheckOutcome() = nil for an unknown event, want an error")
		}

		if err := telemetry.CheckOutcome("united.state.read", "error"); err != nil {
			t.Fatalf("CheckOutcome() = %v for a seeded event outcome, want nil", err)
		}
	})

	t.Run("undeclared outcome level", func(t *testing.T) {
		resetRegistry(t)
		telemetry.RegisterEvent(telemetry.EventSpec{
			Name:     "united.test.event",
			Level:    slog.LevelInfo,
			Outcomes: []string{"success"},
			OutcomeLevels: map[string]slog.Level{
				"failure": slog.LevelError,
			},
			Description: "test event",
		})

		err := telemetry.Validate()
		if err == nil {
			t.Fatal("Validate() = nil, want an undeclared-outcome-level error")
		}

		if !strings.Contains(err.Error(), "not a declared outcome") {
			t.Fatalf("Validate() error = %q, want it to mention a declared outcome", err)
		}
	})
}

func TestRegistryRejectsForbiddenAttribute(t *testing.T) {
	forbidden := []string{
		"state.document",
		"state.name",
		"group.id",
		"credential.id",
		"lock.id",
		"lock.payload",
		"state.bytes",
	}

	for _, base := range forbidden {
		for _, attribute := range []string{base, "united." + base} {
			t.Run(strings.ReplaceAll(attribute, ".", "_"), func(t *testing.T) {
				resetRegistry(t)

				metric := testMetric("united.test.metric", "counter", "1")
				metric.Attributes = []string{attribute}
				telemetry.RegisterMetric(metric)

				if err := telemetry.Validate(); err == nil {
					t.Fatalf("Validate() = nil for metric attribute %q, want a forbidden-attribute error", attribute)
				}
			})
		}
	}

	t.Run("events allow identity attributes", func(t *testing.T) {
		resetRegistry(t)

		event := testEvent("united.test.event")
		event.Attributes = []string{"united.group.id", "united.state.name", "united.version.id"}
		telemetry.RegisterEvent(event)

		if err := telemetry.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want event identity attributes to pass", err)
		}
	})
}

func TestRegistryIsDeterministic(t *testing.T) {
	resetRegistry(t)

	assertSorted(t, "Events()", eventNames(telemetry.Events()))
	assertSorted(t, "Metrics()", metricNames(telemetry.Metrics()))

	firstEvents := telemetry.Events()
	if len(firstEvents) == 0 {
		t.Fatal("Events() is empty")
	}

	firstMetrics := telemetry.Metrics()
	if len(firstMetrics) == 0 {
		t.Fatal("Metrics() is empty")
	}

	assertEventsAreCopies(t, firstEvents)
	assertMetricsAreCopies(t, firstMetrics)

	if err := telemetry.Validate(); err != nil {
		t.Fatalf("Validate() = %v after mutating returned copies, want nil", err)
	}
}

func TestRegistrySeedValidates(t *testing.T) {
	resetRegistry(t)

	if err := telemetry.Validate(); err != nil {
		t.Fatalf("Validate() over the seeded catalog = %v, want nil", err)
	}

	if got, want := len(telemetry.Events()), 25; got != want {
		t.Errorf("len(Events()) = %d, want %d", got, want)
	}

	if got, want := len(telemetry.Metrics()), 22; got != want {
		t.Errorf("len(Metrics()) = %d, want %d", got, want)
	}

	assertEventLevels(t, "united.state.read", slog.LevelInfo, map[string]slog.Level{
		"error": slog.LevelError,
	})
	assertEventLevels(t, "united.auth.terraform", slog.LevelDebug, map[string]slog.Level{
		"bad_password": slog.LevelWarn,
	})
	assertEveryOutcomeDeclared(t, telemetry.Events())
}

func assertSorted(t *testing.T, label string, names []string) {
	t.Helper()

	if !sort.StringsAreSorted(names) {
		t.Fatalf("%s is not sorted by name", label)
	}
}

func eventNames(events []telemetry.EventSpec) []string {
	names := make([]string, len(events))
	for i, event := range events {
		names[i] = event.Name
	}

	return names
}

func metricNames(metrics []telemetry.MetricSpec) []string {
	names := make([]string, len(metrics))
	for i, metric := range metrics {
		names[i] = metric.Name
	}

	return names
}

func assertEventsAreCopies(t *testing.T, first []telemetry.EventSpec) {
	t.Helper()

	mutated := telemetry.Events()
	for i := range mutated {
		mutated[i].Name = "mutated"
		mutated[i].Outcomes = append(mutated[i].Outcomes, "mutated")
		mutated[i].Attributes = append(mutated[i].Attributes, "state.document")

		if mutated[i].OutcomeLevels != nil {
			mutated[i].OutcomeLevels["mutated"] = slog.LevelError
		}
	}

	if got := telemetry.Events(); !reflect.DeepEqual(got, first) {
		t.Fatal("mutating the Events() result changed the registry")
	}
}

func assertMetricsAreCopies(t *testing.T, first []telemetry.MetricSpec) {
	t.Helper()

	mutated := telemetry.Metrics()
	for i := range mutated {
		mutated[i].Name = "mutated"
		mutated[i].Attributes = append(mutated[i].Attributes, "state.document")
	}

	if got := telemetry.Metrics(); !reflect.DeepEqual(got, first) {
		t.Fatal("mutating the Metrics() result changed the registry")
	}
}

func assertEventLevels(t *testing.T, name string, level slog.Level, levels map[string]slog.Level) {
	t.Helper()

	event := findEvent(t, name)
	if event.Level != level {
		t.Errorf("%s Level = %v, want %v", name, event.Level, level)
	}

	for outcome, want := range levels {
		if got := event.OutcomeLevels[outcome]; got != want {
			t.Errorf("%s outcome %s level = %v, want %v", name, outcome, got, want)
		}
	}
}

func assertEveryOutcomeDeclared(t *testing.T, events []telemetry.EventSpec) {
	t.Helper()

	for _, event := range events {
		if len(event.Outcomes) == 0 {
			t.Errorf("event %q has no outcomes", event.Name)
		}

		for _, outcome := range event.Outcomes {
			if err := telemetry.CheckOutcome(event.Name, outcome); err != nil {
				t.Errorf("CheckOutcome(%q, %q) = %v, want nil", event.Name, outcome, err)
			}
		}
	}
}

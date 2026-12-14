// SPDX-License-Identifier: MPL-2.0

// Package jobs runs United's scheduled maintenance: retention cleanup, orphan
// reconciliation, and state integrity scans. Each job is single-flight, so a
// slow run never overlaps the next cron tick.
package jobs

import (
	"context"
	"log/slog"
	"sync"

	"github.com/platformod/united/internal/telemetry"
)

// skippedEvent is the cleanup skip event the guard emits when it refuses a run.
const skippedEvent = "united.cleanup.skipped"

// Skip outcomes declared by the telemetry registry for skippedEvent.
const (
	outcomeOverlap  = "overlap"
	outcomeShutdown = "shutdown"
)

// Guard is a non-blocking single-flight lock for one scheduled job. The first
// Try caller holds the guard until it calls release; every concurrent caller is
// refused and reported as a telemetry skip.
type Guard struct {
	logger *slog.Logger
	job    string

	mu     sync.Mutex
	held   bool
	closed bool

	ctx    context.Context
	cancel context.CancelFunc
}

// NewGuard returns a guard for the named job whose context is cancelled by
// Shutdown. A nil context uses context.Background and a nil logger uses
// slog.Default. The job ID is reported as united.phase on every skip.
func NewGuard(ctx context.Context, logger *slog.Logger, job string) *Guard {
	if ctx == nil {
		ctx = context.Background()
	}

	if logger == nil {
		logger = slog.Default()
	}

	guardCtx, cancel := context.WithCancel(ctx)

	return &Guard{
		logger: logger,
		job:    job,
		ctx:    guardCtx,
		cancel: cancel,
	}
}

// Try attempts to take the guard without blocking. On success it returns a
// release func to call when the job finishes. The release func is idempotent.
// A concurrent caller, or any caller after Shutdown, gets (nil, false) and a
// telemetry skip record.
func (g *Guard) Try() (func(), bool) {
	g.mu.Lock()

	if g.closed {
		g.mu.Unlock()
		telemetry.Event(g.ctx, g.logger, skippedEvent, outcomeShutdown, slog.String("united.phase", g.job))

		return nil, false
	}

	if g.held {
		g.mu.Unlock()
		telemetry.Event(g.ctx, g.logger, skippedEvent, outcomeOverlap, slog.String("united.phase", g.job))

		return nil, false
	}

	g.held = true
	g.mu.Unlock()

	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()

		g.held = false
	}), true
}

// Shutdown stops new Try calls and cancels the guard context so an in-flight
// job can stop. It never waits for the job, the job observes Context(). A
// repeated call is safe.
func (g *Guard) Shutdown() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()

	g.cancel()
}

// Context returns the context a job should observe. Shutdown cancels it.
func (g *Guard) Context() context.Context {
	return g.ctx
}

// SPDX-License-Identifier: MIT
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skaphos/sting/ghclient"
	"github.com/skaphos/sting/internal/activity"
	"github.com/skaphos/sting/model"
)

// deadlineError is the context cause set when the server's soft per-call
// deadline expires. Providers only ever see context.DeadlineExceeded (that is
// what ctx.Err() reports), so the handlers read the cause to tell the server's
// own deadline apart from a client cancellation.
type deadlineError struct{ limit time.Duration }

func (e *deadlineError) Error() string {
	return fmt.Sprintf("server per-call deadline of %s reached", e.limit)
}

// progressInterval is how often a call that supplied a progress token hears
// from the server. A variable so tests do not wait for real intervals.
var progressInterval = 10 * time.Second

// begin derives the context evidence collection runs under and starts progress
// notifications. The returned end must be called once collection returns.
//
// The deadline context is a child of the request context, so a client
// cancellation still cancels collection immediately and is reported as a
// cancellation, not as a deadline stop.
//
// sting has no MCP task (asynchronous call) support, and go-sdk v1.8.0 offers
// none, so every client waits on the synchronous call. The soft deadline is
// what lets a long query come back with its partial evidence rather than be
// abandoned by the client's own tool timeout.
func (h *handler) begin(ctx context.Context, req *mcp.CallToolRequest) (context.Context, func()) {
	cctx, cancel := context.WithCancel(ctx)
	if h.deadline > 0 {
		cctx, cancel = context.WithTimeoutCause(ctx, h.deadline, &deadlineError{limit: h.deadline})
	}
	// The heartbeat runs under the collection context, so the deadline that
	// stops collection also cancels a progress notification still in flight.
	stop, _ := h.startProgress(cctx, req)
	return cctx, func() {
		cancel()
		stop()
	}
}

// deadlineHit reports whether err is the server's soft deadline ending ctx,
// rather than a client cancellation or a provider failure. Both must hold: a
// provider failure that the collector returns only after the deadline has also
// fired is still that failure, and must not be cleared or relabelled.
func deadlineHit(ctx context.Context, err error) bool {
	var de *deadlineError
	return errors.Is(err, context.DeadlineExceeded) && errors.As(context.Cause(ctx), &de)
}

// deadlineCause wraps err for the paths that have no result to attach a
// disclosure to, so the failure still names the deadline rather than reading
// as a bare "context deadline exceeded".
func deadlineCause(ctx context.Context, err error) error {
	if !deadlineHit(ctx, err) {
		return err
	}
	return fmt.Errorf("%w: %w", context.Cause(ctx), err)
}

// withoutTimeoutFailures drops the provider-error disclosures the PR
// collectors recorded only because the deadline cancelled their requests, so
// a deadline-bounded result does not also advise credential checks. Genuine
// provider failures and every other coverage note are kept.
func withoutTimeoutFailures(ds []model.PRDisclosure) []model.PRDisclosure {
	return slices.DeleteFunc(ds, ghclient.IsTimeoutProviderError)
}

// startProgress sends a heartbeat progress notification every progressInterval
// while a call runs, when the client asked for progress by supplying a token.
// Progress is elapsed seconds and, when a deadline is set, Total is the
// deadline: collection cost is not known in advance, so elapsed time against
// the deadline is the honest measure.
//
// It returns stop, which ends the heartbeat without waiting for it, and a
// channel closed once the heartbeat goroutine has exited. stop cancels the
// heartbeat's context, so a notification in flight is abandoned by any
// transport that honours its context and no new one starts. stop does not wait
// for that notification: a transport write that ignores its context (a stalled
// stdio pipe) must not hold back the partial result the deadline exists to
// return. The goroutine exits as soon as such a write returns.
func (h *handler) startProgress(ctx context.Context, req *mcp.CallToolRequest) (stop func(), exited <-chan struct{}) {
	closed := make(chan struct{})
	if req == nil || req.Session == nil || req.Params == nil {
		close(closed)
		return func() {}, closed
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		close(closed)
		return func() {}, closed
	}
	hctx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(closed)
		start := time.Now()
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-ticker.C:
				// A tick and a stop can be ready together; never start a
				// notification for a call that has already ended.
				if hctx.Err() != nil {
					return
				}
				elapsed := time.Since(start)
				p := &mcp.ProgressNotificationParams{
					ProgressToken: token,
					Progress:      elapsed.Seconds(),
					Message:       fmt.Sprintf("collecting evidence: %s elapsed", elapsed.Round(time.Second)),
				}
				if h.deadline > 0 {
					p.Total = h.deadline.Seconds()
					p.Message += fmt.Sprintf(" of a %s deadline", h.deadline)
				}
				// A failed notification must not fail the call it reports on.
				_ = notifyProgress(hctx, req, p)
			}
		}
	}()
	return cancel, closed
}

// notifyProgress sends one progress notification for req. A variable so tests
// can stand in a sink that blocks.
var notifyProgress = func(ctx context.Context, req *mcp.CallToolRequest, p *mcp.ProgressNotificationParams) error {
	return req.Session.NotifyProgress(ctx, p)
}

// deadlineDisclosure is the activity-style disclosure for a deadline stop.
func (h *handler) deadlineDisclosure() model.Disclosure {
	return activity.DeadlineBounded(h.deadline)
}

// deadlinePRDisclosure is the same disclosure in the PR workflows' shape.
func (h *handler) deadlinePRDisclosure() model.PRDisclosure {
	d := h.deadlineDisclosure()
	return model.PRDisclosure{Kind: d.Kind, Reason: d.Reason, NextAction: d.NextAction}
}

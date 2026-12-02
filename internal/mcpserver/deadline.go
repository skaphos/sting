// SPDX-License-Identifier: MIT
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
	stop := h.startProgress(ctx, req)
	return cctx, func() {
		stop()
		cancel()
	}
}

// deadlineHit reports whether the server's soft deadline, rather than the
// client or a provider failure, ended ctx.
func deadlineHit(ctx context.Context) bool {
	var de *deadlineError
	return errors.As(context.Cause(ctx), &de)
}

// deadlineCause wraps err for the paths that have no result to attach a
// disclosure to, so the failure still names the deadline rather than reading
// as a bare "context deadline exceeded".
func deadlineCause(ctx context.Context, err error) error {
	if err == nil || !deadlineHit(ctx) {
		return err
	}
	return fmt.Errorf("%w: %w", context.Cause(ctx), err)
}

// startProgress sends a heartbeat progress notification every progressInterval
// while a call runs, when the client asked for progress by supplying a token.
// Progress is elapsed seconds and, when a deadline is set, Total is the
// deadline: collection cost is not known in advance, so elapsed time against
// the deadline is the honest measure. It returns a function that stops the
// heartbeat and waits for it to exit.
func (h *handler) startProgress(ctx context.Context, req *mcp.CallToolRequest) func() {
	if req == nil || req.Session == nil || req.Params == nil {
		return func() {}
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		start := time.Now()
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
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
				_ = req.Session.NotifyProgress(ctx, p)
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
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

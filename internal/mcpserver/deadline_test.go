// SPDX-License-Identifier: MIT
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/commitclient"
	"github.com/skaphos/sting/model"
)

// partialCommits is what a collector has gathered when its context ends: one
// real commit, returned alongside the context error the way ghclient and
// gitlabclient return partial evidence on any mid-scan failure.
func partialCommits(ctx context.Context) (model.Result, error) {
	<-ctx.Done()
	return model.Result{
		SchemaVersion: model.SchemaVersion,
		Author:        "octocat",
		Count:         1,
		Commits:       []model.Commit{{SHA: "aaa111", Repo: "acme/widgets", Message: "first"}},
		Truncated:     true,
	}, ctx.Err()
}

func stubCommits(t *testing.T, fn func(context.Context) (model.Result, error)) {
	t.Helper()
	orig := collectCommits
	t.Cleanup(func() { collectCommits = orig })
	collectCommits = func(ctx context.Context, _ config.Config, _ model.Query, _ ...commitclient.Option) (model.Result, error) {
		return fn(ctx)
	}
}

func hasDisclosure(ds []model.Disclosure, kind string) bool {
	for _, d := range ds {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

func TestGetCommitsDeadlineReturnsPartialWithDisclosure(t *testing.T) {
	stubCommits(t, partialCommits)
	h := &handler{cfg: config.Default(), deadline: 20 * time.Millisecond}

	res, out, err := h.getCommits(context.Background(), nil, GetCommitsInput{Author: "octocat"})
	if err != nil {
		t.Fatalf("deadline stop surfaced as an error: %v", err)
	}
	if res.IsError {
		t.Errorf("deadline stop marked IsError; it is a bounded result, like a budget stop: %s", firstText(res))
	}
	if out.Count != 1 || out.Commits[0].SHA != "aaa111" || !out.Truncated {
		t.Fatalf("partial evidence lost: %+v", out)
	}
	if !hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Fatalf("no deadline-bounded disclosure in %+v", out.Disclosures)
	}
	if text := firstText(res); !strings.Contains(text, "per-call deadline of 20ms") || !strings.Contains(text, "aaa111") {
		t.Errorf("rendered text does not disclose the deadline alongside the evidence:\n%s", text)
	}
}

// gitlabCommit is one GitLab commit-list entry for the stalled-provider tests.
const gitlabCommit = `[{"id":"aaa111","message":"first","author_name":"Octo","author_email":"octo@example.com",
	"authored_date":"2026-07-20T10:00:00Z","web_url":"https://gitlab.example.com/acme/fast/-/commit/aaa111"}]`

// stalledGitLab serves acme/fast and never answers for anything else.
func stalledGitLab(t *testing.T) *handler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.EscapedPath(), "/projects/acme%2Ffast/") {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(gitlabCommit))
	}))
	t.Cleanup(srv.Close)
	cfg := config.Default()
	cfg.GitLabBaseURL = srv.URL + "/api/v4/"
	return &handler{cfg: cfg, deadline: 200 * time.Millisecond}
}

// TestGetCommitsGitLabDeadlineEndToEnd: net/http reports a stalled GitLab
// request with the context's cause rather than context.DeadlineExceeded, and
// that must still read as the server's soft deadline, with or without
// commits gathered before it.
func TestGetCommitsGitLabDeadlineEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		repos []string
		count int
	}{
		{[]string{"acme/fast", "acme/stalled"}, 1},
		{[]string{"acme/stalled"}, 0},
	} {
		h := stalledGitLab(t)
		res, out, err := h.getCommits(context.Background(), nil, GetCommitsInput{
			Provider: "gitlab", Author: "octocat", Scope: "repos", Repos: tc.repos,
			Since: "2026-07-18", Until: "2026-07-25",
		})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("repos=%v: deadline reported as failure: err=%v text=%s", tc.repos, err, firstText(res))
		}
		if out.Count != tc.count || !out.Truncated || !hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
			t.Fatalf("repos=%v: want %d commits, Truncated and the deadline disclosure: %+v", tc.repos, tc.count, out)
		}
	}
}

// TestGetRepoActivityDeadlineEndToEnd runs the real GitHub activity collector
// against a provider that never answers.
func TestGetRepoActivityDeadlineEndToEnd(t *testing.T) {
	h := stalledPRProvider(t)
	res, out, err := h.getRepoActivity(context.Background(), nil, GetRepoActivityInput{Repo: "acme/stalled"})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("deadline reported as failure: err=%v text=%s", err, firstText(res))
	}
	if !hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) || hasDisclosure(out.Disclosures, model.DisclosureCollectionFailed) {
		t.Fatalf("want only the deadline disclosure: %+v", out.Disclosures)
	}
}

// clientTimeout stands in for net/http's Client.Timeout error: it matches
// context.DeadlineExceeded but is the provider's own per-request timeout.
type clientTimeout struct{}

func (clientTimeout) Error() string        { return "Client.Timeout exceeded while awaiting headers" }
func (clientTimeout) Timeout() bool        { return true }
func (clientTimeout) Is(target error) bool { return target == context.DeadlineExceeded }

// TestDeadlineKeepsProviderTimeout: the providers' own HTTP timeout firing
// before the server deadline is a provider failure even when collection only
// returns after the deadline, so no handler may clear it as a deadline stop.
func TestDeadlineKeepsProviderTimeout(t *testing.T) {
	timeout := &url.Error{Op: "Get", URL: "https://api.example.com/x", Err: clientTimeout{}}
	oldA, oldP, oldI := collectActivity, collectPRs, collectPRInbox
	t.Cleanup(func() { collectActivity, collectPRs, collectPRInbox = oldA, oldP, oldI })
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		r, _ := partialCommits(ctx)
		return r, fmt.Errorf("list commits acme/widgets: %w", timeout)
	})
	collectActivity = func(ctx context.Context, _ config.Config, _ model.ActivityQuery, _ ...commitclient.Option) (model.ActivityResult, error) {
		<-ctx.Done()
		return model.ActivityResult{SchemaVersion: model.ActivitySchemaVersion, Repo: "acme/widgets"}, timeout
	}
	collectPRs = func(ctx context.Context, _ config.Config, _ model.PRQuery, _ ...commitclient.Option) (model.PRResult, error) {
		<-ctx.Done()
		return model.PRResult{SchemaVersion: model.PRSchemaVersion, PRs: []model.PRActivityEntry{}}, timeout
	}
	collectPRInbox = func(ctx context.Context, _ config.Config, _ model.PRInboxQuery, _ ...commitclient.Option) (model.PRInboxResult, error) {
		<-ctx.Done()
		return model.PRInboxResult{SchemaVersion: model.PRInboxSchemaVersion, PRs: []model.PRInboxEntry{}}, timeout
	}
	h := &handler{cfg: config.Default(), deadline: 10 * time.Millisecond}
	ctx := context.Background()

	if res, _, err := h.getCommits(ctx, nil, GetCommitsInput{Author: "octocat"}); err != nil || !res.IsError {
		t.Errorf("get_commits cleared a provider timeout: err=%v", err)
	}
	if res, _, err := h.getRepoActivity(ctx, nil, GetRepoActivityInput{Repo: "acme/widgets"}); err != nil || !res.IsError {
		t.Errorf("get_repo_activity cleared a provider timeout: err=%v", err)
	}
	if res, _, err := h.getPRs(ctx, nil, GetPRsInput{Author: "octocat"}); err != nil || !res.IsError {
		t.Errorf("get_prs cleared a provider timeout: err=%v", err)
	}
	if res, _, err := h.getPRInbox(ctx, nil, GetPRInboxInput{User: "octocat"}); err != nil || !res.IsError {
		t.Errorf("get_pr_inbox cleared a provider timeout: err=%v", err)
	}
}

func TestDeadlineHitAttribution(t *testing.T) {
	de := &deadlineError{limit: time.Millisecond}
	ctx, cancel := context.WithTimeoutCause(context.Background(), time.Millisecond, de)
	defer cancel()
	<-ctx.Done()
	timeout := &url.Error{Op: "Get", URL: "x", Err: clientTimeout{}}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"bare sentinel (go-github)", fmt.Errorf("list: %w", context.DeadlineExceeded), true},
		{"own cause (net/http)", &url.Error{Op: "Get", URL: "x", Err: de}, true},
		{"joined sentinel", errors.Join(errors.New("other"), context.DeadlineExceeded), true},
		{"provider client timeout", timeout, false},
		{"joined provider timeout", errors.Join(errors.New("other"), timeout), false},
		{"provider failure", errors.New("HTTP 500"), false},
	} {
		if got := deadlineHit(ctx, tc.err); got != tc.want {
			t.Errorf("%s: deadlineHit = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !errors.Is(de, context.DeadlineExceeded) {
		t.Error("deadlineError must unwrap to context.DeadlineExceeded")
	}
	if got := deadlineCause(ctx, &url.Error{Op: "Get", URL: "x", Err: de}).Error(); strings.Count(got, "per-call deadline") != 1 {
		t.Errorf("deadline named more than once: %q", got)
	}
	if deadlineHit(context.Background(), context.DeadlineExceeded) {
		t.Error("deadline reported without the server deadline firing")
	}
}

// TestGetCommitsDeadlineEndToEnd runs the real GitHub client against a provider
// whose second repository never answers: the first repository's commit must
// come back with the deadline disclosure instead of being lost to a timeout.
func TestGetCommitsDeadlineEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/repos/acme/stalled/") {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"sha":"aaa111","html_url":"https://example.com/c/aaa111","author":{"login":"octocat"},
			"commit":{"message":"first","author":{"name":"Octo","email":"octo@example.com","date":"2026-07-20T10:00:00Z"}}}]`))
	}))
	defer srv.Close()
	h := newTestHandler(t, srv)
	h.deadline = 200 * time.Millisecond

	res, out, err := h.getCommits(context.Background(), nil, GetCommitsInput{
		Author: "octocat", Scope: "repos", Repos: []string{"acme/fast", "acme/stalled"},
		Since: "2026-07-18", Until: "2026-07-25",
	})
	if err != nil || res.IsError {
		t.Fatalf("err=%v isError=%v text=%s", err, res != nil && res.IsError, firstText(res))
	}
	if out.Count != 1 || out.Commits[0].SHA != "aaa111" || !out.Truncated {
		t.Fatalf("partial evidence lost: %+v", out)
	}
	if !hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Fatalf("no deadline-bounded disclosure in %+v", out.Disclosures)
	}
}

func TestGetCommitsDeadlineWithoutResultNamesDeadline(t *testing.T) {
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		<-ctx.Done()
		return model.Result{}, ctx.Err()
	})
	h := &handler{cfg: config.Default(), deadline: 10 * time.Millisecond}

	_, _, err := h.getCommits(context.Background(), nil, GetCommitsInput{Author: "octocat"})
	if err == nil || !strings.Contains(err.Error(), "per-call deadline of 10ms") {
		t.Fatalf("err = %v, want it to name the server deadline rather than a bare timeout", err)
	}
}

func TestGetCommitsClientCancellationStillCancels(t *testing.T) {
	stubCommits(t, partialCommits)
	h := &handler{cfg: config.Default(), deadline: time.Hour}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	start := time.Now()
	res, out, err := h.getCommits(ctx, nil, GetCommitsInput{Author: "octocat"})
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("client cancellation did not stop collection promptly (%s)", elapsed)
	}
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if !res.IsError || !strings.Contains(firstText(res), "context canceled") {
		t.Errorf("cancellation should stay a reported failure, got IsError=%v text=%q", res.IsError, firstText(res))
	}
	if hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Error("a client cancellation was misreported as the server deadline")
	}
}

func TestGetCommitsNoDeadlineWhenDisabled(t *testing.T) {
	var sawDeadline atomic.Bool
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		_, ok := ctx.Deadline()
		sawDeadline.Store(ok)
		return model.Result{SchemaVersion: model.SchemaVersion, Author: "octocat"}, nil
	})
	h := &handler{cfg: config.Default()}
	if _, _, err := h.getCommits(context.Background(), nil, GetCommitsInput{Author: "octocat"}); err != nil {
		t.Fatal(err)
	}
	if sawDeadline.Load() {
		t.Error("deadline 0 must leave collection unbounded")
	}
}

func TestGetRepoActivityDeadlineReplacesCollectionFailed(t *testing.T) {
	prev := collectActivity
	t.Cleanup(func() { collectActivity = prev })
	collectActivity = func(ctx context.Context, _ config.Config, _ model.ActivityQuery, _ ...commitclient.Option) (model.ActivityResult, error) {
		<-ctx.Done()
		return model.ActivityResult{
			SchemaVersion: model.ActivitySchemaVersion,
			Repo:          "acme/widgets",
			Commits:       []model.ActivityCommit{{SHA: "aaa111"}},
			Count:         1,
			Disclosures: []model.Disclosure{{
				Kind: model.DisclosureCollectionFailed, Reason: ctx.Err().Error(),
			}},
		}, ctx.Err()
	}
	h := &handler{cfg: config.Default(), deadline: 10 * time.Millisecond}

	res, out, err := h.getRepoActivity(context.Background(), nil, GetRepoActivityInput{Repo: "acme/widgets"})
	if err != nil || res.IsError {
		t.Fatalf("deadline stop reported as failure: err=%v text=%s", err, firstText(res))
	}
	if out.Count != 1 {
		t.Fatalf("partial evidence lost: %+v", out)
	}
	if hasDisclosure(out.Disclosures, model.DisclosureCollectionFailed) {
		t.Error("the bare context error survived beside the deadline disclosure")
	}
	if !hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Fatalf("no deadline-bounded disclosure in %+v", out.Disclosures)
	}
}

func TestPRToolsDeadlineReturnPartialWithDisclosure(t *testing.T) {
	oldPRs, oldInbox := collectPRs, collectPRInbox
	t.Cleanup(func() { collectPRs, collectPRInbox = oldPRs, oldInbox })
	collectPRs = func(ctx context.Context, _ config.Config, _ model.PRQuery, _ ...commitclient.Option) (model.PRResult, error) {
		<-ctx.Done()
		return model.PRResult{SchemaVersion: model.PRSchemaVersion, PRs: []model.PRActivityEntry{}}, ctx.Err()
	}
	collectPRInbox = func(ctx context.Context, _ config.Config, _ model.PRInboxQuery, _ ...commitclient.Option) (model.PRInboxResult, error) {
		<-ctx.Done()
		return model.PRInboxResult{SchemaVersion: model.PRInboxSchemaVersion, PRs: []model.PRInboxEntry{}}, ctx.Err()
	}
	h := &handler{cfg: config.Default(), deadline: 10 * time.Millisecond}

	res, out, err := h.getPRs(context.Background(), nil, GetPRsInput{Author: "octocat"})
	if err != nil || res.IsError || !out.Truncated || !hasPRDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Fatalf("get_prs deadline: err=%v isError=%v out=%+v", err, res != nil && res.IsError, out)
	}
	ires, iout, err := h.getPRInbox(context.Background(), nil, GetPRInboxInput{User: "octocat"})
	if err != nil || ires.IsError || !iout.Truncated || !hasPRDisclosure(iout.Disclosures, model.DisclosureDeadlineBounded) {
		t.Fatalf("get_pr_inbox deadline: err=%v isError=%v out=%+v", err, ires != nil && ires.IsError, iout)
	}
}

func hasPRDisclosure(ds []model.PRDisclosure, kind string) bool {
	for _, d := range ds {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

func TestNewReadsToolTimeout(t *testing.T) {
	cfg := config.Default()
	cfg.MCPToolTimeout = "soon"
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "mcp_tool_timeout") {
		t.Fatalf("New accepted an invalid mcp_tool_timeout: %v", err)
	}
	cfg.MCPToolTimeout = "0"
	if _, err := New(cfg); err != nil {
		t.Fatalf("New rejected a disabled deadline: %v", err)
	}
}

// blockingProgress replaces the progress sink with one that blocks every
// notification until release is closed, ignoring its context the way a write
// to a stalled stdio pipe does. entered is closed by the first notification.
func blockingProgress(t *testing.T) (entered, release chan struct{}) {
	t.Helper()
	origInterval, origNotify := progressInterval, notifyProgress
	t.Cleanup(func() { progressInterval, notifyProgress = origInterval, origNotify })
	progressInterval = time.Millisecond
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	notifyProgress = func(context.Context, *mcp.CallToolRequest, *mcp.ProgressNotificationParams) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	}
	return entered, release
}

func progressCall(token string) *mcp.CallToolRequest {
	params := &mcp.CallToolParamsRaw{Name: "get_commits"}
	params.SetProgressToken(token)
	return &mcp.CallToolRequest{Session: &mcp.ServerSession{}, Params: params}
}

// TestGetCommitsDeadlineNotHeldByBlockedProgress: once the deadline expires the
// partial result must come back promptly even while a progress notification
// is stuck, rather than wait for the client to give up and cancel.
func TestGetCommitsDeadlineNotHeldByBlockedProgress(t *testing.T) {
	entered, release := blockingProgress(t)
	defer close(release)
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		// Make sure the heartbeat is blocked before the deadline fires.
		<-entered
		return partialCommits(ctx)
	})
	h := &handler{cfg: config.Default(), deadline: 30 * time.Millisecond}

	type ret struct {
		res *mcp.CallToolResult
		out model.Result
		err error
	}
	got := make(chan ret, 1)
	go func() {
		res, out, err := h.getCommits(context.Background(), progressCall("tok"), GetCommitsInput{Author: "octocat"})
		got <- ret{res, out, err}
	}()
	var r ret
	select {
	case r = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("a blocked progress notification held back the deadline-bounded result")
	}
	if r.err != nil || r.res.IsError {
		t.Fatalf("err=%v text=%s", r.err, firstText(r.res))
	}
	if r.out.Count != 1 || !hasDisclosure(r.out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Fatalf("partial evidence or deadline disclosure lost: %+v", r.out)
	}
}

// TestHeartbeatExitsOnceBlockedNotificationReturns: stopping the heartbeat does
// not wait on a stuck notification, but the goroutine must not outlive it.
func TestHeartbeatExitsOnceBlockedNotificationReturns(t *testing.T) {
	entered, release := blockingProgress(t)
	h := &handler{}
	stop, exited := h.startProgress(context.Background(), progressCall("tok"))
	<-entered

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop waited on a blocked progress notification")
	}
	select {
	case <-exited:
		t.Fatal("heartbeat exited while its notification was still blocked")
	default:
	}
	close(release)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat goroutine leaked after its notification returned")
	}
}

// TestHeartbeatCancelsNotificationAtDeadline: a transport that honours its
// context sees the in-flight notification cancelled when collection ends.
func TestHeartbeatCancelsNotificationAtDeadline(t *testing.T) {
	origInterval, origNotify := progressInterval, notifyProgress
	t.Cleanup(func() { progressInterval, notifyProgress = origInterval, origNotify })
	progressInterval = time.Millisecond
	entered := make(chan struct{})
	var once sync.Once
	notifyProgress = func(ctx context.Context, _ *mcp.CallToolRequest, _ *mcp.ProgressNotificationParams) error {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return ctx.Err()
	}
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		<-entered
		return partialCommits(ctx)
	})
	h := &handler{cfg: config.Default(), deadline: 30 * time.Millisecond}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, out, err := h.getCommits(context.Background(), progressCall("tok"), GetCommitsInput{Author: "octocat"})
		if err != nil || !hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
			t.Errorf("err=%v out=%+v", err, out)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the deadline did not cancel the in-flight progress notification")
	}
}

func TestStartProgressWithoutTokenIsInert(t *testing.T) {
	h := &handler{}
	for _, req := range []*mcp.CallToolRequest{
		nil,
		{Session: &mcp.ServerSession{}, Params: &mcp.CallToolParamsRaw{Name: "get_commits"}},
	} {
		stop, exited := h.startProgress(context.Background(), req)
		stop()
		select {
		case <-exited:
		default:
			t.Errorf("no heartbeat should start for %+v", req)
		}
	}
}

// TestProgressNotificationsOverTheProtocol drives a real client/server pair:
// a call that supplies a progress token hears heartbeats while it runs, with
// the deadline as the total, and a call without one hears nothing.
func TestProgressNotificationsOverTheProtocol(t *testing.T) {
	origInterval := progressInterval
	progressInterval = 5 * time.Millisecond
	t.Cleanup(func() { progressInterval = origInterval })
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		select {
		case <-ctx.Done():
		case <-time.After(60 * time.Millisecond):
		}
		return model.Result{SchemaVersion: model.SchemaVersion, Author: "octocat"}, nil
	})

	cfg := config.Default()
	cfg.MCPToolTimeout = "1m"
	server, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var (
		count atomic.Int32
		total atomic.Value
	)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			if req.Params.ProgressToken == "tok" {
				count.Add(1)
				total.Store(req.Params.Total)
			}
		},
	})
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	params := &mcp.CallToolParams{Name: "get_commits", Arguments: map[string]any{"author": "octocat"}}
	params.SetProgressToken("tok")
	if _, err := cs.CallTool(ctx, params); err != nil {
		t.Fatal(err)
	}
	// Notifications are delivered asynchronously; give stragglers a moment.
	deadline := time.Now().Add(2 * time.Second)
	for count.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if count.Load() == 0 {
		t.Fatal("no progress notifications for a call that supplied a progress token")
	}
	if got, _ := total.Load().(float64); got != 60 {
		t.Errorf("progress total = %v, want the 60s deadline", got)
	}

	before := count.Load()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_commits", Arguments: map[string]any{"author": "octocat"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if count.Load() != before {
		t.Error("progress sent for a call without a progress token")
	}
}

// TestDeadlineKeepsEarlierProviderFailure: a provider failure that the
// collector returns only after the deadline has also fired is still that
// failure, not a deadline stop. All four handlers must report it as an error
// rather than erase it behind a deadline-bounded disclosure.
func TestDeadlineKeepsEarlierProviderFailure(t *testing.T) {
	provider := errors.New("provider HTTP 500")
	oldA, oldP, oldI := collectActivity, collectPRs, collectPRInbox
	t.Cleanup(func() { collectActivity, collectPRs, collectPRInbox = oldA, oldP, oldI })
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		r, _ := partialCommits(ctx)
		return r, provider
	})
	collectActivity = func(ctx context.Context, _ config.Config, _ model.ActivityQuery, _ ...commitclient.Option) (model.ActivityResult, error) {
		<-ctx.Done()
		return model.ActivityResult{
			SchemaVersion: model.ActivitySchemaVersion, Repo: "acme/widgets",
			Disclosures: []model.Disclosure{{Kind: model.DisclosureCollectionFailed, Reason: provider.Error()}},
		}, provider
	}
	collectPRs = func(ctx context.Context, _ config.Config, _ model.PRQuery, _ ...commitclient.Option) (model.PRResult, error) {
		<-ctx.Done()
		return model.PRResult{SchemaVersion: model.PRSchemaVersion, PRs: []model.PRActivityEntry{}}, provider
	}
	collectPRInbox = func(ctx context.Context, _ config.Config, _ model.PRInboxQuery, _ ...commitclient.Option) (model.PRInboxResult, error) {
		<-ctx.Done()
		return model.PRInboxResult{SchemaVersion: model.PRInboxSchemaVersion, PRs: []model.PRInboxEntry{}}, provider
	}
	h := &handler{cfg: config.Default(), deadline: 10 * time.Millisecond}
	ctx := context.Background()

	res, out, err := h.getCommits(ctx, nil, GetCommitsInput{Author: "octocat"})
	if err != nil || !res.IsError || !strings.Contains(firstText(res), "provider HTTP 500") || hasDisclosure(out.Disclosures, model.DisclosureDeadlineBounded) {
		t.Errorf("get_commits erased the provider failure: err=%v text=%s", err, firstText(res))
	}
	ares, aout, err := h.getRepoActivity(ctx, nil, GetRepoActivityInput{Repo: "acme/widgets"})
	if err != nil || !ares.IsError || !hasDisclosure(aout.Disclosures, model.DisclosureCollectionFailed) || hasDisclosure(aout.Disclosures, model.DisclosureDeadlineBounded) {
		t.Errorf("get_repo_activity erased the provider failure: err=%v out=%+v", err, aout.Disclosures)
	}
	pres, pout, err := h.getPRs(ctx, nil, GetPRsInput{Author: "octocat"})
	if err != nil || !pres.IsError || hasPRDisclosure(pout.Disclosures, model.DisclosureDeadlineBounded) {
		t.Errorf("get_prs erased the provider failure: err=%v out=%+v", err, pout.Disclosures)
	}
	ires, iout, err := h.getPRInbox(ctx, nil, GetPRInboxInput{User: "octocat"})
	if err != nil || !ires.IsError || hasPRDisclosure(iout.Disclosures, model.DisclosureDeadlineBounded) {
		t.Errorf("get_pr_inbox erased the provider failure: err=%v out=%+v", err, iout.Disclosures)
	}

	// With no result to attach a disclosure to, the error must not be
	// relabelled as the server deadline either.
	stubCommits(t, func(ctx context.Context) (model.Result, error) {
		<-ctx.Done()
		return model.Result{}, provider
	})
	if _, _, err := h.getCommits(ctx, nil, GetCommitsInput{Author: "octocat"}); err == nil || strings.Contains(err.Error(), "per-call deadline") {
		t.Errorf("provider failure relabelled as the deadline: %v", err)
	}
}

// stalledPRProvider never answers, so the real PR collectors stop only when
// the server deadline cancels their requests.
func stalledPRProvider(t *testing.T) *handler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	h := newTestHandler(t, srv)
	h.cfg.Token = "fixture"
	h.deadline = 100 * time.Millisecond
	return h
}

// assertDeadlineOnly checks a deadline-bounded PR result carries no
// provider-error disclosure (or its credential advice) generated by the
// deadline's own timeouts.
func assertDeadlineOnly(t *testing.T, tool string, res *mcp.CallToolResult, ds []model.PRDisclosure, err error) {
	t.Helper()
	if err != nil || res == nil || res.IsError {
		t.Fatalf("%s: deadline stop reported as failure: err=%v text=%s", tool, err, firstText(res))
	}
	if !hasPRDisclosure(ds, model.DisclosureDeadlineBounded) {
		t.Fatalf("%s: no deadline-bounded disclosure in %+v", tool, ds)
	}
	if !hasPRDisclosure(ds, "visibility") {
		t.Errorf("%s: an unrelated coverage note was dropped: %+v", tool, ds)
	}
	if hasPRDisclosure(ds, "provider-error") {
		t.Errorf("%s: the deadline's timeout survived as provider-error: %+v", tool, ds)
	}
	if text := firstText(res); strings.Contains(text, "Check target access") {
		t.Errorf("%s: deadline-bounded result recommends credential checks:\n%s", tool, text)
	}
}

func TestGetPRsDeadlineDropsTimeoutProviderError(t *testing.T) {
	h := stalledPRProvider(t)
	res, out, err := h.getPRs(context.Background(), nil, GetPRsInput{Scope: "repos", Repos: []string{"acme/stalled"}, Since: "2026-08-24", Until: "2026-08-25"})
	assertDeadlineOnly(t, "get_prs", res, out.Disclosures, err)
}

func TestGetPRsOrgDeadlineDropsTimeoutProviderError(t *testing.T) {
	h := stalledPRProvider(t)
	res, out, err := h.getPRs(context.Background(), nil, GetPRsInput{Scope: "org", Org: "acme", Since: "2026-08-24", Until: "2026-08-25"})
	assertDeadlineOnly(t, "get_prs org", res, out.Disclosures, err)
}

func TestGetPRInboxDeadlineDropsTimeoutProviderError(t *testing.T) {
	h := stalledPRProvider(t)
	res, out, err := h.getPRInbox(context.Background(), nil, GetPRInboxInput{User: "octocat"})
	assertDeadlineOnly(t, "get_pr_inbox", res, out.Disclosures, err)
}

// SPDX-License-Identifier: MIT
// Package gitlabclient retrieves commits from GitLab and normalizes them into
// the shared model types used by sting.
package gitlabclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/skaphos/sting/internal/activity"
	"github.com/skaphos/sting/internal/apibudget"
	"github.com/skaphos/sting/internal/baseurl"
	"github.com/skaphos/sting/internal/httpcap"
	"github.com/skaphos/sting/internal/patch"
	"github.com/skaphos/sting/model"
	"golang.org/x/sync/errgroup"
)

const defaultBaseURL = "https://gitlab.com/api/v4/"

// httpTimeout bounds each HTTP request so a hung connection cannot stall a scan.
// It is per-request (each page), not for the whole Collect, which the caller
// bounds via context.
const httpTimeout = 30 * time.Second

// maxPages bounds every pagination loop so a server that always advertises
// another page cannot spin forever with unbounded memory. It is far above any
// realistic page count for a single query.
const maxPages = 10000

// maxResponseBytes caps every response body the client reads (see httpcap).
// Responses are decoded whole before max_diff_bytes trims patch text, so the
// per-commit cap cannot bound memory on its own. It is a variable only so
// tests can exercise the cap without serving tens of megabytes.
var maxResponseBytes = httpcap.MaxResponseBytes

// defaultConcurrency bounds how many per-commit diff requests run at once when a
// query asks for files or diffs. GitLab returns stats inline with the commit
// list (with_stats), but each commit's diff needs its own request, so a large
// author history otherwise costs one serial round-trip per commit; bounding the
// fan-out speeds that up without hammering the instance.
const defaultConcurrency = 8

// Client retrieves commits from GitLab for an author over a time window.
type Client struct {
	http        *http.Client
	baseURL     string
	token       string
	perPage     int
	concurrency int

	budget        *apibudget.Transport
	budgetCeiling int
	budgetEnabled bool
}

// New builds a Client. token may be empty for public data. baseURL, when set,
// targets a GitLab API v4 root (e.g. "https://gitlab.example.com/api/v4/").
// perPage is clamped to the API's 1-100 range. WithRequestBudget can install a
// fixed client ceiling; without it, Collect meters against Query.MaxRequests.
func New(token, baseURL string, perPage int, opts ...Option) (*Client, error) {
	c := &Client{concurrency: defaultConcurrency}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultBaseURL
	}
	// The token rides on every request, so refuse cleartext http to anything
	// but a loopback host (see internal/baseurl).
	if err := baseurl.Check("gitlab_base_url", baseURL); err != nil {
		return nil, fmt.Errorf("configure gitlab URL: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("configure gitlab URL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("configure gitlab URL: missing scheme or host")
	}
	base := u.String()
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	if perPage < 1 {
		perPage = 100
	}
	if perPage > 100 {
		perPage = 100
	}
	// The body cap sits innermost so it applies to every response, metered or
	// not. An oversized body fails the decode with an *httpcap.TooLargeError.
	capped := httpcap.NewTransport(http.DefaultTransport, maxResponseBytes)
	httpClient := &http.Client{Timeout: httpTimeout, Transport: capped, CheckRedirect: checkRedirect}
	if c.budgetEnabled {
		c.budget = apibudget.NewTransport(capped, c.budgetCeiling)
		httpClient.Transport = c.budget
	}
	c.http = httpClient
	c.baseURL = base
	c.token = token
	c.perPage = perPage
	return c, nil
}

// checkRedirect applies the base-URL rule to every redirect hop. net/http
// forwards the Authorization header to a redirect on the same hostname whatever
// its scheme, so without this an https base URL redirecting to http on the same
// host would send the token in cleartext. A hop must pass baseurl.Check and may
// not leave https once the request started on it. The standard ten-redirect cap
// is kept. Errors never echo the redirect URL, which may carry userinfo.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %s", req.URL.Scheme)
	}
	if err := baseurl.Check("redirect target", req.URL.String()); err != nil {
		return fmt.Errorf("refusing redirect: %w", err)
	}
	// net/http also keeps the Authorization header on a redirect to another
	// port of the same hostname or to a subdomain of it, so only same-host,
	// same-port redirects (a path change, a trailing slash) are followed.
	if len(via) > 0 && hostPort(req.URL) != hostPort(via[0].URL) {
		return errors.New("refusing redirect to a different host or port")
	}
	return nil
}

// hostPort returns u's lowercased hostname and its port, defaulting the port
// from the scheme so "https://h" and "https://h:443" compare equal.
func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// stripURLErrorUserinfo removes userinfo from the URL a *url.Error carries.
// net/http masks only the password of a request URL, and when CheckRedirect
// refuses a hop it reports the raw Location header instead, so a refused
// redirect would otherwise echo whatever credentials the server put there.
// When the Location header cannot be parsed at all, net/http quotes it in the
// nested error text (not as a wrapped error), so that error is replaced with a
// fixed message.
func stripURLErrorUserinfo(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	if ue.Err != nil && strings.HasPrefix(ue.Err.Error(), "failed to parse Location header") {
		ue.Err = errors.New("failed to parse Location header of a redirect")
	}
	if u, perr := url.Parse(ue.URL); perr == nil {
		u.User = nil
		ue.URL = u.String()
	} else {
		ue.URL = "(unparseable URL)"
	}
	return err
}

// Cost reports requests consumed when the client was constructed with
// WithRequestBudget. Query results always carry their per-call cost, including
// the compatibility path for three-argument New calls.
func (c *Client) Cost() model.CostReport {
	if c.budget == nil {
		return model.CostReport{}
	}
	return c.budget.Report()
}

// Collect runs a query using its scope and returns the normalized result.
func (c *Client) Collect(ctx context.Context, q model.Query) (model.Result, error) {
	// Three-argument New calls predate request-budget options. Honor the Query
	// contract for those public callers by creating a per-query metered clone;
	// application callers already install the same ceiling in commitclient.New.
	if c.budget == nil {
		metered, err := New(c.token, c.baseURL, c.perPage, WithRequestBudget(q.MaxRequests))
		if err != nil {
			return model.Result{}, err
		}
		metered.concurrency = c.concurrency
		return metered.Collect(ctx, q)
	}

	until := q.Until
	if until.IsZero() {
		until = time.Now()
	}
	q.Until = until

	// Fetch one commit past the cap so truncation can be distinguished from an
	// exact fit: more than MaxCommits means evidence was dropped (Truncated);
	// exactly MaxCommits means nothing was dropped and Truncated must stay false.
	eq := q
	if eq.MaxCommits > 0 {
		eq.MaxCommits = q.MaxCommits + 1
	}

	var (
		commits []model.Commit
		skipped []model.SkippedRepo
		err     error
	)
	switch q.Scope {
	case model.ScopeRepos:
		commits, err = c.listRepos(ctx, eq)
	case model.ScopeOrg:
		commits, skipped, err = c.listGroup(ctx, eq)
	case model.ScopeSearch:
		return model.Result{}, fmt.Errorf("provider %q does not support scope %q (use repos or org)", model.ProviderGitLab, q.Scope)
	default:
		return model.Result{}, fmt.Errorf("unsupported scope %q", q.Scope)
	}
	truncated := false
	if q.MaxCommits > 0 && len(commits) > q.MaxCommits {
		commits = commits[:q.MaxCommits]
		truncated = true
	}

	result := func() model.Result {
		return model.Result{
			SchemaVersion: model.SchemaVersion,
			GeneratedAt:   time.Now(),
			Provider:      model.ProviderGitLab,
			Author:        q.Author,
			Scope:         q.Scope,
			Since:         q.Since,
			Until:         q.Until,
			Count:         len(commits),
			Commits:       commits,
			Truncated:     truncated,
			Cost:          c.Cost(),
			Skipped:       skipped,
		}
	}

	if err != nil {
		truncated = true
		res := result()
		if errors.Is(err, apibudget.ErrBudgetExceeded) {
			res.Disclosures = append(res.Disclosures,
				activity.BudgetBounded(res.Cost.Consumed, res.Cost.Ceiling))
			return res, nil
		}
		return res, err
	}

	// Stats already arrived inline with the commit list (with_stats); only files
	// and diffs need a per-commit request. Fetch those concurrently, and only for
	// the commits that survive the cap (so the truncation-probe commit is skipped).
	if q.IncludeFiles || q.IncludeDiffs {
		if err := c.enrichDiffs(ctx, commits, q); err != nil {
			truncated = true
			res := result()
			if errors.Is(err, apibudget.ErrBudgetExceeded) {
				res.Disclosures = append(res.Disclosures,
					activity.BudgetBounded(res.Cost.Consumed, res.Cost.Ceiling))
				return res, nil
			}
			return res, err
		}
	}

	return result(), nil
}

func (c *Client) listRepos(ctx context.Context, q model.Query) ([]model.Commit, error) {
	if len(q.Repos) == 0 {
		return nil, fmt.Errorf("scope %q requires at least one repo", model.ScopeRepos)
	}
	var out []model.Commit
	for _, target := range q.Repos {
		project := strings.TrimSpace(target)
		if project == "" {
			return out, fmt.Errorf("invalid repo %q", target)
		}
		projectQuery := remainingQuery(q, len(out))
		if projectQuery.MaxCommits == 0 && q.MaxCommits > 0 {
			return out, nil
		}
		commits, err := c.listProjectCommits(ctx, project, project, projectQuery)
		out = append(out, commits...)
		if err != nil {
			return out, err
		}
		if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
			break
		}
	}
	return out, nil
}

// listGroup enumerates a group's projects (including subgroups) and lists
// commits in each. As with the GitHub org scope, a per-project commit-list
// failure (e.g. an empty repo, or one the token cannot read) is recorded in the
// returned skip list and the scan continues; global failures still abort. See
// skipProjectReason.
func (c *Client) listGroup(ctx context.Context, q model.Query) ([]model.Commit, []model.SkippedRepo, error) {
	if strings.TrimSpace(q.Org) == "" {
		return nil, nil, fmt.Errorf("scope %q requires an org", model.ScopeOrg)
	}
	var (
		out     []model.Commit
		skipped []model.SkippedRepo
	)
	values := url.Values{}
	values.Set("include_subgroups", "true")
	values.Set("simple", "true")
	values.Set("per_page", strconv.Itoa(c.perPage))

	endpoint := "groups/" + url.PathEscape(strings.TrimSpace(q.Org)) + "/projects"
	for page := 1; ; page++ {
		if page > maxPages {
			return out, skipped, fmt.Errorf("list group projects %s: exceeded max pages (%d)", q.Org, maxPages)
		}
		values.Set("page", strconv.Itoa(page))
		var projects []gitlabProject
		next, err := c.get(ctx, "list group projects "+q.Org, endpoint, values, &projects)
		if err != nil {
			return out, skipped, err
		}
		for _, project := range projects {
			target := strconv.FormatInt(project.ID, 10)
			label := project.PathWithNamespace
			if label == "" {
				label = target
			}
			projectQuery := remainingQuery(q, len(out))
			if projectQuery.MaxCommits == 0 && q.MaxCommits > 0 {
				return out, skipped, nil
			}
			commits, err := c.listProjectCommits(ctx, target, label, projectQuery)
			out = append(out, commits...)
			if err != nil {
				if reason, skip := skipProjectReason(err); skip {
					skipped = append(skipped, model.SkippedRepo{Repo: label, Reason: reason})
					continue
				}
				return out, skipped, err
			}
			if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
				return out, skipped, nil
			}
		}
		if next == "" {
			break
		}
	}
	return out, skipped, nil
}

func (c *Client) listProjectCommits(ctx context.Context, project, repoLabel string, q model.Query) ([]model.Commit, error) {
	values := url.Values{}
	// Per-provider semantics: GitLab's commits API filters and reports the
	// committed date via since/until and records author_name/author_email as the
	// identity, whereas the GitHub paths filter and record the author date and
	// login. Both are normalized into model.Commit.Date, so a window may include
	// slightly different commits across providers when author and committer dates
	// differ (e.g. rebased or cherry-picked commits).
	values.Set("author", q.Author)
	values.Set("since", q.Since.UTC().Format(time.RFC3339))
	values.Set("until", q.Until.UTC().Format(time.RFC3339))
	values.Set("per_page", strconv.Itoa(c.resultPageSize(q.MaxCommits)))
	if q.IncludeStats {
		values.Set("with_stats", "true")
	}

	endpoint := "projects/" + url.PathEscape(project) + "/repository/commits"
	var out []model.Commit
	for page := 1; ; page++ {
		if page > maxPages {
			return out, fmt.Errorf("list commits %s: exceeded max pages (%d)", repoLabel, maxPages)
		}
		values.Set("page", strconv.Itoa(page))
		var commits []gitlabCommit
		next, err := c.get(ctx, "list commits "+repoLabel, endpoint, values, &commits)
		if err != nil {
			return out, err
		}
		for _, gc := range commits {
			out = append(out, fromCommit(repoLabel, gc))
			if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
				return out, nil
			}
		}
		if next == "" {
			break
		}
	}
	return out, nil
}

func (c *Client) get(ctx context.Context, op, endpoint string, values url.Values, dest any) (string, error) {
	u := c.baseURL + endpoint
	if len(values) > 0 {
		u += "?" + values.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("%s: build request: %w", op, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sting")
	if c.token != "" {
		// GitLab accepts OAuth access tokens and personal/project/group access
		// tokens through the standard bearer scheme, so token resolution does not
		// need to leak credential type into this provider client.
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: %w", op, stripURLErrorUserinfo(err))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return "", &statusError{
			op:         op,
			status:     resp.StatusCode,
			msg:        msg,
			retryAfter: resp.Header.Get("Retry-After"),
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(dest); err != nil {
		return "", fmt.Errorf("%s: decode response: %w", op, err)
	}
	return resp.Header.Get("X-Next-Page"), nil
}

func (c *Client) resultPageSize(maxCommits int) int {
	if maxCommits > 0 && maxCommits < c.perPage {
		return maxCommits
	}
	return c.perPage
}

func remainingQuery(q model.Query, have int) model.Query {
	if q.MaxCommits <= 0 {
		return q
	}
	remaining := q.MaxCommits - have
	if remaining < 0 {
		remaining = 0
	}
	q.MaxCommits = remaining
	return q
}

// statusError is a non-2xx GitLab API response. Keeping the status code typed
// (rather than only in the message string) lets an org scan classify per-project
// failures and skip past them. Its message is unchanged from the prior inline
// fmt.Errorf form, so callers that match on the text still work.
type statusError struct {
	op         string
	status     int
	msg        string
	retryAfter string // Retry-After header, set on throttled responses
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: gitlab api status %d: %s", e.op, e.status, e.msg)
}

// skipProjectReason mirrors ghclient.skipRepoReason for GitLab: it reports
// whether a per-project commit-list failure is specific to one project and so
// can be skipped without aborting a whole group scan. The group's project list
// already succeeded, so a failure now is a per-project condition — not found or
// not visible to the token (404), access denied (403), or an empty repository
// (409). Rate limits (429), server errors (5xx), and other faults are global,
// so they return false and the caller aborts.
func skipProjectReason(err error) (string, bool) {
	var se *statusError
	if !errors.As(err, &se) {
		return "", false
	}
	// A throttled response carries a Retry-After header. GitLab normally signals
	// rate limits with 429 (already fatal here), but mirror the GitHub client's
	// care: if a skippable status ever arrives with Retry-After set, treat it as a
	// global rate limit and abort rather than silently dropping the project.
	if se.retryAfter != "" {
		return "", false
	}
	switch se.status {
	case http.StatusNotFound: // 404: gone or not visible to the token
		return "not found", true
	case http.StatusForbidden: // 403: access denied to this project
		return "access forbidden", true
	case http.StatusConflict: // 409: empty repository
		return "empty repository", true
	}
	return "", false
}

type gitlabProject struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
}

type gitlabCommit struct {
	ID           string       `json:"id"`
	Title        string       `json:"title"`
	Message      string       `json:"message"`
	AuthorName   string       `json:"author_name"`
	AuthorEmail  string       `json:"author_email"`
	AuthoredDate string       `json:"authored_date"`
	WebURL       string       `json:"web_url"`
	Stats        *commitStats `json:"stats"`
}

type commitStats struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
	Total     int `json:"total"`
}

type gitlabDiff struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	Diff        string `json:"diff"`
	NewFile     bool   `json:"new_file"`
	RenamedFile bool   `json:"renamed_file"`
	DeletedFile bool   `json:"deleted_file"`
	TooLarge    bool   `json:"too_large"`
	Collapsed   bool   `json:"collapsed"`
}

func fromCommit(repo string, gc gitlabCommit) model.Commit {
	message := gc.Message
	if message == "" {
		message = gc.Title
	}
	cm := model.Commit{
		SHA:        gc.ID,
		Repo:       repo,
		AuthorName: gc.AuthorName,
		Email:      gc.AuthorEmail,
		Message:    message,
		URL:        gc.WebURL,
	}
	if t, err := time.Parse(time.RFC3339Nano, gc.AuthoredDate); err == nil {
		cm.Date = t
	}
	if gc.Stats != nil {
		cm.Additions = gc.Stats.Additions
		cm.Deletions = gc.Stats.Deletions
		cm.Changes = gc.Stats.Total
		if cm.Changes == 0 {
			cm.Changes = cm.Additions + cm.Deletions
		}
	}
	return cm
}

// enrichDiffs fills each commit's files/diffs concurrently, bounded by
// c.concurrency. GitLab accepts a URL-encoded "namespace/path" as a project
// identifier, so cm.Repo (the path recorded during listing, for both repos and
// group scope) addresses the diff endpoint. Each worker writes only its own
// element, so order is preserved; the first failure cancels the rest and aborts.
func (c *Client) enrichDiffs(ctx context.Context, commits []model.Commit, q model.Query) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(c.concurrency)
	for i := range commits {
		cm := &commits[i]
		g.Go(func() error {
			return c.fillDiffDetails(ctx, cm.Repo, cm.Repo, cm, q)
		})
	}
	return g.Wait()
}

func (c *Client) fillDiffDetails(ctx context.Context, project, repoLabel string, cm *model.Commit, q model.Query) error {
	endpoint := "projects/" + url.PathEscape(project) + "/repository/commits/" + url.PathEscape(cm.SHA) + "/diff"
	values := url.Values{}
	values.Set("per_page", strconv.Itoa(c.perPage))

	var out []model.File
	// Publish each successfully decoded page even if a later page fails. The
	// commit metadata and earlier file details remain valid partial evidence.
	defer func() {
		cm.Files = out
		if cm.Additions == 0 && cm.Deletions == 0 {
			for _, f := range out {
				cm.Additions += f.Additions
				cm.Deletions += f.Deletions
			}
			cm.Changes = cm.Additions + cm.Deletions
		}
	}()
	budget := q.MaxDiffBytes
	if budget <= 0 {
		budget = model.DefaultMaxDiffBytes
	}
	for page := 1; ; page++ {
		if page > maxPages {
			return fmt.Errorf("get commit diff %s@%s: exceeded max pages (%d)", repoLabel, cm.SHA, maxPages)
		}
		values.Set("page", strconv.Itoa(page))
		var diffs []gitlabDiff
		next, err := c.get(ctx, "get commit diff "+repoLabel+"@"+cm.SHA, endpoint, values, &diffs)
		if err != nil {
			return err
		}
		for _, gd := range diffs {
			additions, deletions := countPatchLines(gd.Diff)
			mf := model.File{
				Path:         gd.NewPath,
				PreviousPath: previousPath(gd),
				Status:       diffStatus(gd),
				Additions:    additions,
				Deletions:    deletions,
				Changes:      additions + deletions,
			}
			if mf.Path == "" {
				mf.Path = gd.OldPath
			}
			if q.IncludeDiffs {
				mf.Patch, mf.PatchTruncated, budget = patch.ConsumePatchBudget(gd.Diff, budget)
				mf.PatchTruncated = mf.PatchTruncated || gd.TooLarge || gd.Collapsed
			} else if gd.TooLarge || gd.Collapsed {
				mf.PatchTruncated = true
			}
			out = append(out, mf)
		}
		if next == "" {
			break
		}
	}
	return nil
}

func previousPath(gd gitlabDiff) string {
	if gd.RenamedFile && gd.OldPath != gd.NewPath {
		return gd.OldPath
	}
	return ""
}

func diffStatus(gd gitlabDiff) string {
	switch {
	case gd.NewFile:
		return "added"
	case gd.DeletedFile:
		return "removed"
	case gd.RenamedFile:
		return "renamed"
	default:
		return "modified"
	}
}

func countPatchLines(patch string) (additions, deletions int) {
	inHunk := false
	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case !inHunk && (strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ")):
			continue
		case strings.HasPrefix(line, "+"):
			additions++
		case strings.HasPrefix(line, "-"):
			deletions++
		}
	}
	return additions, deletions
}

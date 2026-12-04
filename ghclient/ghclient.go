// SPDX-License-Identifier: MIT
// Package ghclient wraps go-github with commit, repository-activity, and PR
// discovery strategies and normalizes read-only evidence into model types.
package ghclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/skaphos/sting/internal/activity"
	"github.com/skaphos/sting/internal/apibudget"
	"github.com/skaphos/sting/internal/baseurl"
	"github.com/skaphos/sting/internal/ghrate"
	"github.com/skaphos/sting/internal/httpcap"
	"github.com/skaphos/sting/internal/patch"
	"github.com/skaphos/sting/model"
	"golang.org/x/sync/errgroup"
)

// httpTimeout bounds each HTTP request the client makes so a hung connection
// cannot stall a scan indefinitely. It is per-attempt (each page, and each
// rate-limit retry of it), not for the whole Collect, which the caller bounds
// via context. The rate governor applies it rather than http.Client.Timeout,
// which would also cut short a legitimate rate-limit wait.
const httpTimeout = 30 * time.Second

// maxPages bounds every pagination loop so a server that always advertises
// another page cannot spin forever with unbounded memory. It is far above any
// realistic page count for a single query.
const maxPages = 10000

// maxResponseBytes caps every response body the client reads (see httpcap).
// go-github decodes whole bodies before sting sees them, so per-commit caps
// such as max_diff_bytes cannot bound memory on their own. It is a variable
// only so tests can exercise the cap without serving tens of megabytes.
var maxResponseBytes = httpcap.MaxResponseBytes

// pushedSkewMargin widens the org-scan push-time cutoff. A commit's date is set
// by the machine that made it, not by the push that delivered it, so a commit
// from a clock running ahead (or pushed minutes before the window opens with a
// date just inside it) can sit in a repository whose last push predates the
// window start. Repositories pushed within this margin before the window are
// still scanned, so only a clock more than a day ahead can hide a commit.
const pushedSkewMargin = 24 * time.Hour

// defaultConcurrency bounds how many per-commit detail requests (GetCommit) run
// at once when enriching a result with stats/files/diffs. GitHub has no batch
// endpoint for commit detail, so a large author history otherwise costs one
// serial round-trip per commit; fanning these out is the dominant speed-up for
// "all my commits over a window" queries. The limit stays well under GitHub's
// concurrent-request ceiling so it does not itself provoke secondary rate limits.
const defaultConcurrency = 8

// apiError wraps a go-github error, giving rate-limit failures a clearer,
// agent-actionable message (an MCP client can decide to back off) while
// preserving the original error for errors.As/Is callers.
func apiError(op string, err error) error {
	var rl *github.RateLimitError
	if errors.As(err, &rl) {
		return fmt.Errorf("%s: github %srate limit exceeded (resets %s): %w",
			op, rateLimitResource(err), rl.Rate.Reset.UTC().Format(time.RFC3339), err)
	}
	var ab *github.AbuseRateLimitError
	if errors.As(err, &ab) {
		retry := rateLimitRetry(err)
		if retry == "" {
			retry = "retry later"
		}
		return fmt.Errorf("%s: github secondary rate limit, %s: %w", op, retry, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// skipRepoReason classifies a per-repo error hit while enumerating an org. It
// returns a short reason and true when the failure is specific to one
// repository, so an org scan can skip it and keep going rather than aborting on
// a single bad repo. The org's repo list was already fetched successfully (that
// is what required org access), so a failure now listing one repo's commits is
// a per-repo condition — an empty repo (409), a repo gone or not visible to the
// token (404/410), one whose access is denied (403), or one withheld for legal
// reasons (451). Global failures — rate limits, server errors, auth, context
// cancellation, network errors — return false so the caller still aborts
// instead of silently dropping every repo behind a transient or systemic fault.
func skipRepoReason(err error) (string, bool) {
	// Rate limits are global, not per-repo: skipping past them would just keep
	// tripping the same limit on every remaining repo, so let the caller abort.
	var rl *github.RateLimitError
	if errors.As(err, &rl) {
		return "", false
	}
	var ab *github.AbuseRateLimitError
	if errors.As(err, &ab) {
		return "", false
	}
	var er *github.ErrorResponse
	if errors.As(err, &er) && er.Response != nil {
		switch er.Response.StatusCode {
		case http.StatusConflict: // 409: "Git Repository is empty"
			return "empty repository", true
		case http.StatusNotFound: // 404: deleted in flight or not visible to the token
			return "not found", true
		case http.StatusGone: // 410: removed
			return "gone", true
		case http.StatusForbidden: // 403: access denied to this repo, OR a rate limit
			// GitHub returns 403 for both a genuine per-repo permission denial and
			// for primary/secondary rate limits, and go-github does not always map
			// the latter to RateLimitError/AbuseRateLimitError. Treating a
			// rate-limit 403 as a per-repo skip would silently drop repos and report
			// a benign "access forbidden" reason, yielding a drastically incomplete
			// evidence set, so classify it as fatal and let the caller abort.
			if isRateLimited(er) {
				return "", false
			}
			return "access forbidden", true
		case http.StatusUnavailableForLegalReasons: // 451: withheld (e.g. DMCA)
			return "unavailable for legal reasons", true
		}
	}
	return "", false
}

// isRateLimited reports whether a 403 ErrorResponse is actually a rate limit
// rather than a permission denial, by inspecting the response headers and
// message that GitHub sets on throttled requests: a Retry-After (secondary
// limit), an exhausted X-RateLimit-Remaining (primary limit), or a message that
// names the (secondary) rate limit.
func isRateLimited(er *github.ErrorResponse) bool {
	if er.Response != nil {
		if er.Response.Header.Get("Retry-After") != "" {
			return true
		}
		if er.Response.Header.Get("X-RateLimit-Remaining") == "0" {
			return true
		}
	}
	return strings.Contains(strings.ToLower(er.Message), "rate limit")
}

// Client retrieves GitHub evidence. PR collection calls own independent budgets.
type Client struct {
	token, baseURL string
	gh             *github.Client
	perPage        int
	concurrency    int

	// budget counts and bounds provider requests when WithRequestBudget was
	// supplied; nil otherwise. budgetCeiling/budgetEnabled are set by the
	// option and consumed by New, which must install the transport before
	// go-github wraps it.
	budget        *apibudget.Transport
	budgetCeiling int
	budgetEnabled bool

	// rates is the registry the client's rate governor comes from; nil means
	// the process-wide default, which is what lets concurrent tool calls
	// coordinate. Tests substitute an isolated registry with a fake clock.
	rates *ghrate.Registry
}

// New builds a Client. token may be empty (unauthenticated, heavily rate
// limited). baseURL, when set, targets a GitHub Enterprise instance and must be
// the API root (e.g. "https://ghe.example.com/api/v3/"). perPage is clamped to
// the API's 1-100 range.
//
// Options are applied before the HTTP client is constructed, because
// WithRequestBudget installs a transport that everything else must be layered
// on top of.
func New(token, baseURL string, perPage int, opts ...Option) (*Client, error) {
	// Checked here as well as in config.Validate because this package is public
	// and not every caller validates a Config first: the token must never be
	// attached to a cleartext request to a remote host. Trim first so the value
	// checked is the value go-github parses: an untrimmed leading space would
	// pass the check and then fail go-github's parse with an error that quotes
	// the raw URL, userinfo password included.
	baseURL = strings.TrimSpace(baseURL)
	if err := baseurl.Check("base_url", baseURL); err != nil {
		return nil, fmt.Errorf("configure GitHub client: %w", err)
	}
	c := &Client{concurrency: defaultConcurrency, token: token, baseURL: baseURL}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	// Use a client with an explicit timeout rather than go-github's default
	// (an http.Client with no timeout) so a stalled request cannot hang a scan
	// and so the global default client is never mutated. WithHTTPClient copies
	// the client, preserving the Timeout; WithAuthToken wraps only the transport.
	//
	// The body cap sits innermost so it applies to every response, metered or
	// not. An oversized body fails the decode with an *httpcap.TooLargeError,
	// which the scope helpers treat like any other provider failure: the
	// evidence already gathered is returned alongside it.
	capped := httpcap.NewTransport(http.DefaultTransport, maxResponseBytes)
	var base http.RoundTripper = capped
	if c.budgetEnabled {
		// Wrap the capped transport, then let go-github's auth wrapper sit on
		// top: authenticated requests still pass through the counter, so the
		// accounting covers every request rather than only anonymous ones.
		c.budget = apibudget.NewTransport(capped, c.budgetCeiling)
		base = c.budget
	}
	// The rate governor sits above the budget so every rate-limit retry is
	// dispatched through it: a retry is counted, and an exhausted budget stops
	// the retrying. The per-attempt timeout lives in the governor (see
	// httpTimeout), so the http.Client carries none.
	rates := c.rates
	if rates == nil {
		rates = ghrate.Default()
	}
	//
	// locationGuard sits outermost, directly under net/http's redirect
	// handling, so an unparseable Location is dropped from every response the
	// client sees, governor retries included.
	governed := rates.Governor(rateKey(baseURL, token)).Transport(base, httpTimeout)
	httpClient := &http.Client{Transport: locationGuard{next: governed}}

	// go-github's own per-client rate check is disabled: it fails a request
	// outright from one client's private view, before the shared governor can
	// wait out a short reset or use what other clients have learned.
	ghOpts := []github.ClientOptionsFunc{github.WithHTTPClient(httpClient), github.WithDisableRateLimitCheck()}
	if token != "" {
		ghOpts = append(ghOpts, github.WithAuthToken(token))
	}
	if baseURL != "" {
		ghOpts = append(ghOpts, github.WithEnterpriseURLs(baseURL, baseURL))
	}
	gh, err := github.NewClient(ghOpts...)
	if err != nil {
		return nil, fmt.Errorf("configure GitHub client: %w", err)
	}
	if perPage < 1 {
		perPage = 100
	}
	if perPage > 100 {
		perPage = 100
	}
	c.gh = gh
	c.perPage = perPage
	return c, nil
}

// locationGuard drops a redirect's Location header when it cannot be parsed.
// net/http quotes an unparseable Location verbatim in its error, before
// CheckRedirect can intervene, so a malformed Location carrying userinfo would
// otherwise surface its password in sting's error. Without the header,
// net/http returns the 3xx response as-is and go-github reports it as a
// redirect with no location. A nil next means http.DefaultTransport.
type locationGuard struct{ next http.RoundTripper }

func (g locationGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	next := g.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		if _, perr := req.URL.Parse(loc); perr != nil {
			resp.Header.Del("Location")
		}
	}
	return resp, nil
}

// Cost reports what this client has consumed and the latest quota observation.
// It returns a zero report when the client was built without
// WithRequestBudget, and is safe to call at any point including after a
// failure — a query that stopped early must still report what it spent.
func (c *Client) Cost() model.CostReport {
	if c.budget == nil {
		return model.CostReport{}
	}
	return c.budget.Report()
}

// budgetRemaining reports how many more requests the ceiling permits, or
// math.MaxInt when there is no ceiling. It is the check-before-dispatch
// accessor: a fan-out asks what it can afford and dispatches only a batch it
// can fully pay for, so which requests won a race never decides what ends up in
// the result.
func (c *Client) budgetRemaining() int {
	if c.budget == nil {
		return math.MaxInt
	}
	return c.budget.Remaining()
}

// Collect runs a query using its scope and returns the normalized result.
func (c *Client) Collect(ctx context.Context, q model.Query) (model.Result, error) {
	until := q.Until
	if until.IsZero() {
		until = time.Now()
	}
	q.Until = until

	// Fetch one commit past the cap so truncation can be distinguished from an
	// exact fit: if the helpers return more than MaxCommits, evidence was dropped
	// (Truncated); returning exactly MaxCommits means nothing was dropped and
	// Truncated must stay false. The final clip below trims the extra probe commit.
	// Search scope is exempt: its response carries a total count, so it learns
	// about truncation without spending a scarce search request on the probe.
	eq := q
	if eq.MaxCommits > 0 {
		eq.MaxCommits = q.MaxCommits + 1
	}

	var (
		commits     []model.Commit
		skipped     []model.SkippedRepo
		disclosures []model.Disclosure
		dormant     int
		err         error
		searchMore  bool
	)
	switch q.Scope {
	case model.ScopeSearch:
		commits, disclosures, searchMore, err = c.searchByAuthor(ctx, q)
	case model.ScopeRepos:
		commits, err = c.listRepos(ctx, eq)
	case model.ScopeOrg:
		commits, skipped, dormant, err = c.listOrg(ctx, eq)
	default:
		return model.Result{}, fmt.Errorf("unsupported scope %q", q.Scope)
	}

	truncated := len(disclosures) > 0 || searchMore
	if q.MaxCommits > 0 && len(commits) > q.MaxCommits {
		commits = commits[:q.MaxCommits]
		truncated = true
	}
	// Repositories left unscanned because they looked dormant are a stated
	// bound on the result, not a truncation of what was gathered: the
	// disclosure is added after Truncated is derived so an ordinary org scan
	// does not read as cut short, while the heuristic is never silent.
	if dormant > 0 {
		disclosures = append(disclosures,
			activity.DormantReposSkipped(dormant, q.Since.Add(-pushedSkewMargin)))
	}

	// A discovery failure — a rate limit, a request-budget stop, a server error
	// partway through pagination — used to discard every commit already
	// gathered. The commits are real evidence regardless of why enumeration
	// stopped, so they are returned alongside the error with Truncated set to
	// mark the result incomplete (Constitution VI).
	if err != nil {
		truncated = true
		res := model.Result{
			SchemaVersion:   model.SchemaVersion,
			GeneratedAt:     time.Now(),
			Provider:        model.ProviderGitHub,
			Author:          q.Author,
			Scope:           q.Scope,
			Since:           q.Since,
			Until:           q.Until,
			WindowDateBasis: queryDateBasis(q),
			Count:           len(commits),
			Commits:         commits,
			Truncated:       truncated,
			Cost:            c.Cost(),
			Skipped:         skipped,
			Disclosures:     disclosures,
		}
		if errors.Is(err, apibudget.ErrBudgetExceeded) {
			res.Disclosures = append(res.Disclosures,
				activity.BudgetBounded(res.Cost.Consumed, res.Cost.Ceiling))
			// Discovery spent the whole ceiling, so enrichment never ran:
			// say so, or the missing detail reads as zero-line commits.
			if needsDetail(q) && len(commits) > 0 {
				res.Disclosures = append(res.Disclosures,
					activity.CommitDetailPartial(0, len(commits)))
			}
			return res, nil
		}
		return res, err
	}

	// Enrich only the commits that survive the cap, and do it concurrently. The
	// scope helpers above return commit metadata without per-commit detail; here
	// each surviving commit gets its stats/files/diffs in a bounded fan-out. This
	// runs after the clip so the extra truncation-probe commit is never fetched.
	//
	// A failure here used to discard every commit already gathered
	// (`return model.Result{}, err`), which is the blindness Constitution VI
	// forbids: the commits are real evidence whether or not their per-commit
	// detail could be fetched. The result is now returned alongside the error,
	// with Truncated set to signal that it is incomplete, so a caller can use
	// the partial evidence instead of throwing it away.
	//
	// Under a request ceiling, enrichment proceeds in result order and stops
	// where the budget runs out; an enrichment-partial disclosure then states
	// how long the prefix of commits with complete detail is.
	var (
		enrichErr error
		enriched  int
	)
	if needsDetail(q) {
		enriched, enrichErr = c.enrichDetails(ctx, commits, q)
		if enrichErr != nil {
			truncated = true
		}
	}

	res := model.Result{
		SchemaVersion:   model.SchemaVersion,
		GeneratedAt:     time.Now(),
		Provider:        model.ProviderGitHub,
		Author:          q.Author,
		Scope:           q.Scope,
		Since:           q.Since,
		Until:           q.Until,
		WindowDateBasis: queryDateBasis(q),
		Count:           len(commits),
		Commits:         commits,
		Truncated:       truncated,
		Cost:            c.Cost(),
		Skipped:         skipped,
		Disclosures:     disclosures,
	}
	if errors.Is(enrichErr, apibudget.ErrBudgetExceeded) {
		res.Disclosures = append(res.Disclosures,
			activity.BudgetBounded(res.Cost.Consumed, res.Cost.Ceiling),
			activity.CommitDetailPartial(enriched, len(commits)))
		return res, nil
	}
	return res, enrichErr
}

// searchByAuthor uses GitHub's global commit search index. q.MaxCommits is the
// real cap, not a probe-inclusive one: the returned bool reports whether
// matching commits beyond the cap exist, decided from the response's total
// count so an exact fit never costs a second search request.
func (c *Client) searchByAuthor(ctx context.Context, q model.Query) ([]model.Commit, []model.Disclosure, bool, error) {
	const searchResultCap = 1000
	limit := searchResultCap
	if q.MaxCommits > 0 {
		limit = min(limit, q.MaxCommits)
	}
	query := buildSearchQuery(q)
	opts := &github.SearchOptions{
		Sort:        "author-date",
		Order:       "desc",
		ListOptions: github.ListOptions{PerPage: c.resultPageSize(q.MaxCommits)},
	}
	var out []model.Commit
	var disclosures []model.Disclosure
	incomplete, capped, more := false, false, false
	for page := 1; ; page++ {
		if page > maxPages {
			return out, disclosures, false, fmt.Errorf("search commits: exceeded max pages (%d)", maxPages)
		}
		res, resp, err := c.gh.Search.Commits(ctx, query, opts)
		if err != nil {
			// Return the pages already gathered: a stop partway through
			// discovery still produced real evidence, and discarding it is the
			// blindness Constitution VI forbids.
			return out, disclosures, false, apiError("search commits", err)
		}
		// Every page can report a timeout independently, including an empty
		// page. Keep returned commits and continue, but never claim completeness.
		if res.GetIncompleteResults() && !incomplete {
			incomplete = true
			disclosures = append(disclosures, model.Disclosure{
				Kind:       model.DisclosureSearchIncomplete,
				Reason:     "GitHub reported incomplete_results: search timed out and may have omitted matching commits.",
				NextAction: "Retry with a narrower window or use repos/org scope.",
			})
		}
		nextBeyondCap := resp != nil && resp.NextPage > 0 && (resp.NextPage-1)*opts.PerPage >= searchResultCap
		if !capped && (res.GetTotal() > searchResultCap || nextBeyondCap) {
			capped = true
			disclosures = append(disclosures, model.Disclosure{
				Kind:       model.DisclosureSearchCapped,
				Reason:     "GitHub search exposes at most 1,000 matching commits; this search exceeds that bound.",
				NextAction: "Split the window or use repos/org scope to gather the remaining evidence.",
			})
		}
		discarded := false
		for i, cr := range res.Commits {
			out = append(out, fromSearchResult(cr))
			if len(out) >= limit {
				// Items left on this page are matches beyond the cap, even
				// when no total count or next link says so.
				discarded = i < len(res.Commits)-1
				break
			}
		}
		if len(out) >= limit {
			// The cap is reached. Anything beyond it is known from items cut
			// from this page, the total count, or a next page, not by fetching.
			more = discarded || res.GetTotal() > len(out) || (resp != nil && resp.NextPage > 0)
			break
		}
		if resp == nil || resp.NextPage == 0 || nextBeyondCap {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, disclosures, more, nil
}

func queryDateBasis(q model.Query) string {
	if q.Scope == model.ScopeSearch {
		return model.WindowDateBasisAuthor
	}
	if q.IncludePullRequests {
		return model.WindowDateBasisMixed
	}
	return model.WindowDateBasisCommitter
}

// listRepos lists commits authored by q.Author across each "owner/repo" target.
func (c *Client) listRepos(ctx context.Context, q model.Query) ([]model.Commit, error) {
	if len(q.Repos) == 0 {
		return nil, fmt.Errorf("scope %q requires at least one repo", model.ScopeRepos)
	}
	var out []model.Commit
	for _, target := range q.Repos {
		owner, repo, ok := splitRepo(target)
		if !ok {
			return out, fmt.Errorf("invalid repo %q (want owner/repo)", target)
		}
		repoQuery := remainingQuery(q, len(out))
		if repoQuery.MaxCommits == 0 && q.MaxCommits > 0 {
			return out, nil
		}
		commits, err := c.collectRepo(ctx, owner, repo, repoQuery)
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

// listOrg enumerates an org's repositories and lists commits in each. A failure
// listing one repo's commits does not abort the whole scan when it is a
// per-repo condition (e.g. an empty repo, or one the token cannot read): that
// repo is recorded in the returned skip list and enumeration continues. Global
// failures (rate limits, auth, server errors) still abort, since continuing
// would only retrip them on every remaining repo. See skipRepoReason.
//
// Repositories are requested most-recently-pushed first, and one whose last
// push predates the window start is not scanned: a commit dated inside the
// window is normally pushed after the window opened. Without this an org scan
// paid at least one request per repository in creation order, so a large org
// spent its whole request budget on dormant repositories and reported no
// commits at all. Enumeration of the repository list itself continues past a
// stale entry, so a repository with no push timestamp is always scanned
// wherever it appears in the order, and the scan does not depend on the
// provider honouring the requested sort.
//
// The cutoff applies only to default-branch scans. With pull-request discovery
// on, open PR branches are scanned too, and commits on a PR from a fork never
// update the base repository's pushed_at, so a repository can carry in-window
// PR evidence while looking dormant; every repository is scanned in that mode.
// A commit's (author-controlled) date can be later than the push that delivered
// it, e.g. from a skewed clock, so the cutoff sits pushedSkewMargin before the
// window start rather than at it. No margin makes the heuristic exact: a commit
// dated more than that margin after its push, in a repository not pushed since,
// is missed. The returned dormant count is therefore disclosed by Collect so the
// bound is never silent.
func (c *Client) listOrg(ctx context.Context, q model.Query) ([]model.Commit, []model.SkippedRepo, int, error) {
	if q.Org == "" {
		return nil, nil, 0, fmt.Errorf("scope %q requires an org", model.ScopeOrg)
	}
	opts := &github.RepositoryListByOrgOptions{
		Sort:        "pushed",
		Direction:   "desc",
		ListOptions: github.ListOptions{PerPage: c.perPage},
	}
	var (
		out     []model.Commit
		skipped []model.SkippedRepo
		dormant int
	)
	// A push during the scan moves that repository to the front of the
	// pushed-desc order, shifting every other repository down one place, so the
	// last repository of one page can reappear as the first of the next. Each
	// repository is handled once so its commits are not counted twice.
	seen := map[string]bool{}
	cutoff := q.Since.Add(-pushedSkewMargin)
	for page := 1; ; page++ {
		if page > maxPages {
			return out, skipped, dormant, fmt.Errorf("list org repos %s: exceeded max pages (%d)", q.Org, maxPages)
		}
		repos, resp, err := c.gh.Repositories.ListByOrg(ctx, q.Org, opts)
		if err != nil {
			return out, skipped, dormant, apiError("list org repos "+q.Org, err)
		}
		for _, r := range repos {
			full := r.GetFullName()
			owner, repo, ok := splitRepo(full)
			if !ok || seen[full] {
				continue
			}
			seen[full] = true
			if pushed := r.GetPushedAt(); !q.IncludePullRequests && !pushed.IsZero() && pushed.Before(cutoff) {
				dormant++
				continue
			}
			repoQuery := remainingQuery(q, len(out))
			if repoQuery.MaxCommits == 0 && q.MaxCommits > 0 {
				return out, skipped, dormant, nil
			}
			commits, err := c.collectRepo(ctx, owner, repo, repoQuery)
			out = append(out, commits...)
			if err != nil {
				if reason, skip := skipRepoReason(err); skip {
					skipped = append(skipped, model.SkippedRepo{Repo: full, Reason: reason})
					continue
				}
				return out, skipped, dormant, err
			}
			if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
				return out, skipped, dormant, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, skipped, dormant, nil
}

// collectRepo gathers a repo's default-branch commits and, when the query opts
// into pull-request discovery, the author-matching commits on open PR branches
// that are not yet reachable from the default branch. The seen set dedups SHAs
// within this one repository — across the default-branch listing and every open
// PR (a commit can appear in multiple PRs and may already be on the default
// branch). It is intentionally per-repo: a SHA is only unique within a repo, so
// deduping across repos (e.g. forks with shared history) would drop legitimate
// evidence.
func (c *Client) collectRepo(ctx context.Context, owner, repo string, q model.Query) ([]model.Commit, error) {
	seen := map[string]bool{}
	commits, err := c.listRepoCommits(ctx, owner, repo, q, seen)
	if err != nil {
		return commits, err
	}
	if q.IncludePullRequests {
		// Keep PR discovery within the per-repo cap: the default-branch listing
		// may have already filled it, in which case skip PR enumeration entirely
		// (no wasted API calls), otherwise only fetch the remaining budget so the
		// combined per-repo result never exceeds MaxCommits and the final clip in
		// Collect cannot drop PR-branch evidence that was within budget.
		prQuery := q
		if q.MaxCommits > 0 {
			remaining := q.MaxCommits - len(commits)
			if remaining <= 0 {
				return commits, nil
			}
			prQuery.MaxCommits = remaining
		}
		prCommits, err := c.pullRequestCommits(ctx, owner, repo, prQuery, seen)
		commits = append(commits, prCommits...)
		if err != nil {
			return commits, err
		}
	}
	return commits, nil
}

func (c *Client) listRepoCommits(ctx context.Context, owner, repo string, q model.Query, seen map[string]bool) ([]model.Commit, error) {
	opts := &github.CommitsListOptions{
		Author:      q.Author,
		Since:       q.Since,
		Until:       q.Until,
		ListOptions: github.ListOptions{PerPage: c.resultPageSize(q.MaxCommits)},
	}
	full := owner + "/" + repo
	var out []model.Commit
	for page := 1; ; page++ {
		if page > maxPages {
			return out, fmt.Errorf("list commits %s: exceeded max pages (%d)", full, maxPages)
		}
		commits, resp, err := c.gh.Repositories.ListCommits(ctx, owner, repo, opts)
		if err != nil {
			return out, apiError("list commits "+full, err)
		}
		for _, rc := range commits {
			cm := fromRepoCommit(full, rc)
			if seen[cm.SHA] {
				continue
			}
			seen[cm.SHA] = true
			out = append(out, cm)
			if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
				return out, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

// pullRequestCommits enumerates a repo's open pull requests and returns the
// author-matching commits on their branches within the query window. These
// commits are evidence that commit search and default-branch listing miss
// because the work is not yet merged. Each commit is tagged with its PR source.
func (c *Client) pullRequestCommits(ctx context.Context, owner, repo string, q model.Query, seen map[string]bool) ([]model.Commit, error) {
	full := owner + "/" + repo
	prOpts := &github.PullRequestListOptions{
		State:       "open",
		ListOptions: github.ListOptions{PerPage: c.perPage},
	}
	var out []model.Commit
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("list pull requests %s: exceeded max pages (%d)", full, maxPages)
		}
		prs, resp, err := c.gh.PullRequests.List(ctx, owner, repo, prOpts)
		if err != nil {
			return out, apiError("list pull requests "+full, err)
		}
		for _, pr := range prs {
			commits, err := c.prBranchCommits(ctx, owner, repo, pr.GetNumber(), q, seen)
			out = append(out, commits...)
			if err != nil {
				return out, err
			}
			if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
				return out, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		prOpts.Page = resp.NextPage
	}
	return out, nil
}

// prBranchCommits returns the author-matching, in-window, not-yet-seen commits
// on a single pull request, tagged with the PR as their discovery source.
func (c *Client) prBranchCommits(ctx context.Context, owner, repo string, number int, q model.Query, seen map[string]bool) ([]model.Commit, error) {
	full := owner + "/" + repo
	source := fmt.Sprintf("pull/%d", number)
	opts := &github.ListOptions{PerPage: c.resultPageSize(q.MaxCommits)}
	var out []model.Commit
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("list pr commits %s#%d: exceeded max pages (%d)", full, number, maxPages)
		}
		commits, resp, err := c.gh.PullRequests.ListCommits(ctx, owner, repo, number, opts)
		if err != nil {
			return out, apiError(fmt.Sprintf("list pr commits %s#%d", full, number), err)
		}
		for _, rc := range commits {
			cm := fromRepoCommit(full, rc)
			cm.Source = source
			cm.WindowDateBasis = model.WindowDateBasisAuthor
			if !authorMatches(cm, q.Author) || !inWindow(cm.Date, q.Since, q.Until) {
				continue
			}
			if seen[cm.SHA] {
				continue
			}
			seen[cm.SHA] = true
			out = append(out, cm)
			if q.MaxCommits > 0 && len(out) >= q.MaxCommits {
				return out, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return out, nil
}

// authorEmail returns the bare email address when author is an email — including
// the "Name <user@example.com>" form that mail.ParseAddress accepts — and
// whether it was an email at all. A GitHub login cannot contain "@", so its
// presence is the signal. It is the single normalization point shared by the
// search qualifier and PR-branch matching so the two cannot diverge.
func authorEmail(author string) (string, bool) {
	if addr, err := mail.ParseAddress(author); err == nil && strings.Contains(author, "@") {
		return addr.Address, true
	}
	return author, false
}

// authorMatches reports whether a commit was authored by the queried identity.
// The query author may be a GitHub login (matched against the attributed login)
// or a commit email (matched against the raw author email), mirroring the
// login/email distinction the search path makes. Email input is normalized to
// the bare address so the "Name <addr>" form matches just as it does in search.
func authorMatches(cm model.Commit, author string) bool {
	target := author
	if email, ok := authorEmail(author); ok {
		target = email
	}
	a := strings.ToLower(strings.TrimSpace(target))
	if a == "" {
		return false
	}
	return strings.ToLower(cm.Author) == a || strings.ToLower(cm.Email) == a
}

// inWindow reports whether t falls within [since, until]. A zero bound is open.
func inWindow(t, since, until time.Time) bool {
	if !since.IsZero() && t.Before(since) {
		return false
	}
	if !until.IsZero() && t.After(until) {
		return false
	}
	return true
}

func needsDetail(q model.Query) bool {
	return q.IncludeStats || q.IncludeFiles || q.IncludeDiffs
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

// maxDetailRequestCost is the most counted requests one GetCommit call can
// take. The budget transport counts every round trip, and net/http follows
// redirects on its own — a renamed repository answers every detail call with
// one — sending at most ten requests per call before it gives up on a redirect
// chain. A concurrent batch that reserves this much per call can never be
// refused by the ceiling part way through.
const maxDetailRequestCost = 10

// enrichDetails fills commit stats/files/diffs and returns the length of the
// prefix of commits, in result order, that carry their complete requested
// detail. Commits after that prefix may carry complete, partial or no detail.
//
// Under a ceiling, which commits get detail must be decided by their position
// in the result, never by which concurrent request lost a race for the last
// unit of capacity. A detail call usually costs one request but can cost up to
// maxDetailRequestCost when it is redirected, so first pages are fetched
// concurrently only in batches the remaining budget covers at that worst case;
// once it cannot cover even one, they are fetched one at a time in result
// order with a check before each, and the first refusal ends the pass. The
// extra file pages a large commit needs are then fetched in result order with
// a check before each one. A stop anywhere keeps the pages already fetched,
// and the returned count is measured from what was fetched, not predicted from
// the budget.
//
// When the ceiling leaves commits without complete detail it returns
// apibudget.ErrBudgetExceeded alongside the count. Any other failure cancels
// the fan-out and is returned as is — a rate limit or auth error is fatal, not
// something to skip per commit. Each worker writes only its own slice element,
// so the result order is unchanged.
func (c *Client) enrichDetails(ctx context.Context, commits []model.Commit, q model.Query) (int, error) {
	states := make([]detailState, len(commits))
	if c.budgetRemaining() == math.MaxInt {
		// Uncapped, every worker follows all of its commit's pages itself.
		if err := c.detailBatch(ctx, commits, q, states, false); err != nil {
			return completePrefix(states), err
		}
		return len(commits), nil
	}

	first := 0 // commits[:first] have their first detail page
	for first < len(commits) {
		remaining := c.budgetRemaining()
		if remaining <= 0 {
			break
		}
		if n := min(len(commits)-first, remaining/maxDetailRequestCost); n > 0 {
			if err := c.detailBatch(ctx, commits[first:first+n], q, states[first:first+n], true); err != nil {
				return completePrefix(states), err
			}
			first += n
			continue
		}
		err := c.fetchDetails(ctx, &commits[first], q, &states[first], true, true)
		if errors.Is(err, apibudget.ErrBudgetExceeded) {
			break
		}
		if err != nil {
			return completePrefix(states), err
		}
		first++
	}

	for i := range first {
		if states[i].next == 0 {
			continue
		}
		if err := c.fetchDetails(ctx, &commits[i], q, &states[i], false, true); err != nil {
			return completePrefix(states), err
		}
	}
	if k := completePrefix(states); k < len(commits) {
		return k, apibudget.ErrBudgetExceeded
	}
	return len(commits), nil
}

// detailBatch fetches detail for every commit concurrently, bounded by
// c.concurrency: only the first page each with onePage, every page otherwise.
// The first failure cancels the rest.
func (c *Client) detailBatch(ctx context.Context, commits []model.Commit, q model.Query, states []detailState, onePage bool) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(c.concurrency)
	for i := range commits {
		g.Go(func() error {
			return c.fetchDetails(gctx, &commits[i], q, &states[i], onePage, false)
		})
	}
	return g.Wait()
}

// completePrefix counts the leading commits whose detail is complete: at least
// one page fetched and no further page outstanding.
func completePrefix(states []detailState) int {
	for i, st := range states {
		if st.pages == 0 || st.next != 0 {
			return i
		}
	}
	return len(states)
}

// detailState carries one commit's detail pagination between fetchDetails
// calls: the raw files gathered so far (released once no page is outstanding),
// the next page to fetch (0 once the last page is in), and how many pages have
// been fetched.
type detailState struct {
	files []*github.CommitFile
	next  int
	pages int
}

// fetchDetails fetches commit detail pages for cm, starting at st.next, until
// the last page or, with onePage, after a single page. With guard it checks the
// request budget before each page and stops with apibudget.ErrBudgetExceeded
// instead of dispatching a request the ceiling would refuse. Whatever has been
// gathered is written to cm on every return, so a stop keeps it.
func (c *Client) fetchDetails(ctx context.Context, cm *model.Commit, q model.Query, st *detailState, onePage, guard bool) error {
	owner, repo, ok := splitRepo(cm.Repo)
	if !ok {
		return fmt.Errorf("invalid repo %q", cm.Repo)
	}
	needFiles := q.IncludeFiles || q.IncludeDiffs
	defer func() {
		if needFiles {
			cm.Files = githubFiles(st.files, q)
		}
		// The raw files carry every provider patch, even ones the query
		// never returns; hold them only while another page is still due.
		if st.next == 0 {
			st.files = nil
		}
		if cm.Changes == 0 && (cm.Additions != 0 || cm.Deletions != 0) {
			cm.Changes = cm.Additions + cm.Deletions
		}
	}()

	opts := &github.ListOptions{PerPage: c.perPage, Page: st.next}
	for {
		if st.pages >= maxPages {
			return fmt.Errorf("get commit details %s/%s@%s: exceeded max pages (%d)", owner, repo, cm.SHA, maxPages)
		}
		if guard && c.budgetRemaining() <= 0 {
			return apibudget.ErrBudgetExceeded
		}
		rc, resp, err := c.gh.Repositories.GetCommit(ctx, owner, repo, cm.SHA, opts)
		if err != nil {
			return apiError(fmt.Sprintf("get commit details %s/%s@%s", owner, repo, cm.SHA), err)
		}
		st.pages++
		if s := rc.GetStats(); s != nil {
			cm.Additions = s.GetAdditions()
			cm.Deletions = s.GetDeletions()
			cm.Changes = s.GetTotal()
		}
		st.next = 0
		if !needFiles {
			return nil
		}
		st.files = append(st.files, rc.Files...)
		if resp == nil || resp.NextPage == 0 {
			return nil
		}
		st.next = resp.NextPage
		if onePage {
			return nil
		}
		opts.Page = resp.NextPage
	}
}

func githubFiles(files []*github.CommitFile, q model.Query) []model.File {
	out := make([]model.File, 0, len(files))
	budget := q.MaxDiffBytes
	if budget <= 0 {
		budget = model.DefaultMaxDiffBytes
	}
	for _, f := range files {
		mf := model.File{
			Path:         f.GetFilename(),
			PreviousPath: f.GetPreviousFilename(),
			Status:       f.GetStatus(),
			Additions:    f.GetAdditions(),
			Deletions:    f.GetDeletions(),
			Changes:      f.GetChanges(),
		}
		if q.IncludeDiffs {
			mf.Patch, mf.PatchTruncated, budget = patch.ConsumePatchBudget(f.GetPatch(), budget)
		}
		out = append(out, mf)
	}
	return out
}

// authorQualifier picks the GitHub commit-search qualifier for the author
// input. A raw commit email must use author-email: — GitHub's commit search
// does not match an email against the author: qualifier, so emitting author:
// for an email silently returns zero results. It uses the bare parsed address
// (via authorEmail), so the "Name <user@example.com>" form yields a valid
// qualifier rather than one with spaces/angle brackets.
func authorQualifier(author string) string {
	if email, ok := authorEmail(author); ok {
		return "author-email:" + searchQualifierValue(email)
	}
	return "author:" + searchQualifierValue(author)
}

// searchQualifierValue renders v as a GitHub commit-search qualifier value that
// cannot break out of its qualifier. Values made up only of safe identifier
// characters are emitted verbatim; anything containing a space, colon, quote, or
// other structural character is wrapped in double quotes with embedded
// backslashes and quotes escaped (GitHub's quoted-qualifier syntax). This is
// the defense-in-depth counterpart to config.Resolve's validation: it prevents
// an author of "victim author:attacker" from injecting a second qualifier, and
// matches the injection-safety the GitLab client gets for free from
// URL-encoding.
func searchQualifierValue(v string) string {
	if safeQualifierValue(v) {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('"')
	for _, r := range v {
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

func safeQualifierValue(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == '/', r == '@', r == '+':
		default:
			return false
		}
	}
	return true
}

func buildSearchQuery(q model.Query) string {
	parts := []string{authorQualifier(q.Author)}
	if !q.Since.IsZero() || !q.Until.IsZero() {
		// Preserve second precision rather than widening the query to whole
		// days. This remains an author-date filter, unlike the committer-date
		// filter used by repository listings.
		since := "*"
		if !q.Since.IsZero() {
			since = q.Since.UTC().Format(time.RFC3339)
		}
		until := "*"
		if !q.Until.IsZero() {
			until = q.Until.UTC().Format(time.RFC3339)
		}
		parts = append(parts, fmt.Sprintf("author-date:%s..%s", since, until))
	}
	// Scope qualifiers. A bare global author search returns public repos only;
	// adding org:/repo: qualifiers is what lets the search index reach private
	// repos the authenticated token can access (e.g. an SSO-authorized org).
	if q.Org != "" {
		parts = append(parts, "org:"+searchQualifierValue(q.Org))
	}
	for _, repo := range q.Repos {
		if r := strings.TrimSpace(repo); r != "" {
			parts = append(parts, "repo:"+searchQualifierValue(r))
		}
	}
	return strings.Join(parts, " ")
}

func fromSearchResult(cr *github.CommitResult) model.Commit {
	cm := model.Commit{
		SHA:             cr.GetSHA(),
		URL:             cr.GetHTMLURL(),
		Author:          cr.GetAuthor().GetLogin(),
		Repo:            cr.GetRepository().GetFullName(),
		Message:         cr.GetCommit().GetMessage(),
		Source:          "search",
		WindowDateBasis: model.WindowDateBasisAuthor,
	}
	if a := cr.GetCommit().GetAuthor(); a != nil {
		cm.AuthorName = a.GetName()
		cm.Email = a.GetEmail()
		cm.Date = a.GetDate().Time
	}
	if committer := cr.GetCommit().GetCommitter(); committer != nil {
		cm.CommitterDate = committer.GetDate().Time
	}
	return cm
}

func fromRepoCommit(repoFull string, rc *github.RepositoryCommit) model.Commit {
	cm := model.Commit{
		SHA:             rc.GetSHA(),
		URL:             rc.GetHTMLURL(),
		Author:          rc.GetAuthor().GetLogin(),
		Repo:            repoFull,
		Message:         rc.GetCommit().GetMessage(),
		Source:          "repo",
		WindowDateBasis: model.WindowDateBasisCommitter,
	}
	if a := rc.GetCommit().GetAuthor(); a != nil {
		cm.AuthorName = a.GetName()
		cm.Email = a.GetEmail()
		cm.Date = a.GetDate().Time
	}
	if committer := rc.GetCommit().GetCommitter(); committer != nil {
		cm.CommitterDate = committer.GetDate().Time
	}
	return cm
}

// fromRepoActivityCommit converts a list-commits entry into an ActivityCommit,
// additionally capturing the parent SHAs needed for boundary resolution.
//
// Both are already present in the *list* response — GitHub populates Parents
// there, not only on commit detail (research R1) — which is what makes boundary
// resolution cost zero extra requests. Activity retains its separate contract
// for boundaries and correlations.
func fromRepoActivityCommit(repoFull string, rc *github.RepositoryCommit) model.ActivityCommit {
	cm := model.ActivityCommit{
		SHA:     rc.GetSHA(),
		URL:     rc.GetHTMLURL(),
		Author:  rc.GetAuthor().GetLogin(),
		Repo:    repoFull,
		Message: rc.GetCommit().GetMessage(),
	}
	if a := rc.GetCommit().GetAuthor(); a != nil {
		cm.AuthorName = a.GetName()
		cm.Email = a.GetEmail()
		cm.AuthorDate = a.GetDate().Time
	}
	if c := rc.GetCommit().GetCommitter(); c != nil {
		cm.CommitterDate = c.GetDate().Time
	}
	for _, p := range rc.Parents {
		if sha := p.GetSHA(); sha != "" {
			cm.ParentSHAs = append(cm.ParentSHAs, sha)
		}
	}
	return cm
}

func splitRepo(s string) (owner, repo string, ok bool) {
	s = strings.TrimSpace(s)
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

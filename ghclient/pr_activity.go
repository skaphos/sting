// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/internal/apibudget"
	"github.com/skaphos/sting/model"
)

// CollectPRs gathers historical activity under a private, per-query request budget.
func (c *Client) CollectPRs(ctx context.Context, q model.PRQuery) (model.PRResult, error) {
	if err := validatePRQuery(q, c.perPage); err != nil {
		return model.PRResult{}, err
	}
	s, err := c.newPRSession(q.MaxRequests)
	if err != nil {
		return model.PRResult{}, err
	}
	result := model.PRResult{SchemaVersion: model.PRSchemaVersion, Workflow: "pr-activity", Provider: model.ProviderGitHub, GeneratedAt: time.Now().UTC(), Query: q, PRs: []model.PRActivityEntry{}}
	// Org scope discovers through the search index (org:<login>), so the
	// selection note describes search with credential visibility.
	discovery := q.Scope
	if discovery == model.ScopeOrg {
		discovery = model.ScopeSearch
	}
	s.selectionNotes(discovery, q.Repos, q.Org)
	if q.Author != "" {
		s.note("role", "Author-filtered activity: role=author selects PRs opened by "+q.Author+".", "", 0)
	} else {
		s.note("role", "No author filter: every author in the resolved targets is included.", "", 0)
	}
	s.note("time-basis", "Activity selects "+string(q.TimeBasis)+" in the inclusive resolved window; current state is a separate filter.", "", 0)
	if q.TimeBasis == model.PRTimeUpdated {
		s.note("time-basis", "Updated matching uses only the latest recorded update, not every historical update.", "", 0)
	}
	entries := map[string]model.PRActivityEntry{}
	seen := map[string]bool{}
	process := func(page []model.PullRequest) error { return s.activityPage(ctx, q, page, entries, seen) }
	if discovery == model.ScopeSearch {
		var queries []string
		if q.Scope == model.ScopeSearch && q.Author != "" {
			queries, err = activitySearchQueries(q)
		} else {
			queries, err = windowSearchQueries(q)
			if q.TimeBasis == model.PRTimeAny || q.TimeBasis == model.PRTimeClosed {
				s.note("time-basis", "Discovery searches PRs updated since the day before the window start; opening, merging, closing, and reopening each advance that timestamp.", "", 0)
			}
		}
		if err == nil {
			s.discoveryBounded = q.TimeBasis == model.PRTimeAny || q.TimeBasis == model.PRTimeClosed
			err = s.searchActivity(ctx, queries, q, entries, process)
		}
	} else {
		stop := func() bool { return q.MaxPRs > 0 && len(entries) >= q.MaxPRs }
		err = s.walkPRRepos(ctx, q.Scope, q.Repos, q.Org, func(repo string) error {
			_, e := s.listPRPagesSince(ctx, repo, "all", q.Since, process, stop)
			return e
		}, stop)
	}
	err = s.stop(err, "collect PR activity", "")
	if s.beforeWindow > 0 || s.discoveryBounded {
		parts := []string{}
		if s.beforeWindow > 0 {
			parts = append(parts, fmt.Sprintf("Skipped lifecycle history for %d record(s) last updated before the window start", s.beforeWindow))
		}
		if s.discoveryBounded {
			parts = append(parts, "Discovery did not read records last updated before the window start")
		}
		s.note("history-bounded", strings.Join(parts, "; ")+"; opening, merging, closing, and reopening each advance that timestamp.", "", 0)
	}
	for _, entry := range entries {
		result.PRs = append(result.PRs, entry)
	}
	slices.SortFunc(result.PRs, func(a, b model.PRActivityEntry) int { return comparePR(a.PR, b.PR) })
	s.finish()
	result.Count = len(result.PRs)
	result.Cost = s.cost()
	result.Coverage = s.coverage
	result.Truncated = !s.coverage.DiscoveryComplete || !s.coverage.EvidenceComplete
	result.Disclosures = s.disclosures
	return result, err
}
func validatePRQuery(q model.PRQuery, perPage int) error {
	if !q.Scope.Valid() || !slices.Contains([]model.PRState{model.PRStateAll, model.PRStateOpen, model.PRStateClosed, model.PRStateMerged}, q.State) || !slices.Contains([]model.PRTimeBasis{model.PRTimeAny, model.PRTimeCreated, model.PRTimeUpdated, model.PRTimeClosed, model.PRTimeMerged}, q.TimeBasis) {
		return fmt.Errorf("invalid resolved PR scope, state, or time basis; use config.ResolvePRs")
	}

	if q.Provider != model.ProviderGitHub || q.Since.IsZero() || q.Until.IsZero() {
		return fmt.Errorf("use config.ResolvePRs to supply a GitHub query with explicit window bounds")
	}
	draft, err := prDraftInput(q.Draft)
	if err != nil {
		return err
	}
	cfg := config.Default()
	cfg.PerPage = perPage
	_, err = cfg.ResolvePRs(config.PRRequest{Provider: string(q.Provider), Scope: string(q.Scope), Repos: q.Repos, Org: q.Org, Author: q.Author, Role: q.Role, State: string(q.State), TimeBasis: string(q.TimeBasis), Since: q.Since.Format(time.RFC3339Nano), Until: q.Until.Format(time.RFC3339Nano), Draft: draft, MaxPRs: &q.MaxPRs, MaxRequests: &q.MaxRequests}, q.Until)
	return err
}
func prDraftInput(draft model.PRDraftFilter) (*bool, error) {
	switch draft {
	case model.PRDraftAll:
		return nil, nil
	case model.PRDraftOnly:
		return new(true), nil
	case model.PRDraftExclude:
		return new(false), nil
	default:
		return nil, fmt.Errorf("invalid resolved draft filter")
	}
}
func comparePR(a, b model.PullRequest) int {
	if n := strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)); n != 0 {
		return n
	}
	return a.Number - b.Number
}
func (s *prSession) selectionNotes(scope model.Scope, repos []string, org string) {
	s.publicOnly = scope == model.ScopeSearch && len(repos) == 0 && org == ""
	method := "repository listing"
	if scope == model.ScopeSearch {
		method = "search index (at most 1,000 candidates per query and 4,000 matching repositories; inaccessible targets/index omissions cannot be enumerated)"
	}
	visibility := "credential-visible repositories"
	if scope == model.ScopeSearch && len(repos) == 0 && org == "" {
		visibility = "public repositories only"
	}
	s.note("visibility", method+"; "+visibility+".", "", 0)
}

// activitySearchQueries bounds the lifecycle bases below by updated_at, the
// prBeforeWindow invariant, so cost tracks PRs touched since the window start
// rather than the author's whole history. There is no upper updated bound: a
// PR changed after the window can still hold an in-window action (FR-023).
// Both date bounds keep a one-day margin for the qualifier's date granularity.
func activitySearchQueries(q model.PRQuery) ([]string, error) {
	base := "is:pr author:" + q.Author + " "
	since := q.Since.UTC().AddDate(0, 0, -1).Format("2006-01-02")
	until := q.Until.UTC().AddDate(0, 0, 1).Format("2006-01-02")
	if q.TimeBasis == model.PRTimeAny || q.TimeBasis == model.PRTimeClosed {
		base += "created:<=" + until + " updated:>=" + since
	} else {
		base += string(q.TimeBasis) + ":" + since + ".." + until
	}
	return prSearchChunks(base, q.Repos, q.Org)
}

// windowSearchQueries discovers org-scope activity, and author-less search
// bounded by an org or repos, so the cost follows the matching PRs rather than
// the number of repositories. Every qualifying action advances updated_at
// (see prBeforeWindow), so updated:>= bounds the any and closed bases; pruning
// repositories by push time would not, because closing or reopening is not a
// push. State and draft qualifiers only narrow candidates: prFilter still
// applies the authoritative check. Dates widen by a day to absorb the
// index's day granularity; the window is enforced on the returned records.
func windowSearchQueries(q model.PRQuery) ([]string, error) {
	base := "is:pr"
	if q.Author != "" {
		base += " author:" + q.Author
	}
	since := q.Since.UTC().AddDate(0, 0, -1).Format("2006-01-02")
	until := q.Until.UTC().AddDate(0, 0, 1).Format("2006-01-02")
	if q.TimeBasis == model.PRTimeAny || q.TimeBasis == model.PRTimeClosed {
		base += " created:<=" + until + " updated:>=" + since
	} else {
		base += " " + string(q.TimeBasis) + ":" + since + ".." + until
	}
	switch q.State {
	case model.PRStateOpen:
		base += " is:open"
	case model.PRStateMerged:
		base += " is:merged"
	case model.PRStateClosed:
		base += " is:closed is:unmerged"
	}
	switch q.Draft {
	case model.PRDraftOnly:
		base += " draft:true"
	case model.PRDraftExclude:
		base += " draft:false"
	}
	return prSearchChunks(base, q.Repos, q.Org)
}
func prSearchChunks(base string, repos []string, org string) ([]string, error) {
	if org != "" {
		base += " org:" + org
	}
	if len(repos) == 0 && org == "" {
		base += " is:public"
	}
	if len(base) > 256 {
		return nil, fmt.Errorf("search selectors exceed provider query length; shorten targets")
	}
	if len(repos) == 0 {
		return []string{base}, nil
	}
	out := []string{}
	chunk := base
	for _, repo := range repos {
		token := " repo:" + repo
		if len(base)+len(token) > 256 {
			return nil, fmt.Errorf("repository selector exceeds provider query length")
		}
		if len(chunk)+len(token) > 256 {
			out = append(out, chunk)
			chunk = base
		}
		chunk += token
	}
	return append(out, chunk), nil
}
func (s *prSession) searchPage(ctx context.Context, query string, page int) ([]model.PullRequest, int, error) {
	firstDisclosure := len(s.disclosures)
	defer func() {
		for n := firstDisclosure; n < len(s.disclosures); n++ {
			s.disclosures[n].Stream = query
		}
	}()

	var found *github.IssuesSearchResult
	var resp *github.Response
	perPage := s.client.perPage
	if (page-1)*perPage >= 1000 {
		s.discoveryGap("search-capped", "Search candidate ceiling reached.", "")
		return nil, 0, nil
	}
	err := s.do("discovery", func() error {
		var e error
		found, resp, e = s.client.gh.Search.Issues(ctx, query, &github.SearchOptions{Sort: "created", Order: "desc", ListOptions: github.ListOptions{Page: page, PerPage: perPage}})
		return e
	})
	if err != nil {
		kind := "provider-error"
		if errors.Is(err, apibudget.ErrBudgetExceeded) {
			kind = "request-budget"
		}
		s.discoveryGap(kind, "Search stream stopped: "+prErrorReason(err), "")
		return nil, 0, err
	}
	out := []model.PullRequest{}
	if found == nil {
		s.discoveryGap("search-incomplete", "Search returned no result envelope.", "")
		return out, 0, nil
	}
	if found.GetIncompleteResults() {
		s.discoveryGap("search-incomplete", "Provider search reported incomplete results.", "")
	}
	next := 0
	if resp != nil {
		next = resp.NextPage
	}
	if found.GetTotal() > 1000 || (next > 0 && (next-1)*s.client.perPage >= 1000) {
		s.discoveryGap("search-capped", "Search exposes at most 1,000 candidates.", "")
	}
	if next > 0 && (next-1)*s.client.perPage >= 1000 {
		next = 0
	}
	for index, raw := range found.Issues {
		if (page-1)*perPage+index >= 1000 {
			break
		}
		p, ok := fromPRIssue(raw)
		if !ok {
			s.gap("metadata-unavailable", "Search candidate lacks a valid PR identity.", "", 0)
			continue
		}
		if raw.GetState() == "closed" {
			s.closedIssues[prIdentity(p)] = true
		}
		if s.publicOnly && raw.Repository != nil && raw.Repository.GetPrivate() {
			s.privateRepos[strings.ToLower(p.Repo)] = true
			s.discoveryGap("provider-changed", "Private search candidate excluded by public-only selection.", p.Repo)
		}
		if s.publicOnly && s.privateRepos[strings.ToLower(p.Repo)] {
			continue
		}
		out = append(out, p)
	}
	sortPRPage(out)
	return out, next, nil
}
func sortPRPage(page []model.PullRequest) {
	slices.SortStableFunc(page, func(a, b model.PullRequest) int {
		if a.CreatedAt != nil && b.CreatedAt != nil {
			if n := b.CreatedAt.Compare(*a.CreatedAt); n != 0 {
				return n
			}
		}
		return comparePR(a, b)
	})
}
func (s *prSession) searchActivity(ctx context.Context, queries []string, q model.PRQuery, entries map[string]model.PRActivityEntry, process func([]model.PullRequest) error) error {
	for i, query := range queries {
		for page, n := 1, 0; ; n++ {
			if n >= maxPages {
				s.discoveryGap("pagination-limit", "Search pagination safety limit reached.", "")
				return nil
			}
			items, next, err := s.searchPage(ctx, query, page)
			if err != nil {
				return err
			}
			if err = process(items); err != nil {
				return err
			}
			if q.MaxPRs > 0 && len(entries) >= q.MaxPRs {
				if next != 0 || i < len(queries)-1 {
					s.discoveryGap("result-limit", "PR result ceiling reached with unexamined discovery.", "")
				}
				return nil
			}
			if next == 0 {
				break
			}
			page = next
		}
	}
	return nil
}
func (s *prSession) activityPage(ctx context.Context, q model.PRQuery, page []model.PullRequest, entries map[string]model.PRActivityEntry, seen map[string]bool) error {
	candidates := []model.PullRequest{}
	for _, p := range page {
		if !prTargetMatch(p.Repo, q.Repos, q.Org) {
			continue
		}
		id := prIdentity(p)
		if seen[id] {
			continue
		}
		seen[id] = true
		if prBeforeWindow(p, q) {
			s.beforeWindow++
			continue
		}
		if prClosedBeforeWindow(p, q) {
			continue
		}
		match, known := prFilter(p, q)
		if known && !match {
			continue
		}
		s.missingMetadata(p)
		candidates = append(candidates, p)
	}
	// Candidates are admitted in page order, the discovery order, whether their
	// match comes from the record or from lifecycle history, so the max_prs cap
	// keeps the same records whatever the page size. Once a history read fails
	// no further reads are issued, but later candidates still keep the matches
	// their own record proves, marked incomplete.
	var stopped error
	for _, p := range candidates {
		id := prIdentity(p)
		_, retained := entries[id]
		if q.MaxPRs > 0 && len(entries) >= q.MaxPRs && !retained {
			s.discoveryGap("result-limit", "PR ceiling leaves candidates unevaluated.", p.Repo)
			continue
		}
		matches := selectedPRMatches(recordPRMatches(p), q)
		complete := true
		var err error
		if prHistoryNeeded(p, q) {
			if stopped != nil {
				if match, _ := prFilter(p, q); match && len(matches) > 0 {
					s.admitActivity(q, entries, model.PRActivityEntry{PR: p, Matches: matches, MatchesComplete: false})
				}
				continue
			}
			p, matches, complete, err = s.history(ctx, p, q)
		}
		match, known := prFilter(p, q)
		if !known {
			prMissingMatch(s, p)
			complete = false
		}
		if p.CreatedAt == nil && (q.TimeBasis == model.PRTimeAny || q.TimeBasis == model.PRTimeCreated) {
			prMissingMatch(s, p)
			complete = false
		}
		if p.UpdatedAt == nil && q.TimeBasis == model.PRTimeUpdated {
			prMissingMatch(s, p)
			complete = false
		}
		if match && len(matches) > 0 {
			s.admitActivity(q, entries, model.PRActivityEntry{PR: p, Matches: matches, MatchesComplete: complete})
		} else {
			delete(entries, id)
		}
		if err != nil {
			stopped = err
		}
	}
	return stopped
}
func (s *prSession) admitActivity(q model.PRQuery, entries map[string]model.PRActivityEntry, entry model.PRActivityEntry) {
	id := prIdentity(entry.PR)
	_, exists := entries[id]
	if !exists && q.MaxPRs > 0 && len(entries) >= q.MaxPRs {
		s.discoveryGap("result-limit", "PR result ceiling reached.", entry.PR.Repo)
		return
	}
	entries[id] = entry
}

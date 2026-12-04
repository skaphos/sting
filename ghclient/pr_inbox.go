// SPDX-License-Identifier: MIT
package ghclient

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/skaphos/sting/config"
	"github.com/skaphos/sting/model"
)

// prInboxStream is one relationship search. The qualifier that produced a hit
// is the evidence for that relationship, so no repository listing is needed.
type prInboxStream struct {
	role             model.PRRelationship
	query            string
	page, iterations int
	done, lossy      bool
}

// inboxCandidate accumulates the facts learned about one PR. Facts only ever
// accumulate, and the outcome is derived from the whole set (outcome), so the
// order in which search pages and record reads arrive does not change it.
//
// Facts from search hits (each stream's qualifier, plus the hit's payload):
//   - search: relationships proven by search (author:, assignee:, and the direct
//     user-review-requested:@me stream; payload author/assignees add to it).
//   - broad: a broad review-requested: hit, which also matches team requests,
//     so it is only a candidate until the PR record is read.
//   - searchUnselected: a hit showed the PR outside the open-PR selection:
//     closed (including a closed hit whose merge status, and so exact state,
//     search leaves unknown) or outside the draft filter.
//
// Facts from the PR record (read at most once, only for broad candidates):
//   - excluded: the record shows the PR closed or outside the draft filter.
//   - record: the record otherwise, with author, assignees, requested reviewers
//     and requested teams each either present (authoritative) or omitted.
//   - a private base repository in a public-only inbox excludes the repository.
//
// Outcome, per PR:
//   - Excluded entirely, final, and blocking all later evidence: a private
//     repository (public-only), a record showing it unselected, or (with no
//     record) a search hit showing it unselected. When another search hit had
//     shown the same PR selected, the conflict is disclosed as provider-changed.
//   - Otherwise each relationship is decided separately. A field the record
//     carries decides it, and contradicting search proof is disclosed as
//     provider-changed. A field the record omits falls back to search proof.
//     A broad review hit with no record, or whose record omits requested
//     reviewers, is kept as an unconfirmed review request and disclosed.
//   - A broad review hit is explained by the record when the user is a
//     requested reviewer (direct) or teams are requested (team-only, not
//     personal). A record carrying both fields with neither contradicts the
//     hit and is disclosed as provider-changed; with teams omitted it is not.
//   - A disproved relationship (say, a team-only review request) removes only
//     that relationship: later author/assignee proof for a field the record
//     omitted still admits the PR. No relationships left means not personal.
//
// The PR ceiling is the one order-dependent rule: a hit that would add a new
// PR to a full inbox is refused and disclosed as result-limit.
type inboxCandidate struct {
	pr                      model.PullRequest
	search                  []model.PRRelationship
	broad, searchUnselected bool
	tried, excluded         bool
	record                  *model.PullRequest
}

type prInboxCollector struct {
	s     *prSession
	q     model.PRInboxQuery
	cands map[string]*inboxCandidate
	// direct is true when the review stream matches direct user requests only.
	// Otherwise review hits are broad candidates until the PR record confirms them.
	direct     bool
	exhaustive map[model.PRRelationship]bool
}

// CollectPRInbox gathers current personal work without an activity window.
func (c *Client) CollectPRInbox(ctx context.Context, q model.PRInboxQuery) (model.PRInboxResult, error) {
	if err := validatePRInbox(q, c.perPage); err != nil {
		return model.PRInboxResult{}, err
	}
	s, err := c.newPRSession(q.MaxRequests)
	if err != nil {
		return model.PRInboxResult{}, err
	}
	s.inbox = true
	result := model.PRInboxResult{SchemaVersion: model.PRInboxSchemaVersion, Workflow: "pr-inbox", Provider: model.ProviderGitHub, GeneratedAt: time.Now().UTC(), Query: q, PRs: []model.PRInboxEntry{}}
	// Every inbox scope is discovered through relationship search; repos and
	// org scopes only add repo:/org: qualifiers.
	s.selectionNotes(model.ScopeSearch, q.Repos, q.Org)
	if q.IdentitySource == "authenticated" {
		// Always ask the credential: a User carried over from an earlier result
		// may belong to another credential, while user-review-requested:@me
		// always answers for this one.
		q.User = ""
		var user *github.User
		err = s.do("identity", func() error { var e error; user, _, e = s.client.gh.Users.Get(ctx, ""); return e })
		if err == nil {
			if user == nil || user.GetLogin() == "" {
				err = fmt.Errorf("authenticated identity response lacks a login")
			} else {
				q.User = user.GetLogin()
				if e := validatePRInbox(q, c.perPage); e != nil {
					q.User = ""
					err = e
				}
			}
		}
		if err != nil {
			s.gap("identity-unresolved", "Unable to resolve the user; configure a dedicated GitHub credential or supply an explicit user.", "", 0)
		}
	}
	result.Query = q
	collector := &prInboxCollector{s: s, q: q, cands: map[string]*inboxCandidate{}, direct: q.IdentitySource == "authenticated", exhaustive: map[model.PRRelationship]bool{}}
	if err == nil {
		err = collector.search(ctx)
		if err == nil {
			err = collector.confirm(ctx)
		}
	}
	err = s.stop(err, "collect PR inbox", "")
	result.PRs = collector.finish()
	slices.SortFunc(result.PRs, func(a, b model.PRInboxEntry) int { return comparePR(a.PR, b.PR) })
	s.finish()
	result.Count = len(result.PRs)
	result.Coverage = s.coverage
	result.Cost = s.cost()
	result.Truncated = !s.coverage.DiscoveryComplete || !s.coverage.EvidenceComplete
	result.Disclosures = s.disclosures
	return result, err
}
func validatePRInbox(q model.PRInboxQuery, perPage int) error {
	if !q.Scope.Valid() || q.Provider != model.ProviderGitHub || q.State != model.PRStateOpen || !slices.Equal(q.Relationships, []model.PRRelationship{model.PRAuthored, model.PRAssigned, model.PRReviewRequested}) {
		return fmt.Errorf("use config.ResolvePRInbox to supply a GitHub open-PR union query")
	}
	if q.IdentitySource != "explicit" && q.IdentitySource != "authenticated" {
		return fmt.Errorf("invalid inbox identity source")
	}
	if q.IdentitySource == "explicit" && q.User == "" {
		return fmt.Errorf("explicit inbox identity requires a user")
	}
	draft, err := prDraftInput(q.Draft)
	if err != nil {
		return err
	}
	cfg := config.Default()
	cfg.PerPage = perPage
	_, err = cfg.ResolvePRInbox(config.PRInboxRequest{Provider: string(q.Provider), Scope: string(q.Scope), User: q.User, Repos: q.Repos, Org: q.Org, Draft: draft, MaxPRs: &q.MaxPRs, MaxRequests: &q.MaxRequests})
	return err
}
func (i *prInboxCollector) full() bool {
	if i.q.MaxPRs <= 0 {
		return false
	}
	n := 0
	for _, c := range i.cands {
		if i.keptNow(c) {
			n++
		}
	}
	return n >= i.q.MaxPRs
}
func inboxReasons(p model.PullRequest, user string) ([]model.PRRelationship, bool) {
	reasons := []model.PRRelationship{}
	if strings.EqualFold(p.Author, user) {
		reasons = append(reasons, model.PRAuthored)
	}
	if slices.ContainsFunc(p.Assignees, func(v string) bool { return strings.EqualFold(v, user) }) {
		reasons = append(reasons, model.PRAssigned)
	}
	if slices.ContainsFunc(p.RequestedReviewers, func(v string) bool { return strings.EqualFold(v, user) }) {
		reasons = append(reasons, model.PRReviewRequested)
	}
	return reasons, p.Author != "" && p.Assignees != nil && p.RequestedReviewers != nil
}

// orderedReasons returns the union of reason sets in the fixed relationship order.
func orderedReasons(sets ...[]model.PRRelationship) []model.PRRelationship {
	out := []model.PRRelationship{}
	for _, r := range []model.PRRelationship{model.PRAuthored, model.PRAssigned, model.PRReviewRequested} {
		if slices.ContainsFunc(sets, func(set []model.PRRelationship) bool { return slices.Contains(set, r) }) {
			out = append(out, r)
		}
	}
	return out
}
func (i *prInboxCollector) selected(p model.PullRequest) bool {
	return (p.State == nil || *p.State == model.PRStateOpen) && (i.q.Draft == model.PRDraftAll || p.Draft == nil || *p.Draft == (i.q.Draft == model.PRDraftOnly))
}

// outcome derives a candidate's result from its facts (see inboxCandidate).
// It reports the relationships, whether the review request is unconfirmed,
// whether the PR is kept, and whether it is excluded entirely.
func (i *prInboxCollector) outcome(c *inboxCandidate) (reasons []model.PRRelationship, pending, kept, excluded bool) {
	if c.excluded || i.private(c) || (c.record == nil && c.searchUnselected) {
		return nil, false, false, true
	}
	r := c.record
	out := []model.PRRelationship{}
	if r != nil && r.Author != "" {
		if strings.EqualFold(r.Author, i.q.User) {
			out = append(out, model.PRAuthored)
		}
	} else if slices.Contains(c.search, model.PRAuthored) {
		out = append(out, model.PRAuthored)
	}
	if r != nil && r.Assignees != nil {
		if slices.ContainsFunc(r.Assignees, func(v string) bool { return strings.EqualFold(v, i.q.User) }) {
			out = append(out, model.PRAssigned)
		}
	} else if slices.Contains(c.search, model.PRAssigned) {
		out = append(out, model.PRAssigned)
	}
	switch {
	case r != nil && r.RequestedReviewers != nil:
		if slices.ContainsFunc(r.RequestedReviewers, func(v string) bool { return strings.EqualFold(v, i.q.User) }) {
			out = append(out, model.PRReviewRequested)
		}
	case slices.Contains(c.search, model.PRReviewRequested):
		out = append(out, model.PRReviewRequested)
	case c.broad:
		out, pending = append(out, model.PRReviewRequested), true
	}
	return out, pending, len(out) > 0, false
}

// private reports whether public-only selection excludes the PR's repository.
func (i *prInboxCollector) private(c *inboxCandidate) bool {
	return i.s.publicOnly && i.s.privateRepos[strings.ToLower(c.pr.Repo)]
}

// contradicted reports whether the PR record disproves a relationship that
// search proved; only fields the record carries can do so.
func (i *prInboxCollector) contradicted(c *inboxCandidate) bool {
	r := c.record
	if r == nil {
		return false
	}
	user := func(v string) bool { return strings.EqualFold(v, i.q.User) }
	if slices.Contains(c.search, model.PRAuthored) && r.Author != "" && !strings.EqualFold(r.Author, i.q.User) {
		return true
	}
	if slices.Contains(c.search, model.PRAssigned) && r.Assignees != nil && !slices.ContainsFunc(r.Assignees, user) {
		return true
	}
	// A broad review hit is explained by a direct or a team request; a record
	// that carries both fields and shows neither leaves it unexplained.
	return c.broad && r.RequestedReviewers != nil && r.RequestedTeams != nil && len(r.RequestedTeams) == 0 && !slices.ContainsFunc(r.RequestedReviewers, user)
}

// hit records a search candidate's facts. The stream's qualifier proves its
// relationship; the payload's author and assignees can add the others. A broad
// review-requested hit (which also matches team requests) is a candidate until
// the PR record is read. It reports false when the candidate could not be
// evaluated, so the caller can stop treating its stream as proof that the
// relationship is absent elsewhere.
func (i *prInboxCollector) hit(p model.PullRequest, role model.PRRelationship) bool {
	id := prIdentity(p)
	c := i.cands[id]
	if c == nil {
		c = &inboxCandidate{pr: p}
	}
	// A closed hit without merge data has no exact state, but it is not open.
	if !i.selected(p) || (p.State == nil && i.s.closedIssues[id]) {
		c.searchUnselected = true
		i.cands[id] = c
		return true
	}
	if p.State == nil || (i.q.Draft != model.PRDraftAll && p.Draft == nil) {
		i.s.gap("reasons-incomplete", "Current state or draft selection is unverified.", p.Repo, p.Number)
		return false
	}
	payload, _ := inboxReasons(p, i.q.User)
	// Search payloads carry no requested reviewers; review proof is the stream's.
	payload = slices.DeleteFunc(payload, func(r model.PRRelationship) bool { return r == model.PRReviewRequested })
	next := *c
	if role == model.PRReviewRequested && !i.direct {
		next.broad = true
		next.search = orderedReasons(c.search, payload)
	} else {
		next.search = orderedReasons(c.search, payload, []model.PRRelationship{role})
	}
	if !i.keptNow(c) && i.keptNow(&next) && i.full() {
		i.s.discoveryGap("result-limit", "PR ceiling leaves matching personal work uncollected.", p.Repo)
		return true
	}
	*c = next
	i.cands[id] = c
	return true
}

func (i *prInboxCollector) keptNow(c *inboxCandidate) bool {
	_, _, kept, _ := i.outcome(c)
	return kept
}

// unconfirmed lists, in a stable order, broad review candidates whose PR record
// has not been requested yet and that are not already excluded.
func (i *prInboxCollector) unconfirmed() []string {
	ids := []string{}
	for id, c := range i.cands {
		if _, _, _, excluded := i.outcome(c); c.broad && !c.tried && c.record == nil && !excluded {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// makeRoom confirms broad review candidates once the PR ceiling is reached,
// so an unconfirmed (possibly team-only) hit does not stop discovery by itself.
func (i *prInboxCollector) makeRoom(ctx context.Context) error {
	if !i.full() || len(i.unconfirmed()) == 0 {
		return nil
	}
	return i.confirm(ctx)
}
func (i *prInboxCollector) changed(p model.PullRequest) {
	i.s.gap("provider-changed", "The PR record contradicts search evidence; no transactional snapshot is claimed.", p.Repo, p.Number)
}

// confirm reads each broad review candidate's PR record once to separate direct
// review requests from team-only ones. Cost scales with review hits, not with the
// open PRs of their repositories. A stop leaves the remaining candidates
// unconfirmed, and finish keeps them.
func (i *prInboxCollector) confirm(ctx context.Context) error {
	for _, id := range i.unconfirmed() {
		c := i.cands[id]
		if _, _, _, excluded := i.outcome(c); excluded {
			// An earlier read in this pass excluded its repository.
			continue
		}
		c.tried = true
		owner, name, _ := splitRepo(c.pr.Repo)
		var raw *github.PullRequest
		err := i.s.do("discovery", func() error {
			var e error
			raw, _, e = i.s.client.gh.PullRequests.Get(ctx, owner, name, c.pr.Number)
			return e
		})
		if err != nil {
			if reason, skip := skipRepoReason(err); skip {
				i.s.gap("reasons-incomplete", "PR record unreadable during review-request confirmation: "+reason+".", c.pr.Repo, c.pr.Number)
				continue
			}
			return &prFailure{op: "read PR " + c.pr.Repo, cause: err}
		}
		p, ok := fromPR(raw, c.pr.Repo)
		if !ok {
			i.s.gap("metadata-unavailable", "PR record has an invalid identity.", c.pr.Repo, c.pr.Number)
			continue
		}
		if i.s.publicOnly && raw.Base != nil && raw.Base.Repo != nil && raw.Base.Repo.GetPrivate() {
			// The whole repository is excluded, including its earlier hits.
			i.s.privateRepos[strings.ToLower(c.pr.Repo)] = true
			i.s.discoveryGap("provider-changed", "Repository is private during confirmation and is excluded by public-only selection.", p.Repo)
			continue
		}
		// A record that omits state or draft does not contradict the search hit,
		// which already established both; only an explicit mismatch does.
		// A field filled this way is no longer missing, so its marker goes too
		// (missing_fields and the metadata-unavailable disclosure derive from it).
		if p.State == nil && c.pr.State != nil {
			p.State = c.pr.State
			p.MissingFields = slices.DeleteFunc(p.MissingFields, func(f string) bool { return f == "state" })
		}
		if p.Draft == nil && c.pr.Draft != nil {
			p.Draft = c.pr.Draft
			p.MissingFields = slices.DeleteFunc(p.MissingFields, func(f string) bool { return f == "draft" })
		}
		if p.State == nil || !i.selected(p) {
			c.excluded = true
			i.changed(p)
			continue
		}
		c.record = &p
	}
	return nil
}

// finish derives every candidate's outcome and settles completeness. An
// unconfirmed review candidate is kept with its search reason rather than
// dropped, and disclosed as unconfirmed.
func (i *prInboxCollector) finish() []model.PRInboxEntry {
	ids := make([]string, 0, len(i.cands))
	for id := range i.cands {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := []model.PRInboxEntry{}
	for _, id := range ids {
		c := i.cands[id]
		reasons, pending, kept, excluded := i.outcome(c)
		if excluded {
			if c.record == nil && !c.excluded && c.searchUnselected && (len(c.search) > 0 || c.broad) && !i.private(c) {
				// Search showed the PR both selected and not: a provider change.
				i.changed(c.pr)
			}
			continue
		}
		p := c.pr
		if c.record != nil {
			p = *c.record
		}
		if i.contradicted(c) {
			i.changed(p)
		}
		if !kept {
			// Every relationship was disproved (for example a team-only request).
			continue
		}
		entry := model.PRInboxEntry{PR: p, Reasons: reasons}
		if c.record != nil && c.record.RequestedReviewers != nil {
			_, entry.ReasonsComplete = inboxReasons(p, i.q.User)
		} else {
			has := func(r model.PRRelationship) bool { return slices.Contains(reasons, r) }
			authored := has(model.PRAuthored) || p.Author != "" || i.exhaustive[model.PRAuthored]
			assigned := has(model.PRAssigned) || p.Assignees != nil || i.exhaustive[model.PRAssigned]
			review := !pending && (has(model.PRReviewRequested) || i.exhaustive[model.PRReviewRequested])
			entry.ReasonsComplete = authored && assigned && review
		}
		if pending {
			i.s.gap("reasons-incomplete", "Review request found by search was not confirmed as a direct request; it may be a team request.", p.Repo, p.Number)
		}
		if !entry.ReasonsComplete {
			i.s.gap("reasons-incomplete", "Personal relationships could not all be verified.", p.Repo, p.Number)
		}
		i.s.missingMetadata(p)
		out = append(out, entry)
	}
	return out
}
func (i *prInboxCollector) search(ctx context.Context) error {
	review := "review-requested:" + i.q.User
	if i.direct {
		// Documented to match only requests made directly to the credential's user.
		review = "user-review-requested:@me"
	}
	streams := []prInboxStream{}
	for _, s := range []struct {
		role      model.PRRelationship
		qualifier string
	}{{model.PRAuthored, "author:" + i.q.User}, {model.PRAssigned, "assignee:" + i.q.User}, {model.PRReviewRequested, review}} {
		queries, err := prSearchChunks("is:pr is:open "+s.qualifier, i.q.Repos, i.q.Org)
		if err != nil {
			return err
		}
		for _, query := range queries {
			streams = append(streams, prInboxStream{role: s.role, query: query, page: 1})
		}
	}
	defer func() {
		for _, role := range []model.PRRelationship{model.PRAuthored, model.PRAssigned, model.PRReviewRequested} {
			i.exhaustive[role] = !slices.ContainsFunc(streams, func(st prInboxStream) bool { return st.role == role && (!st.done || st.lossy) })
		}
	}()
	for {
		pending := false
		for n := range streams {
			st := &streams[n]
			if st.done {
				continue
			}
			pending = true
			if st.iterations >= maxPages {
				i.s.discoveryGap("pagination-limit", "Inbox search pagination safety limit reached.", "")
				return nil
			}
			st.iterations++
			first := len(i.s.disclosures)
			page, next, err := i.s.searchPage(ctx, st.query, st.page)
			if err != nil {
				return err
			}
			for _, d := range i.s.disclosures[first:] {
				if d.Kind == "search-capped" || d.Kind == "search-incomplete" || d.Kind == "metadata-unavailable" {
					st.lossy = true
				}
			}
			st.page = next
			st.done = next == 0
			// A confirmation stop must not discard the rest of this page: its hits
			// are still recorded (or disclosed at the ceiling) before returning.
			var stop error
			for _, p := range page {
				if !prTargetMatch(p.Repo, i.q.Repos, i.q.Org) {
					continue
				}
				if stop == nil && i.full() {
					if c := i.cands[prIdentity(p)]; c == nil || !i.keptNow(c) {
						stop = i.makeRoom(ctx)
					}
				}
				if !i.hit(p, st.role) {
					st.lossy = true
				}
			}
			if stop == nil {
				stop = i.makeRoom(ctx)
			}
			if stop != nil {
				return stop
			}
			if i.full() {
				if slices.ContainsFunc(streams, func(s prInboxStream) bool { return !s.done }) {
					i.s.discoveryGap("result-limit", "PR ceiling leaves relationship search streams unexamined.", "")
				}
				return nil
			}
		}
		if !pending {
			return nil
		}
	}
}

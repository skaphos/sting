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

type prInboxCollector struct {
	s       *prSession
	q       model.PRInboxQuery
	entries map[string]model.PRInboxEntry
	// direct is true when the review stream matches direct user requests only.
	// Otherwise review hits wait in pending until the PR record confirms them.
	direct    bool
	pending   map[string]bool
	confirmed map[string]bool
	// tried records candidates whose PR record was already requested, so a
	// confirmation pass never pays twice for the same review hit.
	tried map[string]bool
	// settled records candidates whose PR record was read and applied. The
	// record outranks any later search hit for the same PR.
	settled    map[string]bool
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
	collector := &prInboxCollector{s: s, q: q, entries: map[string]model.PRInboxEntry{}, direct: q.IdentitySource == "authenticated", pending: map[string]bool{}, confirmed: map[string]bool{}, tried: map[string]bool{}, settled: map[string]bool{}, exhaustive: map[model.PRRelationship]bool{}}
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
func (i *prInboxCollector) full() bool { return i.q.MaxPRs > 0 && len(i.entries) >= i.q.MaxPRs }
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

// hit admits a search candidate. The stream's qualifier proves its relationship;
// the payload's author and assignees can add the others. A broad review-requested
// hit (which also matches team requests) is held pending direct confirmation.
// It reports false when the candidate could not be evaluated, so the caller can
// stop treating its stream as proof that the relationship is absent elsewhere.
func (i *prInboxCollector) hit(p model.PullRequest, role model.PRRelationship) bool {
	id := prIdentity(p)
	if i.settled[id] {
		return i.afterRecord(id, role)
	}
	if !i.selected(p) {
		delete(i.entries, id)
		delete(i.pending, id)
		return true
	}
	if p.State == nil || (i.q.Draft != model.PRDraftAll && p.Draft == nil) {
		i.s.gap("reasons-incomplete", "Current state or draft selection is unverified.", p.Repo, p.Number)
		return false
	}
	payload, _ := inboxReasons(p, i.q.User)
	proven := []model.PRRelationship{role}
	pending := false
	if role == model.PRReviewRequested && !i.direct {
		proven, pending = nil, true
	}
	old, exists := i.entries[id]
	if !exists && i.full() {
		i.s.discoveryGap("result-limit", "PR ceiling leaves matching personal work uncollected.", p.Repo)
		return true
	}
	reasons := orderedReasons(old.Reasons, payload, proven)
	if exists {
		// Keep the first record; later streams add reasons, not fresher facts.
		p = old.PR
	}
	i.entries[id] = model.PRInboxEntry{PR: p, Reasons: reasons}
	if pending && !i.tried[id] {
		i.pending[id] = true
	}
	return true
}

// afterRecord applies a search hit that arrives after confirmation already read
// the PR record. A PR the record excluded stays excluded, and the hit adds its
// relationship only where the record omitted that field; the record's own
// answer (including on review requests) is not overridden by older search data.
func (i *prInboxCollector) afterRecord(id string, role model.PRRelationship) bool {
	entry, ok := i.entries[id]
	if !ok {
		return true
	}
	if (role == model.PRAuthored && entry.PR.Author == "") || (role == model.PRAssigned && entry.PR.Assignees == nil) {
		entry.Reasons = orderedReasons(entry.Reasons, []model.PRRelationship{role})
		i.entries[id] = entry
	}
	return true
}

// purgePrivate removes every collected entry from a repository that public-only
// selection has since learned is private, not just the hit that revealed it.
func (i *prInboxCollector) purgePrivate() {
	if !i.s.publicOnly {
		return
	}
	for id, entry := range i.entries {
		if i.s.privateRepos[strings.ToLower(entry.PR.Repo)] {
			delete(i.entries, id)
			delete(i.pending, id)
			delete(i.confirmed, id)
		}
	}
}

// makeRoom confirms pending review candidates once the PR ceiling is reached,
// so an unconfirmed (possibly team-only) hit does not stop discovery by itself.
func (i *prInboxCollector) makeRoom(ctx context.Context) error {
	if !i.full() {
		return nil
	}
	for id := range i.pending {
		if !i.tried[id] {
			return i.confirm(ctx)
		}
	}
	return nil
}
func (i *prInboxCollector) changed(p model.PullRequest) {
	i.s.gap("provider-changed", "The PR record contradicts search evidence; no transactional snapshot is claimed.", p.Repo, p.Number)
}

// confirm reads each pending review candidate once to separate direct review
// requests from team-only ones. Cost scales with review hits, not with the open
// PRs of their repositories. A stop leaves the remaining candidates in place.
func (i *prInboxCollector) confirm(ctx context.Context) error {
	ids := []string{}
	for id := range i.pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		entry, ok := i.entries[id]
		if !ok || !i.pending[id] || i.tried[id] {
			// Purged with a private repository, or already read once.
			continue
		}
		i.tried[id] = true
		owner, name, _ := splitRepo(entry.PR.Repo)
		var raw *github.PullRequest
		err := i.s.do("discovery", func() error {
			var e error
			raw, _, e = i.s.client.gh.PullRequests.Get(ctx, owner, name, entry.PR.Number)
			return e
		})
		if err != nil {
			if reason, skip := skipRepoReason(err); skip {
				i.s.gap("reasons-incomplete", "PR record unreadable during review-request confirmation: "+reason+".", entry.PR.Repo, entry.PR.Number)
				continue
			}
			return &prFailure{op: "read PR " + entry.PR.Repo, cause: err}
		}
		p, ok := fromPR(raw, entry.PR.Repo)
		if !ok {
			i.s.gap("metadata-unavailable", "PR record has an invalid identity.", entry.PR.Repo, entry.PR.Number)
			continue
		}
		delete(i.pending, id)
		i.settled[id] = true
		if i.s.publicOnly && raw.Base != nil && raw.Base.Repo != nil && raw.Base.Repo.GetPrivate() {
			i.s.discoveryGap("provider-changed", "Repository is private during confirmation and is excluded by public-only selection.", p.Repo)
			// The whole repository is excluded: drop its earlier hits too, and let
			// later searches and confirmations skip it.
			i.s.privateRepos[strings.ToLower(entry.PR.Repo)] = true
			i.purgePrivate()
			continue
		}
		// A record that omits state or draft does not contradict the search hit,
		// which already established both; only an explicit mismatch does.
		if p.State == nil {
			p.State = entry.PR.State
		}
		if p.Draft == nil {
			p.Draft = entry.PR.Draft
		}
		if p.State == nil || !i.selected(p) {
			i.changed(p)
			delete(i.entries, id)
			continue
		}
		// The PR record outranks search evidence for every field it carries.
		// A field it omits is not negative evidence, so search proof survives.
		record, complete := inboxReasons(p, i.q.User)
		kept := []model.PRRelationship{}
		if p.Author == "" && slices.Contains(entry.Reasons, model.PRAuthored) {
			kept = append(kept, model.PRAuthored)
		}
		if p.Assignees == nil && slices.Contains(entry.Reasons, model.PRAssigned) {
			kept = append(kept, model.PRAssigned)
		}
		reasons := orderedReasons(record, kept)
		if slices.ContainsFunc(entry.Reasons, func(r model.PRRelationship) bool { return !slices.Contains(reasons, r) }) {
			i.changed(p)
		}
		if p.RequestedReviewers == nil {
			// The record cannot confirm or disprove the review request: keep the
			// candidate pending so finish reports it as unconfirmed.
			i.pending[id] = true
			i.entries[id] = model.PRInboxEntry{PR: p, Reasons: reasons}
			continue
		}
		if len(reasons) == 0 {
			// A team-only or withdrawn request is not a personal relationship.
			delete(i.entries, id)
			continue
		}
		i.confirmed[id] = complete
		i.entries[id] = model.PRInboxEntry{PR: p, Reasons: reasons}
	}
	return nil
}

// finish settles completeness. An unconfirmed review candidate is kept with its
// search reason rather than dropped, and disclosed as unconfirmed.
func (i *prInboxCollector) finish() []model.PRInboxEntry {
	i.purgePrivate()
	out := []model.PRInboxEntry{}
	for id, entry := range i.entries {
		p := entry.PR
		if complete, ok := i.confirmed[id]; ok {
			entry.ReasonsComplete = complete
		} else {
			has := func(r model.PRRelationship) bool { return slices.Contains(entry.Reasons, r) }
			authored := has(model.PRAuthored) || p.Author != "" || i.exhaustive[model.PRAuthored]
			assigned := has(model.PRAssigned) || p.Assignees != nil || i.exhaustive[model.PRAssigned]
			review := !i.pending[id] && (has(model.PRReviewRequested) || i.exhaustive[model.PRReviewRequested])
			entry.ReasonsComplete = authored && assigned && review
		}
		if i.pending[id] {
			entry.Reasons = orderedReasons(entry.Reasons, []model.PRRelationship{model.PRReviewRequested})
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
			// The page may have revealed a private repository with earlier hits.
			i.purgePrivate()
			// A confirmation stop must not discard the rest of this page: its hits
			// are still admitted (or disclosed at the ceiling) before returning.
			var stop error
			for _, p := range page {
				if !prTargetMatch(p.Repo, i.q.Repos, i.q.Org) {
					continue
				}
				if _, exists := i.entries[prIdentity(p)]; !exists && stop == nil {
					stop = i.makeRoom(ctx)
					if i.s.publicOnly && i.s.privateRepos[strings.ToLower(p.Repo)] {
						// Confirmation just excluded this hit's repository.
						continue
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

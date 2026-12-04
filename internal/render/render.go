// SPDX-License-Identifier: MIT
// Package render serializes a query Result into the supported output formats.
package render

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/skaphos/sting/model"
)

// Format identifies an output encoding.
type Format string

const (
	FormatJSON     Format = "json"
	FormatMarkdown Format = "markdown"
)

// Parse normalizes a user-supplied format string, defaulting to Markdown.
func Parse(s string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "markdown", "md":
		return FormatMarkdown, nil
	case "json":
		return FormatJSON, nil
	default:
		return "", fmt.Errorf("unknown format %q (want markdown|json)", s)
	}
}

// Render encodes the result in the requested format.
func Render(r model.Result, f Format) (string, error) {
	switch f {
	case FormatJSON:
		return toJSON(r)
	case FormatMarkdown:
		return toMarkdown(r), nil
	default:
		return "", fmt.Errorf("unknown format %q", f)
	}
}

// Markdown renders r as Markdown. It never fails, so it is convenient for
// callers that always want the human-readable form.
func Markdown(r model.Result) string {
	return toMarkdown(r)
}

func toJSON(r model.Result) (string, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode json: %w", err)
	}
	return string(b), nil
}

// stoppedEarly reports whether an empty result is empty because gathering was
// cut short, as opposed to a completed query that found nothing. A disclosure
// that only states a bound on a completed query — dormant repositories an org
// scan did not look inside — is not a stop, so it must not turn "no commits
// found" into "no commits collected before the query stopped".
func stoppedEarly(r model.Result) bool {
	if r.Truncated {
		return true
	}
	for _, d := range r.Disclosures {
		if d.Kind != model.DisclosureDormantReposSkipped {
			return true
		}
	}
	return false
}

func toMarkdown(r model.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Commits by %s\n\n", codeSpan(r.Author))
	fmt.Fprintf(&b, "- **Window:** %s → %s\n",
		r.Since.UTC().Format("2006-01-02"), r.Until.UTC().Format("2006-01-02"))
	fmt.Fprintf(&b, "- **Scope:** %s\n", r.Scope)
	if r.WindowDateBasis != "" {
		fmt.Fprintf(&b, "- **Window date basis:** %s", r.WindowDateBasis)
		if r.WindowDateBasis == model.WindowDateBasisMixed {
			b.WriteString(" (repository listing: committer; open PRs: author)")
		}
		b.WriteString(". Commit dates below are author dates.\n")
	}
	fmt.Fprintf(&b, "- **Commits:** %d", r.Count)
	if r.Truncated {
		b.WriteString(" _(truncated)_")
	}
	b.WriteString("\n")
	writeSkipped(&b, r.Skipped)
	b.WriteString("\n")

	if r.Count == 0 {
		if stoppedEarly(r) {
			b.WriteString("_No commits were collected before the query stopped._\n\n")
		} else {
			b.WriteString("_No commits found in this window._\n\n")
		}
		writeResultCostAndDisclosures(&b, r)
		return b.String()
	}

	// A partial-detail disclosure counts its complete prefix in result order,
	// so regrouping would put commits without detail ahead of ones the
	// disclosure names as complete. List them in result order instead, each
	// labelled with its repository, so "the first k commits" are the first k
	// lines a reader sees.
	if hasDisclosureKind(r, model.DisclosureEnrichmentPartial) {
		b.WriteString("## Commits (result order)\n\n")
		for _, c := range r.Commits {
			writeCommit(&b, c, true)
		}
		b.WriteString("\n")
		writeResultCostAndDisclosures(&b, r)
		return b.String()
	}

	// Group by repository, repos and commits each newest-first.
	byRepo := map[string][]model.Commit{}
	for _, c := range r.Commits {
		byRepo[c.Repo] = append(byRepo[c.Repo], c)
	}
	repos := make([]string, 0, len(byRepo))
	for repo := range byRepo {
		repos = append(repos, repo)
	}
	sort.Strings(repos)

	for _, repo := range repos {
		commits := byRepo[repo]
		sort.SliceStable(commits, func(i, j int) bool {
			return commits[i].Date.After(commits[j].Date)
		})
		fmt.Fprintf(&b, "## %s\n\n", repo)
		for _, c := range commits {
			writeCommit(&b, c, false)
		}
		b.WriteString("\n")
	}
	writeResultCostAndDisclosures(&b, r)
	return b.String()
}

// hasDisclosureKind reports whether r carries a disclosure of the given kind.
func hasDisclosureKind(r model.Result, kind string) bool {
	for _, d := range r.Disclosures {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

// writeCommit writes one commit line and its file changes, prefixed with the
// repository when withRepo is set (the result-order listing has no repository
// headings).
func writeCommit(b *strings.Builder, c model.Commit, withRepo bool) {
	sha := c.SHA
	if len(sha) > 7 {
		sha = sha[:7]
	}
	b.WriteString("- ")
	if withRepo {
		fmt.Fprintf(b, "%s ", codeSpan(c.Repo))
	}
	fmt.Fprintf(b, "%s %s — %s",
		codeSpan(sha), c.Date.UTC().Format("2006-01-02"), c.Summary())
	if !c.CommitterDate.IsZero() && !c.CommitterDate.Equal(c.Date) {
		fmt.Fprintf(b, " [committed: %s]", c.CommitterDate.UTC().Format("2006-01-02T15:04:05Z"))
	}
	if c.WindowDateBasis != "" {
		fmt.Fprintf(b, " [window: %s date]", c.WindowDateBasis)
	}
	// Flag commits discovered on an open PR branch: they are unmerged
	// evidence, so the source matters for an auditor reading the report.
	if strings.HasPrefix(c.Source, "pull/") {
		fmt.Fprintf(b, " [%s]", c.Source)
	}
	if c.Additions != 0 || c.Deletions != 0 {
		fmt.Fprintf(b, " (+%d/-%d", c.Additions, c.Deletions)
		if c.Changes != 0 {
			fmt.Fprintf(b, ", %d lines", c.Changes)
		}
		b.WriteString(")")
	}
	b.WriteString("\n")
	for _, f := range c.Files {
		writeFileChange(b, f)
	}
}

func writeResultCostAndDisclosures(b *strings.Builder, r model.Result) {
	if r.Cost == (model.CostReport{}) && len(r.Disclosures) == 0 {
		return
	}
	b.WriteString("## Cost\n\n")
	if r.Cost.Ceiling > 0 {
		fmt.Fprintf(b, "- **Provider requests:** %d of %d\n", r.Cost.Consumed, r.Cost.Ceiling)
	} else {
		fmt.Fprintf(b, "- **Provider requests:** %d (uncapped)\n", r.Cost.Consumed)
	}
	if len(r.Disclosures) == 0 {
		return
	}
	b.WriteString("\n## Disclosures\n\n")
	for _, d := range r.Disclosures {
		fmt.Fprintf(b, "- **%s:** %s", d.Kind, d.Reason)
		if d.NextAction != "" {
			fmt.Fprintf(b, " Next action: %s", d.NextAction)
		}
		b.WriteString("\n")
	}
}

// writeSkipped notes any repositories an org scan skipped, so a partial result
// is visibly partial rather than silently short. It writes nothing when none
// were skipped.
func writeSkipped(b *strings.Builder, skipped []model.SkippedRepo) {
	if len(skipped) == 0 {
		return
	}
	fmt.Fprintf(b, "- **Skipped:** %d repo(s) could not be read\n", len(skipped))
	sorted := make([]model.SkippedRepo, len(skipped))
	copy(sorted, skipped)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Repo < sorted[j].Repo })
	for _, s := range sorted {
		fmt.Fprintf(b, "  - %s — %s\n", codeSpan(s.Repo), s.Reason)
	}
}

func writeFileChange(b *strings.Builder, f model.File) {
	path := f.Path
	if f.PreviousPath != "" {
		path = f.PreviousPath + " -> " + f.Path
	}
	fmt.Fprintf(b, "  - %s", codeSpan(path))
	if f.Status != "" {
		fmt.Fprintf(b, " %s", f.Status)
	}
	if f.Additions != 0 || f.Deletions != 0 {
		fmt.Fprintf(b, " (+%d/-%d", f.Additions, f.Deletions)
		if f.Changes != 0 {
			fmt.Fprintf(b, ", %d lines", f.Changes)
		}
		b.WriteString(")")
	}
	if f.PatchTruncated && f.Patch == "" {
		b.WriteString(" _(diff truncated)_")
	}
	b.WriteString("\n")
	if f.Patch != "" {
		// The patch is untrusted commit content fed to an LLM agent as
		// evidence, so it must not be able to break out of this fenced code
		// block: a fence marker of exactly 3 backticks embedded in the patch
		// (which, after indenting, would line up with our own fence) would
		// otherwise close the block early and let the rest of the patch
		// render as live Markdown. Use a fence longer than the longest
		// backtick run actually present in the patch so no line inside it
		// can ever match or exceed the fence length.
		fence := codeFence(f.Patch)
		fmt.Fprintf(b, "\n    %sdiff\n", fence)
		indented := "    " + strings.ReplaceAll(f.Patch, "\n", "\n    ")
		b.WriteString(indented)
		if !strings.HasSuffix(f.Patch, "\n") {
			b.WriteString("\n")
		}
		if f.PatchTruncated {
			b.WriteString("    # diff truncated\n")
		}
		fmt.Fprintf(b, "    %s\n", fence)
	}
}

// codeSpan wraps s as a CommonMark inline code span, safe against s
// containing backticks: the delimiter uses one more backtick than the
// longest backtick run in s, and a padding space is added when s itself
// starts or ends with a backtick so the delimiter can't fuse with it.
func codeSpan(s string) string {
	fence := strings.Repeat("`", longestBacktickRun(s)+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

// codeFence returns a fenced-code-block delimiter (backticks only, no
// language tag) long enough that no run of backticks inside body can match
// or exceed it, so body can never prematurely close the block it is about to
// be wrapped in.
func codeFence(body string) string {
	n := longestBacktickRun(body) + 1
	if n < 3 {
		n = 3
	}
	return strings.Repeat("`", n)
}

// longestBacktickRun returns the length of the longest run of consecutive
// backtick characters in s.
func longestBacktickRun(s string) int {
	longest, cur := 0, 0
	for _, r := range s {
		if r == '`' {
			cur++
			if cur > longest {
				longest = cur
			}
		} else {
			cur = 0
		}
	}
	return longest
}

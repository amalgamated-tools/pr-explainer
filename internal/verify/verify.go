// Package verify checks an explanation against the code without an LLM:
// every cite must point at real lines, every claim that needs evidence must
// keep some, and every changed file must be explained or listed as not
// explained.
package verify

import (
	"github.com/amalgamated-tools/pr-explainer/internal/agent"
	"github.com/amalgamated-tools/pr-explainer/internal/diff"
)

type Report struct {
	InvalidCites  int // cites dropped: missing file or out-of-range lines
	ClampedCites  int // cites whose end ran past the file and was trimmed
	Uncited       int // claims removed because no valid cite remained
	CoverageAdded int // changed files the model skipped, added to not_explained
}

// LineCounts maps side ("head"/"base") → path → number of lines.
type LineCounts map[string]map[string]int

// CitedPaths lists the distinct paths cited on each side.
func CitedPaths(ex *agent.Explanation) map[string][]string {
	seen := map[string]map[string]bool{"head": {}, "base": {}}
	out := map[string][]string{}
	for _, c := range ex.Claims() {
		for _, ct := range c.Cites {
			p, err := agent.CleanPath(ct.Path)
			if err != nil || seen[ct.Side][p] {
				continue
			}
			seen[ct.Side][p] = true
			out[ct.Side] = append(out[ct.Side], p)
		}
	}
	return out
}

// Check fixes the explanation in place and reports what it changed.
func Check(ex *agent.Explanation, files []diff.File, counts LineCounts) Report {
	var r Report

	changed := map[string]diff.File{}
	for _, f := range files {
		changed[f.Path] = f
	}

	// 1. File notes must be about files in the diff, once each.
	seenFile := map[string]bool{}
	var notes []agent.FileNote
	for _, f := range ex.Files {
		p, _ := agent.CleanPath(f.Path)
		if _, ok := changed[p]; !ok || seenFile[p] {
			continue
		}
		seenFile[p] = true
		f.Path = p
		notes = append(notes, f)
	}
	ex.Files = notes

	// 2. Cites must resolve to real lines.
	remove := map[string]string{}
	for _, c := range ex.Claims() {
		var valid []agent.Cite
		for _, ct := range c.Cites {
			p, err := agent.CleanPath(ct.Path)
			if err != nil {
				r.InvalidCites++
				continue
			}
			n, ok := counts[ct.Side][p]
			if !ok || ct.Start < 1 || ct.Start > n {
				r.InvalidCites++
				continue
			}
			ct.Path = p
			if ct.End > n {
				ct.End = n
				r.ClampedCites++
			}
			valid = append(valid, ct)
		}
		ex.SetCites(c.ID, valid)
		if c.Required && len(valid) == 0 {
			remove[c.ID] = "Its summary had no lines to back it up."
			r.Uncited++
		}
	}
	ex.Remove(remove)

	r.CoverageAdded = Coverage(ex, files)
	return r
}

// Coverage makes changed files = explained + not explained (+ noise). It
// drops not_explained entries for files outside the diff and returns how many
// skipped files it added.
func Coverage(ex *agent.Explanation, files []diff.File) int {
	changed := map[string]bool{}
	for _, f := range files {
		changed[f.Path] = true
	}
	accounted := map[string]bool{}
	for _, f := range ex.Files {
		accounted[f.Path] = true
	}
	var ne []agent.NotExplained
	for _, n := range ex.NotExplained {
		p, _ := agent.CleanPath(n.Path)
		if !changed[p] || accounted[p] {
			continue
		}
		accounted[p] = true
		n.Path = p
		ne = append(ne, n)
	}
	added := 0
	for _, f := range files {
		if f.Noise || accounted[f.Path] {
			continue
		}
		ne = append(ne, agent.NotExplained{Path: f.Path, Reason: "The explanation didn't cover this file."})
		accounted[f.Path] = true
		added++
	}
	ex.NotExplained = ne
	return added
}

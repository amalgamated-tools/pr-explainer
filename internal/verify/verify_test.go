package verify

import (
	"testing"

	"github.com/amalgamated-tools/pr-explainer/internal/agent"
	"github.com/amalgamated-tools/pr-explainer/internal/diff"
)

func TestCheck(t *testing.T) {
	files := []diff.File{
		{Path: "app/a.go", Status: "modified"},
		{Path: "app/b.go", Status: "modified"},
		{Path: "go.sum", Status: "modified", Noise: true},
		{Path: "app/gone.go", Status: "deleted"},
	}
	counts := LineCounts{
		"head": {"app/a.go": 100, "app/b.go": 20},
		"base": {"app/gone.go": 50},
	}
	ex := &agent.Explanation{
		NeedsJudgment: []agent.Claim{
			{Text: "valid", Cites: []agent.Cite{{Path: "./app/a.go", Side: "head", Start: 10, End: 12}}},
			{Text: "end past EOF", Cites: []agent.Cite{{Path: "app/b.go", Side: "head", Start: 18, End: 40}}},
			{Text: "start past EOF", Cites: []agent.Cite{{Path: "app/b.go", Side: "head", Start: 30, End: 31}}},
			{Text: "missing file", Cites: []agent.Cite{{Path: "nope.go", Side: "head", Start: 1, End: 1}}},
		},
		Decisions: []agent.Claim{
			{Text: "base cite", Cites: []agent.Cite{{Path: "app/gone.go", Side: "base", Start: 5, End: 9}}},
			{Text: "escape", Cites: []agent.Cite{{Path: "../../etc/passwd", Side: "head", Start: 1, End: 1}}},
		},
		AskedVsDone: []agent.AskedItem{
			{Requirement: "x", Status: "not_done"}, // no cites needed
			{Requirement: "y", Status: "done"},     // needs cites
		},
		Files: []agent.FileNote{
			{Path: "app/a.go", Summary: "s", Cites: []agent.Cite{{Path: "app/a.go", Side: "head", Start: 1, End: 2}}},
			{Path: "app/a.go", Summary: "duplicate"},
			{Path: "not/in/diff.go", Summary: "s", Cites: []agent.Cite{{Path: "app/a.go", Side: "head", Start: 1, End: 2}}},
			{Path: "app/b.go", Summary: "uncited"},
		},
	}
	ex.Normalize()
	r := Check(ex, files, counts)

	if len(ex.NeedsJudgment) != 2 || ex.NeedsJudgment[0].Text != "valid" || ex.NeedsJudgment[1].Text != "end past EOF" {
		t.Errorf("needs_judgment = %+v", ex.NeedsJudgment)
	}
	if ex.NeedsJudgment[0].Cites[0].Path != "app/a.go" {
		t.Errorf("path not cleaned: %q", ex.NeedsJudgment[0].Cites[0].Path)
	}
	if got := ex.NeedsJudgment[1].Cites[0].End; got != 20 {
		t.Errorf("end not clamped: %d", got)
	}
	if len(ex.Decisions) != 1 || ex.Decisions[0].Text != "base cite" {
		t.Errorf("decisions = %+v", ex.Decisions)
	}
	if ex.AskedVsDone[0].Status != "not_done" || ex.AskedVsDone[1].Status != "unverifiable" {
		t.Errorf("asked = %+v", ex.AskedVsDone)
	}
	if len(ex.Files) != 1 || ex.Files[0].Path != "app/a.go" {
		t.Errorf("files = %+v", ex.Files)
	}
	ne := map[string]bool{}
	for _, n := range ex.NotExplained {
		ne[n.Path] = true
	}
	if !ne["app/b.go"] || !ne["app/gone.go"] || ne["go.sum"] || len(ne) != 2 {
		t.Errorf("not_explained = %+v", ex.NotExplained)
	}
	// Normalize caps needs_judgment at 3, so "missing file" never reaches Check.
	want := Report{InvalidCites: 2, ClampedCites: 1, Uncited: 4, CoverageAdded: 1}
	if r != want {
		t.Errorf("report = %+v, want %+v", r, want)
	}
}

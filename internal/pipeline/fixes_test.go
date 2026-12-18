package pipeline

import (
	"slices"
	"testing"

	"github.com/amalgamated-tools/pr-explainer/internal/agent"
)

func TestApplyFixes(t *testing.T) {
	c := []agent.Cite{{Path: "a.go", Side: "head", Start: 1, End: 2}}
	c2 := []agent.Cite{{Path: "a.go", Side: "head", Start: 5, End: 6}}
	draft := &agent.Explanation{
		TLDR:        "t",
		Decisions:   []agent.Claim{{Text: "d0", Cites: c}, {Text: "d1", Cites: c}, {Text: "d2", Cites: c}},
		AskedVsDone: []agent.AskedItem{{Requirement: "r", Source: "#1", Status: "done", Note: "n", Cites: c}},
		Files:       []agent.FileNote{{Path: "a.go", Summary: "s", Cites: c}},
	}
	flags := []agent.Flag{{ID: "decisions[0]"}, {ID: "decisions[1]"}, {ID: "asked_vs_done[0]"}, {ID: "files[0]"}}
	fixes := []agent.Fix{
		{ID: "decisions[0]", Remove: true},
		{ID: "decisions[1]", Text: "d1 fixed", Cites: c2},
		{ID: "decisions[2]", Text: "unflagged, must be ignored", Cites: c2},
		{ID: "asked_vs_done[0]", Text: "only half", Status: "partial", Cites: c2},
		// files[0] has no fix: it must be dropped.
	}
	got, revised, dropped := applyFixes(draft, flags, fixes)

	if dropped != 2 {
		t.Errorf("dropped = %d, want 2", dropped)
	}
	if len(got.Decisions) != 2 || got.Decisions[0].Text != "d1 fixed" || got.Decisions[0].Cites[0].Start != 5 || got.Decisions[1].Text != "d2" {
		t.Errorf("decisions = %+v", got.Decisions)
	}
	if a := got.AskedVsDone[0]; a.Status != "partial" || a.Note != "only half" || a.Requirement != "r" {
		t.Errorf("asked = %+v", a)
	}
	if len(got.Files) != 0 || len(got.NotExplained) != 1 {
		t.Errorf("files = %+v, not_explained = %+v", got.Files, got.NotExplained)
	}
	if revised != 2 {
		t.Errorf("revised = %d, want 2", revised)
	}
	var marked []string
	for _, c := range got.Claims() {
		if c.Revised {
			marked = append(marked, c.ID)
		}
	}
	if want := []string{"decisions[0]", "asked_vs_done[0]"}; !slices.Equal(marked, want) {
		t.Errorf("revised claims = %v, want %v", marked, want)
	}
	if draft.Decisions[1].Text != "d1" || len(draft.Decisions) != 3 {
		t.Error("draft was modified")
	}
}

// Rewritten claims are tracked by identity, not text: two fixes with the
// same wording count twice, and an unflagged claim with that wording isn't
// picked up for the second critic pass.
func TestApplyFixesSameText(t *testing.T) {
	c := []agent.Cite{{Path: "a.go", Side: "head", Start: 1, End: 2}}
	draft := &agent.Explanation{Decisions: []agent.Claim{{Text: "same", Cites: c}, {Text: "x", Cites: c}, {Text: "y", Cites: c}}}
	flags := []agent.Flag{{ID: "decisions[1]"}, {ID: "decisions[2]"}}
	fixes := []agent.Fix{{ID: "decisions[1]", Text: "same", Cites: c}, {ID: "decisions[2]", Text: "same", Cites: c}}
	got, revised, _ := applyFixes(draft, flags, fixes)
	if revised != 2 {
		t.Errorf("revised = %d, want 2", revised)
	}
	var marked []string
	for _, cl := range got.Claims() {
		if cl.Revised {
			marked = append(marked, cl.ID)
		}
	}
	if want := []string{"decisions[1]", "decisions[2]"}; !slices.Equal(marked, want) {
		t.Errorf("revised claims = %v, want %v", marked, want)
	}
}

package pipeline

import (
	"testing"

	"github.com/amalgamated-tools/pr-explainer/internal/agent"
)

func TestUsableRevision(t *testing.T) {
	draft := &agent.Explanation{TLDR: "x", Unrequested: []agent.Claim{{Text: "a"}, {Text: "b"}, {Text: "c"}, {Text: "d"}}}
	if err := usableRevision(draft, &agent.Explanation{}); err == nil {
		t.Error("empty revision should be rejected")
	}
	if err := usableRevision(draft, &agent.Explanation{TLDR: "y", Unrequested: []agent.Claim{{Text: "a"}}}); err == nil {
		t.Error("revision keeping 1 of 4 claims should be rejected")
	}
	if err := usableRevision(draft, &agent.Explanation{TLDR: "y", Unrequested: []agent.Claim{{Text: "a"}, {Text: "b"}, {Text: "c"}}}); err != nil {
		t.Errorf("revision keeping 3 of 4 claims should pass: %v", err)
	}
}

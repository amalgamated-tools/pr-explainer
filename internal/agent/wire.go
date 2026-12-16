package agent

import (
	"fmt"
	"strconv"
	"strings"
)

// The model reads and writes a flat wire format: one list of items tagged
// by kind, with cites as "side:path:start-end" strings. A nested schema with
// a cite object per section compiles to a grammar the API rejects as too
// large; one item shape keeps structured outputs small.

type WireItem struct {
	Kind        string   `json:"kind"`
	Text        string   `json:"text"`
	Path        string   `json:"path"`
	Requirement string   `json:"requirement"`
	Source      string   `json:"source"`
	Status      string   `json:"status"`
	Cites       []string `json:"cites"`
}

type Wire struct {
	TLDR         string         `json:"tldr"`
	FlowBefore   string         `json:"flow_before"`
	FlowAfter    string         `json:"flow_after"`
	Items        []WireItem     `json:"items"`
	NotExplained []NotExplained `json:"not_explained"`
}

var wireKinds = []string{"needs_judgment", "users", "data", "release", "asked_vs_done", "unrequested", "decision", "file"}

// Schema is the strict JSON schema for structured outputs.
func Schema() map[string]any {
	str := map[string]any{"type": "string"}
	return obj(map[string]any{
		"tldr":        str,
		"flow_before": str,
		"flow_after":  str,
		"items": arr(obj(map[string]any{
			"kind":        map[string]any{"type": "string", "enum": wireKinds},
			"text":        str,
			"path":        str,
			"requirement": str,
			"source":      str,
			"status":      str,
			"cites":       map[string]any{"type": "array", "items": str},
		})),
		"not_explained": arr(obj(map[string]any{"path": str, "reason": str})),
	})
}

// ParseCite reads "head:path/to/file.go:12-20" (side optional, end optional).
func ParseCite(s string) (Cite, bool) {
	s = strings.TrimSpace(s)
	side := "head"
	for _, p := range []string{"head:", "base:"} {
		if strings.HasPrefix(s, p) {
			side, s = p[:4], s[len(p):]
		}
	}
	i := strings.LastIndex(s, ":")
	if i <= 0 {
		return Cite{}, false
	}
	path, rng := s[:i], strings.TrimPrefix(s[i+1:], "L")
	a, b, hasEnd := strings.Cut(rng, "-")
	start, err := strconv.Atoi(strings.TrimPrefix(a, "L"))
	if err != nil {
		return Cite{}, false
	}
	end := start
	if hasEnd {
		if end, err = strconv.Atoi(strings.TrimPrefix(b, "L")); err != nil {
			return Cite{}, false
		}
	}
	return Cite{Path: path, Side: side, Start: start, End: end}, true
}

func FormatCite(c Cite) string {
	side := c.Side
	if side == "" {
		side = "head"
	}
	return fmt.Sprintf("%s:%s:%d-%d", side, c.Path, c.Start, c.End)
}

// ToExplanation converts the wire format. Unparseable cites are dropped here;
// verify then removes claims left without evidence.
func (w Wire) ToExplanation() *Explanation {
	ex := &Explanation{TLDR: w.TLDR, Flow: Flow{Before: w.FlowBefore, After: w.FlowAfter}, NotExplained: w.NotExplained}
	for _, it := range w.Items {
		var cites []Cite
		for _, s := range it.Cites {
			if c, ok := ParseCite(s); ok {
				cites = append(cites, c)
			}
		}
		claim := Claim{Text: it.Text, Cites: cites}
		switch it.Kind {
		case "needs_judgment":
			ex.NeedsJudgment = append(ex.NeedsJudgment, claim)
		case "users":
			ex.Changes.Users = append(ex.Changes.Users, claim)
		case "data":
			ex.Changes.Data = append(ex.Changes.Data, claim)
		case "release":
			ex.Changes.Release = append(ex.Changes.Release, claim)
		case "unrequested":
			ex.Unrequested = append(ex.Unrequested, claim)
		case "decision":
			ex.Decisions = append(ex.Decisions, claim)
		case "asked_vs_done":
			ex.AskedVsDone = append(ex.AskedVsDone, AskedItem{Requirement: it.Requirement, Source: it.Source, Status: it.Status, Note: it.Text, Cites: cites})
		case "file":
			ex.Files = append(ex.Files, FileNote{Path: it.Path, Summary: it.Text, Cites: cites})
		}
	}
	return ex
}

// ToWire is the inverse, used to show the writer its own draft in the
// revise pass.
func (e *Explanation) ToWire() Wire {
	w := Wire{TLDR: e.TLDR, FlowBefore: e.Flow.Before, FlowAfter: e.Flow.After, NotExplained: e.NotExplained}
	cites := func(cs []Cite) []string {
		out := make([]string, len(cs))
		for i, c := range cs {
			out[i] = FormatCite(c)
		}
		return out
	}
	add := func(kind string, cs []Claim) {
		for _, c := range cs {
			w.Items = append(w.Items, WireItem{Kind: kind, Text: c.Text, Cites: cites(c.Cites)})
		}
	}
	add("needs_judgment", e.NeedsJudgment)
	add("users", e.Changes.Users)
	add("data", e.Changes.Data)
	add("release", e.Changes.Release)
	for _, a := range e.AskedVsDone {
		w.Items = append(w.Items, WireItem{Kind: "asked_vs_done", Text: a.Note, Requirement: a.Requirement, Source: a.Source, Status: a.Status, Cites: cites(a.Cites)})
	}
	add("unrequested", e.Unrequested)
	add("decision", e.Decisions)
	for _, f := range e.Files {
		w.Items = append(w.Items, WireItem{Kind: "file", Path: f.Path, Text: f.Summary, Cites: cites(f.Cites)})
	}
	return w
}

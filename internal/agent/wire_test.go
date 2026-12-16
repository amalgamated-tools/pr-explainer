package agent

import (
	"reflect"
	"testing"
)

func TestParseCite(t *testing.T) {
	cases := map[string]Cite{
		"head:app/a.go:12-20":   {Path: "app/a.go", Side: "head", Start: 12, End: 20},
		"base:app/a.go:5":       {Path: "app/a.go", Side: "base", Start: 5, End: 5},
		"app/a.go:L3-L4":        {Path: "app/a.go", Side: "head", Start: 3, End: 4},
		"head:dir:with:colon:7": {Path: "dir:with:colon", Side: "head", Start: 7, End: 7},
	}
	for in, want := range cases {
		got, ok := ParseCite(in)
		if !ok || got != want {
			t.Errorf("%q: got %+v %v, want %+v", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "app/a.go", "head:app/a.go:x-y", ":12"} {
		if _, ok := ParseCite(bad); ok {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestWireRoundTrip(t *testing.T) {
	c := []Cite{{Path: "a.go", Side: "head", Start: 1, End: 2}}
	ex := &Explanation{
		TLDR:          "t",
		NeedsJudgment: []Claim{{Text: "nj", Cites: c}},
		Changes:       Changes{Users: []Claim{{Text: "u", Cites: c}}, Data: []Claim{{Text: "d", Cites: c}}, Release: []Claim{{Text: "r", Cites: c}}},
		AskedVsDone:   []AskedItem{{Requirement: "req", Source: "#1", Status: "done", Note: "n", Cites: c}},
		Unrequested:   []Claim{{Text: "un", Cites: c}},
		Flow:          Flow{Before: "b", After: "a"},
		Decisions:     []Claim{{Text: "dec", Cites: c}},
		Files:         []FileNote{{Path: "a.go", Summary: "s", Cites: c}},
		NotExplained:  []NotExplained{{Path: "x", Reason: "y"}},
	}
	got := ex.ToWire().ToExplanation()
	if !reflect.DeepEqual(got, ex) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, ex)
	}
}

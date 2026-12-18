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

func TestBatches(t *testing.T) {
	for _, tc := range []struct {
		n, size int
		want    []int
	}{
		{0, 12, nil},
		{5, 12, []int{5}},
		{12, 12, []int{12}},
		{13, 12, []int{7, 6}},
		{55, 12, []int{11, 11, 11, 11, 11}},
	} {
		var got []int
		for _, b := range batches(make([]int, tc.n), tc.size) {
			got = append(got, len(b))
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("batches(%d, %d) = %v, want %v", tc.n, tc.size, got, tc.want)
		}
	}
}

func TestApplyBadID(t *testing.T) {
	ex := &Explanation{Decisions: []Claim{{Text: "a"}}}
	for _, id := range []string{"decisions[1]", "decisions[-1]", "nope[0]", "decisions", "decisions[x]"} {
		if ex.Apply(Fix{ID: id, Text: "z"}) {
			t.Errorf("Apply(%q) = true", id)
		}
	}
	if !ex.Apply(Fix{ID: "decisions[0]", Text: "z"}) || ex.Decisions[0].Text != "z" {
		t.Error("valid Apply failed")
	}
}

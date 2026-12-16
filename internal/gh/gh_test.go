package gh

import (
	"slices"
	"strings"
	"testing"
)

func TestMarkerRoundTrip(t *testing.T) {
	body := MarkerLine("abc123", "deadbeef") + "\n## Hello"
	sha, h, ok := ParseMarker(body)
	if !ok || sha != "abc123" || h != "deadbeef" {
		t.Fatalf("got %q %q %v", sha, h, ok)
	}
	if _, _, ok := ParseMarker("no marker"); ok {
		t.Fatal("expected no marker")
	}
}

func TestWithStatus(t *testing.T) {
	body := MarkerLine("a", "b") + "\n## Body"
	s1 := WithStatus(body, "> ⏳ updating\n")
	want := MarkerLine("a", "b") + "\n> ⏳ updating " + statusPrefix + "\n\n## Body"
	if s1 != want {
		t.Fatalf("status not inserted as its own quote block:\n%q\nwant\n%q", s1, want)
	}
	s2 := WithStatus(s1, "> ⏳ again")
	if strings.Count(s2, statusPrefix) != 1 || !strings.Contains(s2, "again") {
		t.Fatalf("status not replaced:\n%s", s2)
	}
	if WithStatus(s2, "") != body {
		t.Fatalf("status not removed:\n%s", WithStatus(s2, ""))
	}
	// Older comments put the marker first, followed by a blank line.
	legacy := MarkerLine("a", "b") + "\n" + statusPrefix + "> ⏳ old\n\n## Body"
	if got := WithStatus(legacy, ""); got != body {
		t.Fatalf("legacy status not removed:\n%q", got)
	}
	if got := WithStatus(legacy, "> new"); strings.Count(got, statusPrefix) != 1 || strings.Contains(got, "old") {
		t.Fatalf("legacy status not replaced:\n%q", got)
	}
}

func TestLinkedIssues(t *testing.T) {
	r := &Repo{Owner: "acme", Name: "app"}
	body := "Fixes #12. Related to #7 and https://github.com/acme/app/issues/30, see #12 again. Self #5. Other https://github.com/x/y/issues/99"
	got := r.LinkedIssues(body, 5)
	want := []int{12, 7, 30}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

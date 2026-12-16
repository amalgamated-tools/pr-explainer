package agent

import (
	"fmt"
	"slices"
	"strings"
)

// Cite points at lines in the head tree (side "head", the default) or in the
// merge base (side "base", for removed code).
type Cite struct {
	Path  string `json:"path"`
	Side  string `json:"side"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

type Claim struct {
	Text  string `json:"text"`
	Cites []Cite `json:"cites"`
}

type AskedItem struct {
	Requirement string `json:"requirement"`
	Source      string `json:"source"` // "#12", "PR description"
	Status      string `json:"status"` // done, partial, not_done, unverifiable
	Note        string `json:"note"`
	Cites       []Cite `json:"cites"`
}

type FileNote struct {
	Path    string `json:"path"`
	Summary string `json:"summary"`
	Cites   []Cite `json:"cites"`
}

type NotExplained struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type Changes struct {
	Users   []Claim `json:"users"`
	Data    []Claim `json:"data"`
	Release []Claim `json:"release"`
}

type Flow struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

type Explanation struct {
	TLDR          string         `json:"tldr"`
	NeedsJudgment []Claim        `json:"needs_judgment"`
	Changes       Changes        `json:"changes"`
	AskedVsDone   []AskedItem    `json:"asked_vs_done"`
	Unrequested   []Claim        `json:"unrequested"`
	Flow          Flow           `json:"flow"`
	Decisions     []Claim        `json:"decisions"`
	Files         []FileNote     `json:"files"`
	NotExplained  []NotExplained `json:"not_explained"`
}

// ClaimRef is a checkable statement with a stable ID, used by the critic
// and by verification to address claims across the explanation's sections.
type ClaimRef struct {
	ID    string
	Text  string
	Cites []Cite
	// Required: claims that must keep at least one valid cite to survive.
	// Asked-vs-done items marked not_done/unverifiable may legitimately have none.
	Required bool
}

// Claims lists every cited statement in the explanation.
func (e *Explanation) Claims() []ClaimRef {
	var out []ClaimRef
	add := func(section string, cs []Claim) {
		for i, c := range cs {
			out = append(out, ClaimRef{ID: fmt.Sprintf("%s[%d]", section, i), Text: c.Text, Cites: c.Cites, Required: true})
		}
	}
	add("needs_judgment", e.NeedsJudgment)
	add("changes.users", e.Changes.Users)
	add("changes.data", e.Changes.Data)
	add("changes.release", e.Changes.Release)
	add("unrequested", e.Unrequested)
	add("decisions", e.Decisions)
	for i, a := range e.AskedVsDone {
		text := fmt.Sprintf("Requirement (from %s): %q — status: %s. %s", a.Source, a.Requirement, a.Status, a.Note)
		req := a.Status == "done" || a.Status == "partial"
		out = append(out, ClaimRef{ID: fmt.Sprintf("asked_vs_done[%d]", i), Text: text, Cites: a.Cites, Required: req})
	}
	for i, f := range e.Files {
		out = append(out, ClaimRef{ID: fmt.Sprintf("files[%d]", i), Text: f.Path + ": " + f.Summary, Cites: f.Cites, Required: true})
	}
	return out
}

// SetCites replaces the cites of a claim by ID.
func (e *Explanation) SetCites(id string, cites []Cite) {
	e.walk(func(cid string, c *[]Cite) {
		if cid == id {
			*c = cites
		}
	})
}

func (e *Explanation) walk(fn func(id string, cites *[]Cite)) {
	claims := func(section string, cs []Claim) {
		for i := range cs {
			fn(fmt.Sprintf("%s[%d]", section, i), &cs[i].Cites)
		}
	}
	claims("needs_judgment", e.NeedsJudgment)
	claims("changes.users", e.Changes.Users)
	claims("changes.data", e.Changes.Data)
	claims("changes.release", e.Changes.Release)
	claims("unrequested", e.Unrequested)
	claims("decisions", e.Decisions)
	for i := range e.AskedVsDone {
		fn(fmt.Sprintf("asked_vs_done[%d]", i), &e.AskedVsDone[i].Cites)
	}
	for i := range e.Files {
		fn(fmt.Sprintf("files[%d]", i), &e.Files[i].Cites)
	}
}

// Remove drops claims by ID; the map value is the reason shown for removed
// file notes, which move to not_explained so coverage stays honest.
func (e *Explanation) Remove(ids map[string]string) {
	if len(ids) == 0 {
		return
	}
	filter := func(section string, cs []Claim) []Claim {
		var out []Claim
		for i, c := range cs {
			if _, drop := ids[fmt.Sprintf("%s[%d]", section, i)]; !drop {
				out = append(out, c)
			}
		}
		return out
	}
	e.NeedsJudgment = filter("needs_judgment", e.NeedsJudgment)
	e.Changes.Users = filter("changes.users", e.Changes.Users)
	e.Changes.Data = filter("changes.data", e.Changes.Data)
	e.Changes.Release = filter("changes.release", e.Changes.Release)
	e.Unrequested = filter("unrequested", e.Unrequested)
	e.Decisions = filter("decisions", e.Decisions)
	var asked []AskedItem
	for i, a := range e.AskedVsDone {
		if _, drop := ids[fmt.Sprintf("asked_vs_done[%d]", i)]; drop {
			// Keep the requirement visible, but stop asserting a verdict.
			draft := strings.ReplaceAll(a.Status, "_", " ")
			if a.Note != "" {
				draft += ": " + strings.TrimSuffix(a.Note, ".")
			}
			a.Status, a.Cites = "unverifiable", nil
			a.Note = fmt.Sprintf("The draft said %q, but the cited lines didn't show it.", draft)
		}
		asked = append(asked, a)
	}
	e.AskedVsDone = asked
	var files []FileNote
	for i, f := range e.Files {
		if reason, drop := ids[fmt.Sprintf("files[%d]", i)]; drop {
			e.NotExplained = append(e.NotExplained, NotExplained{Path: f.Path, Reason: reason})
			continue
		}
		files = append(files, f)
	}
	e.Files = files
}

// Normalize applies defaults and caps the model may not respect.
func (e *Explanation) Normalize() {
	if len(e.NeedsJudgment) > 3 {
		e.NeedsJudgment = e.NeedsJudgment[:3]
	}
	e.walk(func(_ string, cites *[]Cite) {
		for i := range *cites {
			c := &(*cites)[i]
			if c.Side != "base" {
				c.Side = "head"
			}
			if c.End < c.Start {
				c.End = c.Start
			}
		}
	})
	for i := range e.AskedVsDone {
		if !slices.Contains([]string{"done", "partial", "not_done", "unverifiable"}, e.AskedVsDone[i].Status) {
			e.AskedVsDone[i].Status = "unverifiable"
		}
	}
}

func obj(props map[string]any) map[string]any {
	req := make([]string, 0, len(props))
	for k := range props {
		req = append(req, k)
	}
	slices.Sort(req)
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}

func arr(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

// Package render turns an explanation into the PR comment.
package render

import (
	"fmt"
	"strings"

	"github.com/amalgamated-tools/pr-explainer/internal/agent"
	"github.com/amalgamated-tools/pr-explainer/internal/gh"
)

type Meta struct {
	Repo      string // owner/name
	HeadSHA   string
	BaseSHA   string // merge base
	DiffHash  string
	Skipped   []string // noise files
	Stats     Stats
	Models    string
	CostUSD   float64
	ToolCalls int
}

type Stats struct {
	Claims    int // claims sent to the critic
	Corrected int // flagged, then fixed by the revise pass
	Removed   int // dropped by code checks or a failed second critique
}

func Comment(ex *agent.Explanation, m Meta) string {
	var b strings.Builder
	b.WriteString(gh.MarkerLine(m.HeadSHA, m.DiffHash) + "\n")
	b.WriteString("## What this pull request does\n\n")
	fmt.Fprintf(&b, "> **TL;DR** %s\n\n", oneLine(ex.TLDR))

	if len(ex.NeedsJudgment) > 0 {
		b.WriteString("### Needs your judgment\n")
		for _, c := range ex.NeedsJudgment {
			fmt.Fprintf(&b, "- %s %s\n", c.Text, cites(m, c.Cites))
		}
		b.WriteString("\n")
	}

	if n := len(ex.Changes.Users) + len(ex.Changes.Data) + len(ex.Changes.Release); n > 0 {
		b.WriteString("### What changes\n")
		section(&b, m, "For users", ex.Changes.Users)
		section(&b, m, "For existing data", ex.Changes.Data)
		section(&b, m, "For the release", ex.Changes.Release)
	}

	if len(ex.AskedVsDone) > 0 {
		b.WriteString("### Asked vs. done\n| | Asked | Source | Notes |\n|---|---|---|---|\n")
		for _, a := range ex.AskedVsDone {
			fmt.Fprintf(&b, "| %s | %s | %s | %s %s |\n", statusIcon(a.Status), cell(a.Requirement), cell(a.Source), cell(a.Note), cites(m, a.Cites))
		}
		b.WriteString("\n")
	}

	if len(ex.Unrequested) > 0 {
		b.WriteString("### Not in the request\n")
		for _, c := range ex.Unrequested {
			fmt.Fprintf(&b, "- %s %s\n", c.Text, cites(m, c.Cites))
		}
		b.WriteString("\n")
	}

	if ex.Flow.Before != "" || ex.Flow.After != "" || len(ex.Decisions) > 0 {
		b.WriteString("### How it works\n")
		if ex.Flow.Before != "" {
			fmt.Fprintf(&b, "**Before:** %s\n\n", oneLine(ex.Flow.Before))
		}
		if ex.Flow.After != "" {
			fmt.Fprintf(&b, "**After:** %s\n\n", oneLine(ex.Flow.After))
		}
		if len(ex.Decisions) > 0 {
			b.WriteString("**Decisions**\n")
			for _, c := range ex.Decisions {
				fmt.Fprintf(&b, "- %s %s\n", c.Text, cites(m, c.Cites))
			}
			b.WriteString("\n")
		}
	}

	total := len(ex.Files) + len(ex.NotExplained) + len(m.Skipped)
	fmt.Fprintf(&b, "<details><summary><b>What's in the diff</b> (%d files)</summary>\n\n", total)
	for _, f := range ex.Files {
		fmt.Fprintf(&b, "- `%s`: %s %s\n", f.Path, f.Summary, cites(m, f.Cites))
	}
	if len(m.Skipped) > 0 {
		fmt.Fprintf(&b, "- Generated or vendored, not explained: %s\n", codeList(m.Skipped))
	}
	b.WriteString("\n</details>\n\n")

	if len(ex.NotExplained) > 0 {
		b.WriteString("### Not explained\n")
		for _, n := range ex.NotExplained {
			fmt.Fprintf(&b, "- `%s`: %s\n", n.Path, n.Reason)
		}
		b.WriteString("\n")
	}

	cost := ""
	if m.CostUSD >= 0 {
		cost = fmt.Sprintf("about $%.2f ", m.CostUSD)
	}
	fmt.Fprintf(&b, "---\n<sub>Explains `%s`. Checked %d claims against the code: %d corrected, %d removed. %d tool calls, %swith %s. Prototype; it doesn't review or approve.</sub>\n",
		short(m.HeadSHA), m.Stats.Claims, m.Stats.Corrected, m.Stats.Removed, m.ToolCalls, cost, m.Models)
	return b.String()
}

func section(b *strings.Builder, m Meta, title string, cs []agent.Claim) {
	if len(cs) == 0 {
		return
	}
	fmt.Fprintf(b, "**%s**\n", title)
	for _, c := range cs {
		fmt.Fprintf(b, "- %s %s\n", c.Text, cites(m, c.Cites))
	}
	b.WriteString("\n")
}

// maxLinks caps the links shown per claim; verification still uses all cites.
const maxLinks = 3

func cites(m Meta, cs []agent.Cite) string {
	var parts []string
	extra := 0
	if len(cs) > maxLinks {
		cs, extra = cs[:maxLinks], len(cs)-maxLinks
	}
	for _, c := range cs {
		sha, label := m.HeadSHA, ""
		if c.Side == "base" {
			sha, label = m.BaseSHA, "old "
		}
		name := c.Path[strings.LastIndex(c.Path, "/")+1:]
		lines := fmt.Sprintf("L%d", c.Start)
		anchor := fmt.Sprintf("#L%d", c.Start)
		if c.End > c.Start {
			lines = fmt.Sprintf("L%d-%d", c.Start, c.End)
			anchor = fmt.Sprintf("#L%d-L%d", c.Start, c.End)
		}
		parts = append(parts, fmt.Sprintf("[%s%s:%s](https://github.com/%s/blob/%s/%s%s)", label, name, lines, m.Repo, sha, c.Path, anchor))
	}
	if len(parts) == 0 {
		return ""
	}
	if extra > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", extra))
	}
	return "<sup>" + strings.Join(parts, " · ") + "</sup>"
}

func statusIcon(s string) string {
	switch s {
	case "done":
		return "✅ Done"
	case "partial":
		return "🟡 Partly"
	case "not_done":
		return "❌ Not done"
	default:
		return "❔ Can't tell"
	}
}

func codeList(ps []string) string {
	q := make([]string, len(ps))
	for i, p := range ps {
		q[i] = "`" + p + "`"
	}
	return strings.Join(q, ", ")
}

func cell(s string) string { return strings.ReplaceAll(oneLine(s), "|", `\|`) }

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Updating is the status line shown while a new run is pending.
func Updating(newSHA, oldSHA string) string {
	return fmt.Sprintf("> ⏳ Updating for `%s`. The text below explains `%s` and may be out of date.\n", short(newSHA), short(oldSHA))
}

// Reused is the status line when a new head has the same diff as before.
func Reused(newSHA, oldSHA string) string {
	return fmt.Sprintf("> ♻️ `%s` has the same changes as `%s`, so this explanation still applies.\n", short(newSHA), short(oldSHA))
}

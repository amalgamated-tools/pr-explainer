package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/amalgamated-tools/pr-explainer/internal/sandbox"
)

const (
	maxReadLines   = 400
	maxToolOutput  = 40_000
	toolExecTimout = 30 * time.Second
)

// toolSpec is a provider-neutral tool definition, shared by the Anthropic
// and OpenAI-style clients.
type toolSpec struct {
	Name     string
	Desc     string
	Props    map[string]any
	Required []string
}

func toolSpecs() []toolSpec {
	ref := map[string]any{"type": "string", "enum": []string{"head", "base"}, "description": "head = the PR's version (default); base = before the change"}
	return []toolSpec{
		{
			Name: "read_file",
			Desc: "Read a file from the head or base tree with line numbers. Returns at most 400 lines per call; pass start/end to page through larger files.",
			Props: map[string]any{
				"path":  map[string]any{"type": "string", "description": "Repository-relative path"},
				"ref":   ref,
				"start": map[string]any{"type": "integer", "description": "First line (default 1)"},
				"end":   map[string]any{"type": "integer", "description": "Last line (default start+399)"},
			},
			Required: []string{"path"},
		},
		{
			Name: "grep",
			Desc: "Search file contents with an extended regular expression (grep -E). Returns up to 80 matching lines as path:line:text.",
			Props: map[string]any{
				"pattern": map[string]any{"type": "string"},
				"ref":     ref,
				"path":    map[string]any{"type": "string", "description": "Directory or file to search (default: whole repo)"},
			},
			Required: []string{"pattern"},
		},
		{
			Name: "list_dir",
			Desc: "List files and directories two levels deep under a path.",
			Props: map[string]any{
				"path": map[string]any{"type": "string", "description": "Directory (default: repo root)"},
				"ref":  ref,
			},
		},
		{
			Name:     "get_issue",
			Desc:     "Fetch an issue or pull request in this repository by number: title, body, state and comments.",
			Props:    map[string]any{"number": map[string]any{"type": "integer"}},
			Required: []string{"number"},
		},
	}
}

func toolDefs() []anthropic.BetaToolUnionParam {
	specs := toolSpecs()
	out := make([]anthropic.BetaToolUnionParam, len(specs))
	for i, sp := range specs {
		out[i] = anthropic.BetaToolUnionParam{OfTool: &anthropic.BetaToolParam{
			Name:        sp.Name,
			Description: anthropic.String(sp.Desc),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: sp.Props, Required: sp.Required},
		}}
	}
	return out
}

type toolInput struct {
	Path    string `json:"path"`
	Ref     string `json:"ref"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Pattern string `json:"pattern"`
	Number  int    `json:"number"`
}

// runTool executes one tool call. Errors meant for the model come back as
// (text, true); only infrastructure failures return err.
func (e *Env) runTool(ctx context.Context, name string, raw json.RawMessage) (string, bool, error) {
	var in toolInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "invalid tool input: " + err.Error(), true, nil
	}
	root := sandbox.Head
	if in.Ref == "base" {
		root = sandbox.Base
	} else if in.Ref != "" && in.Ref != "head" {
		return `ref must be "head" or "base"`, true, nil
	}
	switch name {
	case "read_file":
		p, err := CleanPath(in.Path)
		if err != nil || p == "." {
			return "invalid path", true, nil
		}
		start, end := max(in.Start, 1), in.End
		if end <= 0 || end-start >= maxReadLines {
			end = start + maxReadLines - 1
		}
		cmd := fmt.Sprintf(`cd %s && f=%s; if [ ! -f "$f" ]; then echo "no such file: $f"; exit 3; fi; n=$(awk 'END{print NR}' "$f"); echo "$f ($n lines total, showing %d-%d)"; awk -v s=%d -v e=%d 'NR>=s && NR<=e {printf "%%6d | %%s\n", NR, substr($0,1,400)}' "$f"`,
			root, sandbox.Quote(p), start, end, start, end)
		return e.exec(ctx, cmd)
	case "grep":
		if in.Pattern == "" {
			return "pattern is required", true, nil
		}
		p, err := CleanPath(in.Path)
		if err != nil {
			return "invalid path", true, nil
		}
		cmd := fmt.Sprintf(`cd %s && grep -rnIE --exclude-dir=.git -- %s %s | cut -c1-300 | head -n 80; exit 0`, root, sandbox.Quote(in.Pattern), sandbox.Quote(p))
		out, isErr, err := e.exec(ctx, cmd)
		if err == nil && strings.TrimSpace(out) == "" {
			out = "no matches"
		}
		return out, isErr, err
	case "list_dir":
		p, err := CleanPath(in.Path)
		if err != nil {
			return "invalid path", true, nil
		}
		cmd := fmt.Sprintf(`cd %s && find %s -maxdepth 2 -not -path '*/.git' -not -path '*/.git/*' -not -path '*/node_modules/*' | sort | head -n 300`, root, sandbox.Quote(p))
		return e.exec(ctx, cmd)
	case "get_issue":
		if in.Number <= 0 {
			return "number is required", true, nil
		}
		txt, err := e.Repo.IssueText(ctx, in.Number, 8000)
		if err != nil {
			return fmt.Sprintf("could not fetch #%d: %v", in.Number, err), true, nil
		}
		return "<untrusted_issue>\n" + txt + "\n</untrusted_issue>", false, nil
	}
	return "unknown tool " + name, true, nil
}

func (e *Env) exec(ctx context.Context, cmd string) (string, bool, error) {
	out, code, err := e.Box.Run(ctx, cmd, toolExecTimout, maxToolOutput)
	if err != nil {
		return "", true, err
	}
	if code != 0 {
		return out, true, nil
	}
	return out, false, nil
}

// CleanPath turns a model-supplied path into a safe repo-relative one.
func CleanPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return ".", nil
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path escapes repo: %q", p)
	}
	return c, nil
}

// LineCounts returns the number of lines of each path in head or base
// (missing files are absent from the map).
func (e *Env) LineCounts(ctx context.Context, side string, paths []string) (map[string]int, error) {
	root := sandbox.Head
	if side == "base" {
		root = sandbox.Base
	}
	out := map[string]int{}
	if len(paths) == 0 {
		return out, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cd %s || exit 1\n", root)
	for _, p := range paths {
		fmt.Fprintf(&b, "f=%s; [ -f \"$f\" ] && printf '%%s\\t%%s\\n' \"$(awk 'END{print NR}' \"$f\")\" \"$f\"\n", sandbox.Quote(p))
	}
	b.WriteString("exit 0\n")
	res, code, err := e.Box.Run(ctx, b.String(), 60*time.Second, 1<<20)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("line counts: code=%d err=%v %s", code, err, res)
	}
	for _, line := range strings.Split(res, "\n") {
		n, p, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var cnt int
		fmt.Sscanf(n, "%d", &cnt)
		out[p] = cnt
	}
	return out, nil
}

func citeKey(c Cite) string { return fmt.Sprintf("%s:%s:%d-%d", c.Side, c.Path, c.Start, c.End) }

// Snippets fetches the text of each cite (capped per cite) in one exec.
func (e *Env) Snippets(ctx context.Context, cites []Cite, maxLines int) (map[string]string, error) {
	uniq := map[string]Cite{}
	for _, c := range cites {
		uniq[citeKey(c)] = c
	}
	keys := make([]string, 0, len(uniq))
	for k := range uniq {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]string{}
	if len(keys) == 0 {
		return out, nil
	}
	const sep = "\x1e"
	var b strings.Builder
	for _, k := range keys {
		c := uniq[k]
		root := sandbox.Head
		if c.Side == "base" {
			root = sandbox.Base
		}
		end := min(c.End, c.Start+maxLines-1)
		fmt.Fprintf(&b, "printf '%s%%s\\n' %s; awk -v s=%d -v e=%d 'NR>=s && NR<=e {printf \"%%6d | %%s\\n\", NR, substr($0,1,300)}' %s/%s 2>/dev/null\n",
			sep, sandbox.Quote(k), c.Start, end, root, sandbox.Quote(c.Path))
		if end < c.End {
			fmt.Fprintf(&b, "echo '   ... (%d more lines)'\n", c.End-end)
		}
	}
	res, code, err := e.Box.Run(ctx, b.String(), 60*time.Second, 2<<20)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("snippets: code=%d err=%v", code, err)
	}
	for _, chunk := range strings.Split(res, sep)[1:] {
		k, body, _ := strings.Cut(chunk, "\n")
		out[k] = body
	}
	return out, nil
}

// Package diff parses unified diffs, labels every line with its head (H) or
// base (B) line number so the model has exact coordinates, filters noise
// files, and hashes the change for the reuse cache.
package diff

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

type LineKind byte

const (
	Context LineKind = ' '
	Added   LineKind = '+'
	Removed LineKind = '-'
)

type Line struct {
	Kind LineKind
	Old  int // base line number (0 for added lines)
	New  int // head line number (0 for removed lines)
	Text string
}

type Hunk struct {
	Header string
	Lines  []Line
}

type File struct {
	OldPath string
	Path    string // head path; for deleted files, the old path
	Status  string // added, deleted, modified, renamed
	Binary  bool
	Noise   bool // lockfile, generated, vendored, minified
	Hunks   []Hunk
}

func (f File) Additions() (n int) {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind == Added {
				n++
			}
		}
	}
	return
}

func (f File) Deletions() (n int) {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind == Removed {
				n++
			}
		}
	}
	return
}

var hunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// Parse reads a git unified diff (as returned by GitHub with Accept: diff).
func Parse(raw string) ([]File, error) {
	var files []File
	var cur *File
	var hunk *Hunk
	oldNo, newNo := 0, 0

	flushHunk := func() {
		if cur != nil && hunk != nil {
			cur.Hunks = append(cur.Hunks, *hunk)
		}
		hunk = nil
	}
	flushFile := func() {
		flushHunk()
		if cur != nil {
			if cur.Path == "" {
				cur.Path = cur.OldPath
			}
			if cur.Status == "" {
				cur.Status = "modified"
			}
			cur.Noise = IsNoise(cur.Path)
			files = append(files, *cur)
		}
		cur = nil
	}

	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flushFile()
			cur = &File{}
			// "diff --git a/x b/y": a fallback when ---/+++ are absent (binary, pure rename).
			if a, b, ok := splitGitHeader(strings.TrimPrefix(line, "diff --git ")); ok {
				cur.OldPath, cur.Path = a, b
			}
		case cur == nil:
			continue
		case hunk == nil && strings.HasPrefix(line, "new file mode"):
			cur.Status = "added"
		case hunk == nil && strings.HasPrefix(line, "deleted file mode"):
			cur.Status = "deleted"
		case hunk == nil && strings.HasPrefix(line, "rename from "):
			cur.OldPath = strings.TrimPrefix(line, "rename from ")
			cur.Status = "renamed"
		case hunk == nil && strings.HasPrefix(line, "rename to "):
			cur.Path = strings.TrimPrefix(line, "rename to ")
			cur.Status = "renamed"
		case hunk == nil && strings.HasPrefix(line, "Binary files "):
			cur.Binary = true
		case hunk == nil && strings.HasPrefix(line, "--- "):
			if p := strings.TrimPrefix(line, "--- "); p != "/dev/null" {
				cur.OldPath = strings.TrimPrefix(p, "a/")
			}
		case hunk == nil && strings.HasPrefix(line, "+++ "):
			if p := strings.TrimPrefix(line, "+++ "); p != "/dev/null" {
				cur.Path = strings.TrimPrefix(p, "b/")
			} else {
				cur.Path = cur.OldPath
			}
		case strings.HasPrefix(line, "@@"):
			flushHunk()
			m := hunkRe.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("bad hunk header %q", line)
			}
			oldNo, _ = strconv.Atoi(m[1])
			newNo, _ = strconv.Atoi(m[3])
			hunk = &Hunk{Header: line}
		case hunk != nil && len(line) > 0 && (line[0] == '+' || line[0] == '-' || line[0] == ' '):
			l := Line{Kind: LineKind(line[0]), Text: line[1:]}
			switch l.Kind {
			case Added:
				l.New = newNo
				newNo++
			case Removed:
				l.Old = oldNo
				oldNo++
			default:
				l.Old, l.New = oldNo, newNo
				oldNo++
				newNo++
			}
			hunk.Lines = append(hunk.Lines, l)
		case hunk != nil && line == "":
			// Some tools strip the leading space of empty context lines.
			hunk.Lines = append(hunk.Lines, Line{Kind: Context, Old: oldNo, New: newNo})
			oldNo++
			newNo++
		default:
			// "\ No newline at end of file", index lines, mode lines: ignore.
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flushFile()
	return files, nil
}

func splitGitHeader(s string) (string, string, bool) {
	// Works for paths without " b/" inside them, which is good enough here.
	i := strings.Index(s, " b/")
	if !strings.HasPrefix(s, "a/") || i < 0 {
		return "", "", false
	}
	return s[2:i], s[i+3:], true
}

var noiseNames = map[string]bool{
	"package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "bun.lockb": true, "bun.lock": true,
	"go.sum": true, "Cargo.lock": true, "Gemfile.lock": true, "poetry.lock": true, "uv.lock": true,
	"composer.lock": true, "Pipfile.lock": true, "mix.lock": true, "pubspec.lock": true, "flake.lock": true,
}

var noiseDirs = []string{"vendor/", "node_modules/", "dist/", "build/", "third_party/", "__snapshots__/", ".yarn/"}

// IsNoise reports files whose diffs are machine-made: lockfiles, vendored or
// built output, minified bundles, snapshots, generated code.
func IsNoise(p string) bool {
	base := path.Base(p)
	if noiseNames[base] {
		return true
	}
	for _, d := range noiseDirs {
		if strings.HasPrefix(p, d) || strings.Contains(p, "/"+d) {
			return true
		}
	}
	for _, suf := range []string{".min.js", ".min.css", ".map", ".snap", ".pb.go", "_pb2.py", ".gen.go", "_generated.go", ".generated.ts"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	return false
}

// Annotate renders the explainable files with explicit coordinates:
//
//	H12 + added line        (head line 12)
//	H13   context line      (head line 13)
//	B40 - removed line      (base line 40)
//
// maxFileChars caps a single file's rendering; the model is told to use
// read_file for the rest.
func Annotate(files []File, maxFileChars int) string {
	var b strings.Builder
	for _, f := range files {
		if f.Noise {
			continue
		}
		fmt.Fprintf(&b, "### %s (%s", f.Path, f.Status)
		if f.Status == "renamed" {
			fmt.Fprintf(&b, " from %s", f.OldPath)
		}
		fmt.Fprintf(&b, ", +%d -%d)\n", f.Additions(), f.Deletions())
		if f.Binary {
			b.WriteString("(binary file)\n\n")
			continue
		}
		start := b.Len()
		truncated := false
		for _, h := range f.Hunks {
			b.WriteString(h.Header + "\n")
			for _, l := range h.Lines {
				switch l.Kind {
				case Added:
					fmt.Fprintf(&b, "H%d + %s\n", l.New, l.Text)
				case Removed:
					fmt.Fprintf(&b, "B%d - %s\n", l.Old, l.Text)
				default:
					fmt.Fprintf(&b, "H%d   %s\n", l.New, l.Text)
				}
				if b.Len()-start > maxFileChars {
					truncated = true
					break
				}
			}
			if truncated {
				break
			}
		}
		if truncated {
			b.WriteString("[diff for this file truncated; use read_file on head/base to see the rest]\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Hash identifies the change itself, independent of commit SHAs, so that a
// rebase with an identical diff reuses the previous explanation. version is
// mixed in so prompt or pipeline changes invalidate old results.
func Hash(files []File, extra ...string) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%v\n", f.OldPath, f.Path, f.Status, f.Binary)
		for _, hk := range f.Hunks {
			for _, l := range hk.Lines {
				if l.Kind == Context {
					continue
				}
				fmt.Fprintf(h, "%c%s\n", l.Kind, l.Text)
			}
		}
	}
	for _, e := range extra {
		fmt.Fprintf(h, "\x01%s", e)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

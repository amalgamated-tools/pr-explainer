// Package gh wraps the GitHub App calls the explainer needs.
package gh

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v88/github"
)

// AppConfig identifies the GitHub App. The key is PEM content.
type AppConfig struct {
	AppID      int64
	PrivateKey []byte
}

// AppConfigFromEnv reads GITHUB_APP_ID and GITHUB_APP_PRIVATE_KEY (PEM, with
// literal "\n" allowed) or GITHUB_APP_PRIVATE_KEY_PATH.
func AppConfigFromEnv() (AppConfig, error) {
	id, err := strconv.ParseInt(os.Getenv("GITHUB_APP_ID"), 10, 64)
	if err != nil {
		return AppConfig{}, fmt.Errorf("GITHUB_APP_ID: %w", err)
	}
	key := []byte(strings.ReplaceAll(os.Getenv("GITHUB_APP_PRIVATE_KEY"), `\n`, "\n"))
	if len(key) == 0 {
		p := os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH")
		if p == "" {
			return AppConfig{}, errors.New("set GITHUB_APP_PRIVATE_KEY or GITHUB_APP_PRIVATE_KEY_PATH")
		}
		if key, err = os.ReadFile(p); err != nil {
			return AppConfig{}, err
		}
	}
	return AppConfig{AppID: id, PrivateKey: key}, nil
}

// FindInstallation looks up the App's installation on a repo (for local runs
// that don't come from a webhook).
func (a AppConfig) FindInstallation(ctx context.Context, owner, repo string) (int64, error) {
	tr, err := ghinstallation.NewAppsTransport(http.DefaultTransport, a.AppID, a.PrivateKey)
	if err != nil {
		return 0, err
	}
	c, err := github.NewClient(github.WithTransport(tr))
	if err != nil {
		return 0, err
	}
	inst, _, err := c.Apps.GetRepositoryInstallation(ctx, owner, repo)
	if err != nil {
		return 0, fmt.Errorf("app is not installed on %s/%s: %w", owner, repo, err)
	}
	return inst.GetID(), nil
}

// Repo is an installation-scoped client for one repository.
type Repo struct {
	Owner, Name string
	gh          *github.Client
}

func (a AppConfig) Repo(installationID int64, fullName string) (*Repo, error) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok {
		return nil, fmt.Errorf("repo must be owner/name, got %q", fullName)
	}
	tr, err := ghinstallation.New(http.DefaultTransport, a.AppID, installationID, a.PrivateKey)
	if err != nil {
		return nil, err
	}
	c, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: tr, Timeout: 2 * time.Minute}))
	if err != nil {
		return nil, err
	}
	return &Repo{Owner: owner, Name: name, gh: c}, nil
}

func (r *Repo) FullName() string { return r.Owner + "/" + r.Name }

func (r *Repo) PR(ctx context.Context, n int) (*github.PullRequest, error) {
	pr, _, err := r.gh.PullRequests.Get(ctx, r.Owner, r.Name, n)
	return pr, err
}

// Diff returns the PR's three-dot diff (merge base → head), the same one the
// GitHub "Files changed" tab shows.
func (r *Repo) Diff(ctx context.Context, n int) (string, error) {
	d, _, err := r.gh.PullRequests.GetRaw(ctx, r.Owner, r.Name, n, github.RawOptions{Type: github.Diff})
	return d, err
}

func (r *Repo) MergeBase(ctx context.Context, base, head string) (string, error) {
	cmp, _, err := r.gh.Repositories.CompareCommits(ctx, r.Owner, r.Name, base, head, &github.ListOptions{PerPage: 1})
	if err != nil {
		return "", err
	}
	return cmp.GetMergeBaseCommit().GetSHA(), nil
}

// IssueText returns an issue or PR's title, body and first comments, as
// plain text for the model. Returns an error for issues in other repos the
// App can't read.
func (r *Repo) IssueText(ctx context.Context, n int, maxChars int) (string, error) {
	is, _, err := r.gh.Issues.Get(ctx, r.Owner, r.Name, n)
	if err != nil {
		return "", err
	}
	kind := "Issue"
	if is.IsPullRequest() {
		kind = "Pull request"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s #%d: %s\nState: %s\nAuthor: %s\n\n%s\n", kind, n, is.GetTitle(), is.GetState(), is.GetUser().GetLogin(), is.GetBody())
	if is.GetComments() > 0 {
		cs, _, err := r.gh.Issues.ListComments(ctx, r.Owner, r.Name, n, &github.IssueListCommentsOptions{ListOptions: github.ListOptions{PerPage: 30}})
		if err == nil {
			for _, c := range cs {
				if strings.Contains(c.GetBody(), Marker) {
					continue // never feed our own output back in
				}
				fmt.Fprintf(&b, "\n--- comment by %s ---\n%s\n", c.GetUser().GetLogin(), c.GetBody())
			}
		}
	}
	s := b.String()
	if len(s) > maxChars {
		s = s[:maxChars] + "\n[truncated]"
	}
	return s, nil
}

var (
	closingRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s+#(\d+)`)
	hashRe    = regexp.MustCompile(`(?:^|[\s(])#(\d+)\b`)
)

// LinkedIssues extracts issue numbers referenced in a PR body: closing
// keywords first, then bare #N and same-repo issue URLs.
func (r *Repo) LinkedIssues(body string, self int) []int {
	seen := map[int]bool{self: true}
	var out []int
	add := func(s string) {
		n, err := strconv.Atoi(s)
		if err == nil && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, m := range closingRe.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	for _, m := range hashRe.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	urlRe := regexp.MustCompile(`https://github\.com/` + regexp.QuoteMeta(r.Owner) + `/` + regexp.QuoteMeta(r.Name) + `/(?:issues|pull)/(\d+)`)
	for _, m := range urlRe.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

// DownloadTree fetches the repo tarball at sha and extracts it into dest,
// stripping GitHub's top-level directory. It skips links and special files,
// refuses paths that escape dest, and stops at maxBytes of extracted data.
func (r *Repo) DownloadTree(ctx context.Context, sha, dest string, maxBytes int64) error {
	u, _, err := r.gh.Repositories.GetArchiveLink(ctx, r.Owner, r.Name, github.Tarball, &github.RepositoryContentGetOptions{Ref: sha}, 3)
	if err != nil {
		return fmt.Errorf("archive link: %w", err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	// The link is pre-signed; send it without the installation token.
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tarball download: %s", resp.Status)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, rel, ok := strings.Cut(hdr.Name, "/")
		if !ok || rel == "" {
			continue
		}
		rel = filepath.Clean(rel)
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
			return fmt.Errorf("unsafe path in archive: %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			total += hdr.Size
			if total > maxBytes {
				return fmt.Errorf("repository is larger than %d MB; too big for the prototype", maxBytes>>20)
			}
			if dir := filepath.Dir(rel); dir != "." {
				if err := root.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
			f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, io.LimitReader(tr, hdr.Size))
			f.Close()
			if err != nil {
				return err
			}
		default:
			// symlinks, hardlinks, devices: skipped
		}
	}
}

// Marker identifies the bot's comment. The full marker line also stores state:
// <!-- pr-explainer sha=<head> diffhash=<hash> -->
const Marker = "<!-- pr-explainer"

var markerRe = regexp.MustCompile(`<!-- pr-explainer sha=(\w*) diffhash=(\w*) -->`)

type CommentState struct {
	ID       int64
	Body     string
	SHA      string
	DiffHash string
}

func MarkerLine(sha, diffHash string) string {
	return fmt.Sprintf("<!-- pr-explainer sha=%s diffhash=%s -->", sha, diffHash)
}

func ParseMarker(body string) (sha, diffHash string, ok bool) {
	m := markerRe.FindStringSubmatch(body)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// FindComment returns the bot's existing comment on the PR, or nil.
func (r *Repo) FindComment(ctx context.Context, n int) (*CommentState, error) {
	opts := &github.IssueListCommentsOptions{ListOptions: github.ListOptions{PerPage: 100}}
	for {
		cs, resp, err := r.gh.Issues.ListComments(ctx, r.Owner, r.Name, n, opts)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if c.GetUser().GetType() != "Bot" {
				continue // a human quoting the marker must not hijack it
			}
			if sha, h, ok := ParseMarker(c.GetBody()); ok {
				return &CommentState{ID: c.GetID(), Body: c.GetBody(), SHA: sha, DiffHash: h}, nil
			}
		}
		if resp.NextPage == 0 {
			return nil, nil
		}
		opts.Page = resp.NextPage
	}
}

// UpsertComment edits the existing bot comment or creates one.
func (r *Repo) UpsertComment(ctx context.Context, n int, existing *CommentState, body string) error {
	if existing != nil {
		_, _, err := r.gh.Issues.EditComment(ctx, r.Owner, r.Name, existing.ID, &github.IssueComment{Body: &body})
		return err
	}
	_, _, err := r.gh.Issues.CreateComment(ctx, r.Owner, r.Name, n, &github.IssueComment{Body: &body})
	return err
}

// Status lines sit right under the marker so they can be swapped without an
// LLM call: "updating for X", "paused", and so on.
const statusPrefix = "<!-- pr-explainer-status -->"

// WithStatus replaces (or with status=="" removes) the status line.
//
// The status renders as its own quote block: the hidden marker goes at the
// end of the line (a leading comment would stop GitHub from seeing the ">"),
// and a blank line separates it from the heading. Lines in the older
// marker-first format are removed too.
func WithStatus(body, status string) string {
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines)+2)
	skipBlank := false
	for _, l := range lines {
		if strings.Contains(l, statusPrefix) {
			skipBlank = true // drop the blank line that follows a status
			continue
		}
		if skipBlank && strings.TrimSpace(l) == "" {
			skipBlank = false
			continue
		}
		skipBlank = false
		out = append(out, l)
		if strings.HasPrefix(l, Marker) && status != "" {
			out = append(out, strings.TrimRight(status, "\n")+" "+statusPrefix, "")
		}
	}
	return strings.Join(out, "\n")
}

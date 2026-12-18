// Package pipeline runs one explanation end to end: debounce, reuse check,
// prepare, sandboxed agent, verification, publish.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/render-oss/sdk/go/pkg/render"

	"github.com/amalgamated-tools/pr-explainer/internal/agent"
	"github.com/amalgamated-tools/pr-explainer/internal/diff"
	"github.com/amalgamated-tools/pr-explainer/internal/gh"
	rnd "github.com/amalgamated-tools/pr-explainer/internal/render"
	"github.com/amalgamated-tools/pr-explainer/internal/sandbox"
	"github.com/amalgamated-tools/pr-explainer/internal/telemetry"
	"github.com/amalgamated-tools/pr-explainer/internal/verify"
)

type Config struct {
	App         gh.AppConfig
	Anthropic   anthropic.Client
	Render      *render.Client
	WriterModel string
	CriticModel string
	Debounce    time.Duration // wait before explaining a push to an already-explained PR
	// FirstDebounce is the wait when the PR has no explanation yet, so the
	// first comment arrives fast; later pushes wait the longer Debounce.
	FirstDebounce time.Duration
	Post          bool // false: dry run, print only
	IncludeBots   bool // explain PRs opened by bots (dependabot etc.)
	// Gateway is true when requests go to an Anthropic/OpenAI-compatible
	// gateway instead of the Anthropic API: no fallbacks field, and no
	// per-token cost in the comment.
	Gateway bool
	// GW routes non-Claude models through the gateway's OpenAI-style APIs.
	GW        *agent.Gateway
	MaxRepoMB int64
	Logf      func(format string, args ...any)
}

func ConfigFromEnv() (Config, error) {
	app, err := gh.AppConfigFromEnv()
	if err != nil {
		return Config{}, err
	}
	llm, gw, err := llmClient()
	if err != nil {
		return Config{}, err
	}
	gateway := gw != nil
	writer, critic := "claude-opus-5-5", "claude-sonnet-5-5"
	if gateway {
		writer, critic = "claude-opus-5.5", "claude-sonnet-5.5" // gateway model IDs
	}
	rc, err := render.NewClient()
	if err != nil {
		return Config{}, fmt.Errorf("render client: %w", err)
	}
	return Config{
		App:           app,
		Anthropic:     llm,
		Gateway:       gateway,
		GW:            gw,
		Render:        rc,
		WriterModel:   envOr("WRITER_MODEL", writer),
		CriticModel:   envOr("CRITIC_MODEL", critic),
		Debounce:      envSeconds("DEBOUNCE_SECONDS", 300),
		FirstDebounce: envSeconds("FIRST_DEBOUNCE_SECONDS", 0),
		Post:          true,
		MaxRepoMB:     300,
		Logf:          log.Printf,
	}, nil
}

// llmClient builds the Messages API client. With LLM_GATEWAY_BASE_URL set it
// talks to an LLM gateway that serves the Anthropic Messages API and
// OpenAI-compatible APIs, using LLM_GATEWAY_API_KEY, optionally through the
// HTTP proxy in LLM_GATEWAY_PROXY. Otherwise it uses the Anthropic API. The base URL is always explicit, so an inherited
// ANTHROPIC_BASE_URL can't silently reroute the app's traffic.
func llmClient() (anthropic.Client, *agent.Gateway, error) {
	if base := os.Getenv("LLM_GATEWAY_BASE_URL"); base != "" {
		key := os.Getenv("LLM_GATEWAY_API_KEY")
		if key == "" {
			return anthropic.Client{}, nil, errors.New("LLM_GATEWAY_BASE_URL is set but LLM_GATEWAY_API_KEY is not")
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		if p := os.Getenv("LLM_GATEWAY_PROXY"); p != "" {
			u, err := url.Parse(p)
			if err != nil {
				return anthropic.Client{}, nil, fmt.Errorf("LLM_GATEWAY_PROXY: %w", err)
			}
			tr.Proxy = http.ProxyURL(u)
		}
		// The SDK appends /v1/messages, so drop a trailing /v1.
		base = strings.TrimSuffix(strings.TrimSuffix(base, "/"), "/v1")
		hc := &http.Client{Transport: tr, Timeout: 15 * time.Minute}
		gw := &agent.Gateway{BaseURL: base, Key: key, HTTP: hc}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := gw.LoadCatalog(ctx); err != nil {
			return anthropic.Client{}, nil, fmt.Errorf("load gateway model list: %w", err)
		}
		return anthropic.NewClient(
			option.WithBaseURL(base),
			option.WithAPIKey(key),
			option.WithHTTPClient(hc),
		), gw, nil
	}
	if os.Getenv("ANTHROPIC_API_KEY") == "" {
		return anthropic.Client{}, nil, errors.New("set ANTHROPIC_API_KEY, or LLM_GATEWAY_BASE_URL and LLM_GATEWAY_API_KEY")
	}
	return anthropic.NewClient(
		option.WithBaseURL(envOr("PR_EXPLAINER_ANTHROPIC_BASE_URL", "https://api.anthropic.com")),
		option.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
	), nil, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type Request struct {
	Repo           string `json:"repo"`
	Number         int    `json:"number"`
	SHA            string `json:"sha"` // head SHA that triggered the run; "" = current head
	InstallationID int64  `json:"installation_id"`
}

type Result struct {
	Status   string  `json:"status"` // posted, printed, reused, superseded, skipped
	Reason   string  `json:"reason,omitempty"`
	SHA      string  `json:"sha,omitempty"`
	CostUSD  float64 `json:"cost_usd,omitempty"`
	Markdown string  `json:"-"`
	// Usage is the run's model usage, for metrics; nil if no model ran.
	Usage *agent.Usage `json:"-"`
}

// stop ends a run early without it counting as a failure.
type stop struct{ status, reason string }

func (s *stop) Error() string { return s.status + ": " + s.reason }

// Run explains one PR head. Before every step it re-checks the PR and stops
// if the PR was closed or merged, or got a newer push.
func Run(ctx context.Context, cfg Config, req Request) (Result, error) {
	var env *agent.Env
	res, err := run(ctx, cfg, req, &env)
	if env != nil {
		res.Usage = &env.Usage
	}
	var s *stop
	if errors.As(err, &s) {
		r := Result{Status: s.status, Reason: s.reason, SHA: req.SHA, Usage: res.Usage}
		if env != nil {
			r.CostUSD = env.Usage.CostUSD()
		}
		if cfg.Logf != nil {
			cfg.Logf("%s: %s", s.status, s.reason)
		}
		return r, nil
	}
	return res, err
}

func run(ctx context.Context, cfg Config, req Request, envOut **agent.Env) (Result, error) {
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	repo, err := cfg.App.Repo(req.InstallationID, req.Repo)
	if err != nil {
		return Result{}, err
	}

	// gate re-reads the PR and returns a *stop if it's closed or has moved
	// past req.SHA. It's cheap (one API call) and runs between every step.
	gate := func(ctx context.Context, step string) error {
		pr, err := repo.PR(ctx, req.Number)
		if err != nil {
			return nil // don't abandon a run over a transient read error
		}
		if pr.GetState() != "open" {
			what := "closed"
			if pr.GetMerged() {
				what = "merged"
			}
			clearBanner(ctx, cfg, repo, req.Number)
			return &stop{"skipped", fmt.Sprintf("PR was %s (checked before %s)", what, step)}
		}
		if h := pr.GetHead().GetSHA(); req.SHA != "" && h != req.SHA {
			return &stop{"superseded", fmt.Sprintf("a newer push (%s) arrived before %s", short(h), step)}
		}
		return nil
	}

	// 1. Wait for pushes to stop. A PR with no explanation yet gets its
	//    first comment fast; later pushes wait longer, since each push
	//    starts a run and only the latest survives.
	wait := cfg.Debounce
	if prior, err := repo.FindComment(ctx, req.Number); err == nil && prior == nil {
		wait = cfg.FirstDebounce
	}
	if wait > 0 && req.SHA != "" {
		logf("waiting %s for more pushes", wait)
		done := telemetry.Step(ctx, req.Repo, "wait")
		defer done() // records error and stop paths; a no-op after done() below
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		done()
	}
	pr, err := repo.PR(ctx, req.Number)
	if err != nil {
		return Result{}, fmt.Errorf("get PR: %w", err)
	}
	head := pr.GetHead().GetSHA()
	if req.SHA != "" && head != req.SHA {
		return Result{Status: "superseded", Reason: "a newer push (" + short(head) + ") will be explained instead", SHA: req.SHA}, nil
	}
	if pr.GetState() != "open" {
		return Result{Status: "skipped", Reason: "PR is " + pr.GetState()}, nil
	}
	if pr.GetUser().GetType() == "Bot" && !cfg.IncludeBots {
		return Result{Status: "skipped", Reason: "PR opened by a bot"}, nil
	}

	// 2. Reuse: same diff as the last explanation → just relabel it.
	rawDiff, err := repo.Diff(ctx, req.Number)
	if err != nil {
		return Result{}, fmt.Errorf("get diff: %w", err)
	}
	files, err := diff.Parse(rawDiff)
	if err != nil {
		return Result{}, fmt.Errorf("parse diff: %w", err)
	}
	if len(files) == 0 {
		return Result{Status: "skipped", Reason: "empty diff"}, nil
	}
	hash := diff.Hash(files, agent.PromptVersion, cfg.WriterModel, cfg.CriticModel)
	existing, err := repo.FindComment(ctx, req.Number)
	if err != nil {
		return Result{}, fmt.Errorf("find comment: %w", err)
	}
	if existing != nil && existing.DiffHash == hash {
		if existing.SHA == head {
			return Result{Status: "reused", Reason: "already explained", SHA: head}, nil
		}
		body := strings.Replace(existing.Body, gh.MarkerLine(existing.SHA, existing.DiffHash), gh.MarkerLine(head, hash), 1)
		body = gh.WithStatus(body, rnd.Reused(head, existing.SHA))
		if cfg.Post {
			if err := repo.UpsertComment(ctx, req.Number, existing, body); err != nil {
				return Result{}, err
			}
		}
		return Result{Status: "reused", SHA: head, Markdown: body}, nil
	}

	// 3. Prepare inputs (tokens stay in this process).
	if err := gate(ctx, "downloading"); err != nil {
		return Result{}, err
	}
	done := telemetry.Step(ctx, req.Repo, "download")
	defer done() // records error and stop paths; a no-op after done() below
	base := pr.GetBase().GetSHA()
	mergeBase, err := repo.MergeBase(ctx, base, head)
	if err != nil || mergeBase == "" {
		logf("merge base lookup failed (%v); using base branch head", err)
		mergeBase = base
	}
	var skipped []string
	for _, f := range files {
		if f.Noise {
			skipped = append(skipped, f.Path)
		}
	}
	linked := map[int]string{}
	for _, n := range repo.LinkedIssues(pr.GetBody(), req.Number) {
		if txt, err := repo.IssueText(ctx, n, 8000); err == nil {
			linked[n] = txt
		}
	}
	tmp, err := os.MkdirTemp("", "pr-explainer-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmp)
	for _, t := range []struct{ sha, dir string }{{head, "head"}, {mergeBase, "base"}} {
		d := filepath.Join(tmp, t.dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			return Result{}, err
		}
		if err := repo.DownloadTree(ctx, t.sha, d, cfg.MaxRepoMB<<20); err != nil {
			return Result{}, fmt.Errorf("download %s tree: %w", t.dir, err)
		}
	}

	done()

	// 4. Sandbox + agent.
	if err := gate(ctx, "creating the sandbox"); err != nil {
		return Result{}, err
	}
	t0 := time.Now()
	done = telemetry.Step(ctx, req.Repo, "sandbox")
	defer done() // records error and stop paths; a no-op after done() below
	name := fmt.Sprintf("pr-explainer-%s-%d", strings.ReplaceAll(req.Repo, "/", "-"), req.Number)
	if len(name) > 64 { // API limit
		name = name[:64]
	}
	box, err := sandbox.New(ctx, cfg.Render, name)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if err := box.Close(); err != nil {
			logf("WARNING: sandbox %s may still be running: %v", box.ID, err)
		}
	}()
	for _, d := range []string{"head", "base"} {
		if err := box.Upload(ctx, filepath.Join(tmp, d), sandbox.Root+"/"+d); err != nil {
			return Result{}, fmt.Errorf("upload %s: %w", d, err)
		}
	}
	logf("sandbox %s ready in %s", box.ID, time.Since(t0).Round(time.Second))
	done()

	env := &agent.Env{
		Client: cfg.Anthropic, WriterModel: cfg.WriterModel, CriticModel: cfg.CriticModel,
		Box: box, Repo: repo, Logf: logf, NoFallbacks: cfg.Gateway, Gateway: cfg.GW,
		Check: throttle(20*time.Second, func(ctx context.Context) error { return gate(ctx, "the next model call") }),
	}
	*envOut = env
	in := agent.Input{
		Repo: req.Repo, Number: req.Number, Title: pr.GetTitle(), Author: pr.GetUser().GetLogin(),
		Description: pr.GetBody(), LinkedIssues: linked, SkippedFiles: skipped,
		AnnotatedDiff: diff.Annotate(files, 30_000),
	}
	logf("explaining with %s", cfg.WriterModel)
	done = telemetry.Step(ctx, req.Repo, "write")
	defer done() // records error and stop paths; a no-op after done() below
	ex, err := env.Explain(ctx, in)
	if err != nil {
		return Result{}, fmt.Errorf("explain: %w", err)
	}
	done()

	// 5. Verify: code checks, critic, one revision, critic again.
	if err := gate(ctx, "the critic"); err != nil {
		return Result{}, err
	}
	t1 := time.Now()
	done = telemetry.Step(ctx, req.Repo, "critic")
	defer done() // records error and stop paths; a no-op after done() below
	stats, err := check(ctx, env, ex, files, nil)
	if err != nil {
		return Result{}, err
	}
	done()
	if len(stats.flags) > 0 {
		logf("critic flagged %d of %d claims in %s; revising", len(stats.flags), stats.claims, time.Since(t1).Round(time.Second))
		if err := gate(ctx, "revising"); err != nil {
			return Result{}, err
		}
		t2 := time.Now()
		done = telemetry.Step(ctx, req.Repo, "revise")
		defer done() // records error and stop paths; a no-op after done() below
		fixes, err := env.Revise(ctx, ex, stats.flags)
		done()
		var s *stop
		if errors.As(err, &s) {
			return Result{}, err
		}
		if err != nil {
			// A failed revision must not replace a good draft: keep the
			// draft and drop only the flagged claims.
			logf("revision failed (%v); removing the flagged claims instead", err)
			ids := map[string]string{}
			for _, f := range stats.flags {
				ids[f.ID] = unsupported
			}
			ex.Remove(ids)
			verify.Coverage(ex, files)
			stats.removed += len(stats.flags)
		} else {
			revised, nRevised, dropped := applyFixes(ex, stats.flags, fixes)
			logf("revised %d claims and removed %d in %s", nRevised, dropped, time.Since(t2).Round(time.Second))
			second := checkStats{}
			if nRevised > 0 {
				if err := gate(ctx, "the second critic pass"); err != nil {
					return Result{}, err
				}
				// Unflagged claims are unchanged and already passed; only
				// the rewritten ones need another look.
				done = telemetry.Step(ctx, req.Repo, "critic_recheck")
				defer done() // records error and stop paths; a no-op after done() below
				second, err = check(ctx, env, revised, files, func(c agent.ClaimRef) bool { return c.Revised })
				if err != nil {
					return Result{}, err
				}
				done()
				ids := map[string]string{}
				for _, f := range second.flags {
					ids[f.ID] = unsupported
				}
				revised.Remove(ids)
			}
			verify.Coverage(revised, files)
			failed := second.removed + len(second.flags)
			stats.removed += dropped + failed
			stats.corrected = max(nRevised-failed, 0)
			ex = revised
		}
	}
	logf("checked %d claims: %d corrected, %d removed", stats.claims, stats.corrected, stats.removed)
	telemetry.Claims(ctx, req.Repo, stats.claims, len(stats.flags), stats.corrected, stats.removed)

	// 6. Publish.
	md := rnd.Comment(ex, rnd.Meta{
		Repo: req.Repo, HeadSHA: head, BaseSHA: mergeBase, DiffHash: hash, Skipped: skipped,
		Stats:     rnd.Stats{Claims: stats.claims, Corrected: stats.corrected, Removed: stats.removed},
		Models:    modelNames(cfg),
		CostUSD:   costOrUnknown(cfg, env.Usage),
		ToolCalls: env.Usage.ToolCalls,
	})
	res := Result{Status: "printed", SHA: head, CostUSD: env.Usage.CostUSD(), Markdown: md}
	if cfg.Post {
		// Don't overwrite a newer "updating" banner with a stale
		// explanation, or comment on a PR that was closed meanwhile.
		if err := gate(ctx, "posting"); err != nil {
			return Result{}, err
		}
		done = telemetry.Step(ctx, req.Repo, "post")
		defer done() // records error and stop paths; a no-op after done() below
		existing, _ = repo.FindComment(ctx, req.Number)
		if err := repo.UpsertComment(ctx, req.Number, existing, md); err != nil {
			return Result{}, fmt.Errorf("post comment: %w", err)
		}
		done()
		res.Status = "posted"
	}
	return res, nil
}

type checkStats struct {
	claims, corrected, removed int
	flags                      []agent.Flag
}

const unsupported = "Its summary didn't hold up when checked against the code."

// applyFixes applies the writer's fixes to a copy of the draft. Flagged
// claims the writer removed or skipped are dropped; fixes for unflagged
// claims are ignored. Rewritten claims are marked Revised, for the second
// critic pass. It returns how many claims were rewritten and dropped.
func applyFixes(draft *agent.Explanation, flags []agent.Flag, fixes []agent.Fix) (out *agent.Explanation, revised, dropped int) {
	byID := map[string]agent.Fix{}
	for _, f := range fixes {
		if _, dup := byID[f.ID]; !dup {
			byID[f.ID] = f
		}
	}
	out = draft.Clone()
	remove := map[string]string{}
	for _, fl := range flags {
		f, ok := byID[fl.ID]
		if !ok || f.Remove || strings.TrimSpace(f.Text) == "" || !out.Apply(f) {
			remove[fl.ID] = unsupported
			continue
		}
		revised++
	}
	out.Normalize()
	out.Remove(remove)
	return out, revised, len(remove)
}

// check runs the code checks, then the critic, and returns the flagged
// claims. If only is set, the critic sees just the claims it selects; the
// code checks always cover everything.
func check(ctx context.Context, env *agent.Env, ex *agent.Explanation, files []diff.File, only func(agent.ClaimRef) bool) (checkStats, error) {
	var st checkStats
	paths := verify.CitedPaths(ex)
	counts := verify.LineCounts{}
	for _, side := range []string{"head", "base"} {
		c, err := env.LineCounts(ctx, side, paths[side])
		if err != nil {
			return st, err
		}
		counts[side] = c
	}
	r := verify.Check(ex, files, counts)
	st.removed = r.Uncited

	claims := ex.Claims()
	if only != nil {
		claims = slices.DeleteFunc(claims, func(c agent.ClaimRef) bool { return !only(c) })
	}
	var all []agent.Cite
	for _, c := range claims {
		all = append(all, c.Cites...)
	}
	snips, err := env.Snippets(ctx, all, 40)
	if err != nil {
		return st, err
	}
	evidence := map[string]string{}
	var items []agent.CriticItem
	for _, c := range claims {
		if len(c.Cites) == 0 {
			continue
		}
		var b strings.Builder
		for _, ct := range c.Cites {
			fmt.Fprintf(&b, "[%s %s lines %d-%d]\n%s\n", ct.Side, ct.Path, ct.Start, ct.End, snips[fmt.Sprintf("%s:%s:%d-%d", ct.Side, ct.Path, ct.Start, ct.End)])
		}
		evidence[c.ID] = b.String()
		items = append(items, agent.CriticItem{ID: c.ID, Text: c.Text, Evidence: b.String()})
	}
	st.claims = len(items)
	verdicts, err := env.Critique(ctx, items)
	if err != nil {
		return st, fmt.Errorf("critic: %w", err)
	}
	text := map[string]string{}
	for _, c := range claims {
		text[c.ID] = c.Text
	}
	for _, v := range verdicts {
		if !v.Supported && evidence[v.ID] != "" {
			st.flags = append(st.flags, agent.Flag{ID: v.ID, Text: text[v.ID], Reason: v.Reason, Evidence: evidence[v.ID]})
		}
	}
	sort.Slice(st.flags, func(i, j int) bool { return st.flags[i].ID < st.flags[j].ID })
	return st, nil
}

func modelNames(cfg Config) string {
	pretty := func(m string) string {
		r := strings.NewReplacer("claude-", "", "-5-5", " 5.5", "-5.5", " 5.5", "opus", "Opus", "sonnet", "Sonnet", "haiku", "Haiku")
		return r.Replace(m)
	}
	return pretty(cfg.WriterModel) + " + " + pretty(cfg.CriticModel)
}

// ReportFailure swaps the "updating" banner for an error note, so a failed
// run doesn't leave the comment claiming an update is on its way.
func ReportFailure(ctx context.Context, cfg Config, req Request, runErr error) {
	repo, err := cfg.App.Repo(req.InstallationID, req.Repo)
	if err != nil {
		return
	}
	existing, err := repo.FindComment(ctx, req.Number)
	if err != nil || existing == nil {
		return
	}
	msg := fmt.Sprintf("> ⚠️ Couldn't explain `%s`; the text below may be out of date. (%s)\n", short(req.SHA), firstLine(runErr.Error(), 200))
	_ = repo.UpsertComment(ctx, req.Number, existing, gh.WithStatus(existing.Body, msg))
}

func short(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// costOrUnknown returns -1 through a gateway: its billing may not be per
// token, so a list-price estimate would mislead.
func costOrUnknown(cfg Config, u agent.Usage) float64 {
	if cfg.Gateway {
		return -1
	}
	return u.CostUSD()
}

// throttle calls f at most once per interval; in between it reports the
// last result. It is safe for concurrent use (parallel critic batches share
// it): callers arriving while f runs wait for that result.
func throttle(every time.Duration, f func(context.Context) error) func(context.Context) error {
	var mu sync.Mutex
	var last time.Time
	var lastErr error
	return func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if lastErr == nil && time.Since(last) < every {
			return nil
		}
		last, lastErr = time.Now(), f(ctx)
		return lastErr
	}
}

// clearBanner removes the "updating" line from the explanation, e.g. once
// the PR is closed and no update is coming.
func clearBanner(ctx context.Context, cfg Config, repo *gh.Repo, number int) {
	if !cfg.Post {
		return
	}
	c, err := repo.FindComment(ctx, number)
	if err != nil || c == nil {
		return
	}
	if body := gh.WithStatus(c.Body, ""); body != c.Body {
		_ = repo.UpsertComment(ctx, number, c, body)
	}
}

func envSeconds(k string, def int) time.Duration {
	s := def
	if v := os.Getenv(k); v != "" {
		fmt.Sscanf(v, "%d", &s)
	}
	return time.Duration(s) * time.Second
}

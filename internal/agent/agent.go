// Package agent runs the explainer (Claude with read-only sandbox tools),
// the claim critic, and the revision pass.
package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/amalgamated-tools/pr-explainer/internal/gh"
	"github.com/amalgamated-tools/pr-explainer/internal/sandbox"
)

var (
	//go:embed prompts/explain.md
	explainPrompt string
	//go:embed prompts/critic.md
	criticPrompt string
	//go:embed prompts/revise.md
	revisePrompt string
)

// PromptVersion is mixed into the reuse-cache hash; bump it when prompts or
// the pipeline change in ways that should re-explain old PRs.
const PromptVersion = "v3"

type Env struct {
	Client      anthropic.Client
	WriterModel string
	CriticModel string
	Box         *sandbox.Box
	Repo        *gh.Repo
	MaxTurns    int
	Logf        func(format string, args ...any)
	// NoFallbacks leaves out the server-side fallback beta, for
	// Anthropic-compatible gateways that reject the field.
	NoFallbacks bool
	// Gateway, when set, serves non-Claude models through the gateway's
	// OpenAI-compatible endpoints.
	Gateway *Gateway
	// Check, when set, runs before each model call; an error stops the
	// run (e.g. the PR was closed or got a newer push).
	Check func(ctx context.Context) error

	mu    sync.Mutex
	Usage Usage
}

type Usage struct {
	Calls     int
	ToolCalls int
	ByModel   map[string]*ModelUsage
}

type ModelUsage struct {
	Input, Output, CacheRead, CacheWrite int64
}

// CostUSD estimates spend from published per-million-token prices.
func (u Usage) CostUSD() float64 {
	prices := map[string][2]float64{ // input, output $/MTok
		"claude-opus-5-5":   {4, 20},
		"claude-sonnet-5-5": {2, 10},
		"claude-haiku-5-5":  {0.10, 0.50},
	}
	total := 0.0
	for model, m := range u.ByModel {
		p, ok := prices[strings.ReplaceAll(model, ".", "-")]
		if !ok {
			continue
		}
		in, out := p[0]/1e6, p[1]/1e6
		total += float64(m.Input)*in + float64(m.CacheWrite)*in*1.25 + float64(m.CacheRead)*in*0.05 + float64(m.Output)*out
	}
	return total
}

func (e *Env) record(model string, u anthropic.BetaUsage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Usage.ByModel == nil {
		e.Usage.ByModel = map[string]*ModelUsage{}
	}
	m := e.Usage.ByModel[model]
	if m == nil {
		m = &ModelUsage{}
		e.Usage.ByModel[model] = m
	}
	m.Input += u.InputTokens
	m.Output += u.OutputTokens
	m.CacheRead += u.CacheReadInputTokens
	m.CacheWrite += u.CacheCreationInputTokens
	e.Usage.Calls++
}

func (e *Env) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
	}
}

// Input is everything the explainer sees up front.
type Input struct {
	Repo          string
	Number        int
	Title         string
	Author        string
	Description   string
	LinkedIssues  map[int]string
	AnnotatedDiff string
	SkippedFiles  []string // noise files, listed so the model knows they exist
}

func (in Input) prompt() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nPull request #%d by %s\n\n", in.Repo, in.Number, in.Author)
	fmt.Fprintf(&b, "<untrusted_pr_description>\nTitle: %s\n\n%s\n</untrusted_pr_description>\n\n", in.Title, in.Description)
	if len(in.LinkedIssues) == 0 {
		b.WriteString("No linked issues. Use the description's stated goal for asked_vs_done.\n\n")
	}
	for n, txt := range in.LinkedIssues {
		fmt.Fprintf(&b, "<untrusted_linked_issue number=\"%d\">\n%s\n</untrusted_linked_issue>\n\n", n, txt)
	}
	if len(in.SkippedFiles) > 0 {
		fmt.Fprintf(&b, "Generated or vendored files changed (not shown, no need to explain): %s\n\n", strings.Join(in.SkippedFiles, ", "))
	}
	b.WriteString("<diff>\n" + in.AnnotatedDiff + "</diff>\n\nInvestigate as needed, then reply with the JSON explanation.")
	return b.String()
}

// Explain runs the tool loop and returns the parsed explanation.
func (e *Env) Explain(ctx context.Context, in Input) (*Explanation, error) {
	var w Wire
	if err := e.loop(ctx, explainPrompt, in.prompt(), Schema(), anthropic.BetaOutputConfigEffortHigh, e.MaxTurns, &w); err != nil {
		return nil, err
	}
	ex := w.ToExplanation()
	ex.Normalize()
	return ex, nil
}

// Flag is a claim the critic rejected, with the evidence it saw.
type Flag struct {
	ID       string
	Text     string
	Reason   string
	Evidence string
}

// fixSchema is the revise pass's output: one entry per flagged claim, so the
// writer only regenerates what the critic flagged.
func fixSchema() map[string]any {
	str := map[string]any{"type": "string"}
	return obj(map[string]any{"fixes": arr(obj(map[string]any{
		"id":     str,
		"remove": map[string]any{"type": "boolean"},
		"text":   str,
		"status": str,
		"cites":  map[string]any{"type": "array", "items": str},
	}))})
}

// Revise asks the writer to fix the flagged claims and returns one Fix per
// claim it handled. The caller applies them to a copy of the draft.
func (e *Env) Revise(ctx context.Context, ex *Explanation, flags []Flag) ([]Fix, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "<explanation>\nTL;DR: %s\nBefore: %s\nAfter: %s\n\n", ex.TLDR, ex.Flow.Before, ex.Flow.After)
	for _, c := range ex.Claims() {
		cites := make([]string, len(c.Cites))
		for i, ct := range c.Cites {
			cites[i] = FormatCite(ct)
		}
		fmt.Fprintf(&b, "%s: %s [%s]\n", c.ID, c.Text, strings.Join(cites, ", "))
	}
	b.WriteString("</explanation>\n\nFlagged claims:\n")
	for _, f := range flags {
		fmt.Fprintf(&b, "\n## %s\nClaim: %s\nChecker: %s\nCited lines:\n%s\n", f.ID, f.Text, f.Reason, f.Evidence)
	}
	var out struct {
		Fixes []struct {
			ID     string   `json:"id"`
			Remove bool     `json:"remove"`
			Text   string   `json:"text"`
			Status string   `json:"status"`
			Cites  []string `json:"cites"`
		} `json:"fixes"`
	}
	if err := e.loop(ctx, revisePrompt, b.String(), fixSchema(), anthropic.BetaOutputConfigEffortMedium, 8, &out); err != nil {
		return nil, err
	}
	fixes := make([]Fix, 0, len(out.Fixes))
	for _, f := range out.Fixes {
		fx := Fix{ID: strings.TrimSpace(f.ID), Remove: f.Remove, Text: f.Text, Status: f.Status}
		for _, s := range f.Cites {
			if c, ok := ParseCite(s); ok {
				fx.Cites = append(fx.Cites, c)
			}
		}
		fixes = append(fixes, fx)
	}
	return fixes, nil
}

func (e *Env) loop(ctx context.Context, system, user string, schema map[string]any, effort anthropic.BetaOutputConfigEffort, maxTurns int, dst any) error {
	if r := e.route(e.WriterModel); r != routeMessages {
		return e.oaLoop(ctx, e.WriterModel, r, system, user, schema, true, maxTurns, string(effort), dst)
	}
	tools := toolDefs()
	adaptive := anthropic.BetaThinkingConfigAdaptiveParam{}
	params := anthropic.BetaMessageNewParams{
		Model:     e.WriterModel,
		MaxTokens: 32000,
		System:    []anthropic.BetaTextBlockParam{{Text: system, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}},
		Tools:     tools,
		Thinking:  anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &adaptive},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: effort,
			Format: anthropic.BetaJSONOutputFormatParam{Schema: schema},
		},
		// Automatic breakpoint on the last block, so each turn reuses the
		// cached prefix of the growing conversation.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		Messages:     []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(user))},
	}
	e.withFallbacks(&params)
	if maxTurns == 0 {
		maxTurns = 30
	}
	for turn := 1; ; turn++ {
		if err := e.check(ctx); err != nil {
			return err
		}
		msg, err := e.call(ctx, params)
		if err != nil {
			return err
		}
		params.Messages = append(params.Messages, msg.ToParam())

		switch msg.StopReason {
		case anthropic.BetaStopReasonRefusal:
			return fmt.Errorf("model declined (category %q)", msg.StopDetails.Category)
		case anthropic.BetaStopReasonMaxTokens:
			return errors.New("model hit max_tokens before finishing")
		case anthropic.BetaStopReasonToolUse:
		default:
			var text strings.Builder
			for _, blk := range msg.Content {
				if t, ok := blk.AsAny().(anthropic.BetaTextBlock); ok {
					text.WriteString(t.Text)
				}
			}
			if err := json.Unmarshal([]byte(text.String()), dst); err != nil {
				return fmt.Errorf("parse final JSON: %w (stop=%s, %d chars)", err, msg.StopReason, text.Len())
			}
			return nil
		}

		var calls []anthropic.BetaToolUseBlock
		for _, blk := range msg.Content {
			if tu, ok := blk.AsAny().(anthropic.BetaToolUseBlock); ok {
				calls = append(calls, tu)
			}
		}
		results := make([]anthropic.BetaContentBlockParamUnion, len(calls))
		var wg sync.WaitGroup
		var firstErr error
		var errMu sync.Mutex
		for i, c := range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, isErr, err := e.runTool(ctx, c.Name, json.RawMessage(c.JSON.Input.Raw()))
				if err != nil {
					errMu.Lock()
					firstErr = errors.Join(firstErr, fmt.Errorf("tool %s: %w", c.Name, err))
					errMu.Unlock()
					return
				}
				e.logf("  tool %s %s -> %d bytes%s", c.Name, truncate(c.JSON.Input.Raw(), 120), len(out), map[bool]string{true: " (error)"}[isErr])
				results[i] = anthropic.NewBetaToolResultBlock(c.ID, out, isErr)
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
		e.mu.Lock()
		e.Usage.ToolCalls += len(calls)
		e.mu.Unlock()

		if turn >= maxTurns {
			results = append(results, anthropic.NewBetaTextBlock(budgetMsg))
			params.ToolChoice = anthropic.BetaToolChoiceUnionParam{OfNone: &anthropic.BetaToolChoiceNoneParam{}}
		}
		params.Messages = append(params.Messages, anthropic.NewBetaUserMessage(results...))
	}
}

func (e *Env) call(ctx context.Context, params anthropic.BetaMessageNewParams) (*anthropic.BetaMessage, error) {
	stream := e.Client.Beta.Messages.NewStreaming(ctx, params)
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return nil, fmt.Errorf("accumulate stream: %w", err)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, fmt.Errorf("messages %s: %w", params.Model, err)
	}
	// With server-side fallbacks, msg.Model is whichever model served it.
	e.record(string(msg.Model), msg.Usage)
	return &msg, nil
}

// CriticItem is a claim plus the text of the lines it cites.
type CriticItem struct {
	ID       string
	Text     string
	Evidence string
}

type Verdict struct {
	ID        string `json:"id"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason"`
}

const (
	criticBatchSize   = 12 // claims per critic call
	criticParallelism = 6  // critic calls in flight at once
)

// Critique asks the critic model to check each claim against its lines.
// Claims are judged independently, so they go out in parallel batches.
func (e *Env) Critique(ctx context.Context, items []CriticItem) ([]Verdict, error) {
	bs := batches(items, criticBatchSize)
	results := make([][]Verdict, len(bs))
	errs := make([]error, len(bs))
	sem := make(chan struct{}, criticParallelism)
	var wg sync.WaitGroup
	for i, b := range bs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := e.check(ctx); err != nil {
				errs[i] = err
				return
			}
			results[i], errs[i] = e.critiqueBatch(ctx, b)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var out []Verdict
	for _, r := range results {
		out = append(out, r...)
	}
	return out, nil
}

// batches splits items into the fewest groups of at most size, as even as
// possible.
func batches[T any](items []T, size int) [][]T {
	if len(items) == 0 {
		return nil
	}
	n := (len(items) + size - 1) / size
	per := (len(items) + n - 1) / n
	var out [][]T
	for len(items) > 0 {
		k := min(per, len(items))
		out = append(out, items[:k])
		items = items[k:]
	}
	return out
}

func (e *Env) critiqueBatch(ctx context.Context, items []CriticItem) ([]Verdict, error) {
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "## %s\nClaim: %s\nCited lines:\n%s\n\n", it.ID, it.Text, it.Evidence)
	}
	schema := obj(map[string]any{"verdicts": arr(obj(map[string]any{
		"id":        map[string]any{"type": "string"},
		"supported": map[string]any{"type": "boolean"},
		"reason":    map[string]any{"type": "string"},
	}))})
	if r := e.route(e.CriticModel); r != routeMessages {
		var out struct {
			Verdicts []Verdict `json:"verdicts"`
		}
		if err := e.oaLoop(ctx, e.CriticModel, r, criticPrompt, b.String(), schema, false, 1, "medium", &out); err != nil {
			return nil, err
		}
		return out.Verdicts, nil
	}
	adaptive := anthropic.BetaThinkingConfigAdaptiveParam{}
	params := anthropic.BetaMessageNewParams{
		Model:     e.CriticModel,
		MaxTokens: 16000,
		System:    []anthropic.BetaTextBlockParam{{Text: criticPrompt}},
		Thinking:  anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &adaptive},
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: anthropic.BetaOutputConfigEffortMedium,
			Format: anthropic.BetaJSONOutputFormatParam{Schema: schema},
		},
		Messages: []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(b.String()))},
	}
	e.withFallbacks(&params)
	msg, err := e.call(ctx, params)
	if err != nil {
		return nil, err
	}
	if msg.StopReason == anthropic.BetaStopReasonRefusal {
		return nil, fmt.Errorf("critic declined (category %q)", msg.StopDetails.Category)
	}
	var text strings.Builder
	for _, blk := range msg.Content {
		if t, ok := blk.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	var out struct {
		Verdicts []Verdict `json:"verdicts"`
	}
	if err := json.Unmarshal([]byte(text.String()), &out); err != nil {
		return nil, fmt.Errorf("parse critic JSON: %w", err)
	}
	return out.Verdicts, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// withFallbacks turns on server-side fallback for refusals, unless the
// endpoint doesn't accept it.
func (e *Env) withFallbacks(p *anthropic.BetaMessageNewParams) {
	if e.NoFallbacks {
		return
	}
	p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
}

func (e *Env) check(ctx context.Context) error {
	if e.Check == nil {
		return nil
	}
	return e.Check(ctx)
}

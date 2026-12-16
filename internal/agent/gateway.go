package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Gateway is an LLM gateway (e.g. gollm). Claude models go through its
// Anthropic-compatible /v1/messages with the Anthropic SDK; every other model
// goes through the OpenAI-compatible endpoint its catalog entry lists: /responses (GPT-5/6, Grok,
// MAI) or /chat/completions (Gemini, GPT-4.x).
type Gateway struct {
	BaseURL string // without /v1
	Key     string
	HTTP    *http.Client

	endpoints map[string][]string
}

// LoadCatalog reads the model list so each model can be routed.
func (g *Gateway) LoadCatalog(ctx context.Context) error {
	raw, err := g.do(ctx, http.MethodGet, "/v1/models", nil)
	if err != nil {
		return err
	}
	var out struct {
		Data []struct {
			ID                 string   `json:"id"`
			SupportedEndpoints []string `json:"supported_endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("decode model list: %w", err)
	}
	g.endpoints = map[string][]string{}
	for _, m := range out.Data {
		g.endpoints[m.ID] = m.SupportedEndpoints
	}
	return nil
}

type route int

const (
	routeMessages route = iota
	routeChat
	routeResponses
)

func (e *Env) route(model string) route {
	g := e.Gateway
	if g == nil || strings.HasPrefix(model, "claude-") {
		return routeMessages
	}
	eps, ok := g.endpoints[model]
	switch {
	case !ok:
		return routeMessages // unknown: let the gateway report it
	case slices.Contains(eps, "/v1/messages"):
		return routeMessages
	case slices.Contains(eps, "/responses"):
		return routeResponses
	default:
		// Older catalog entries (gpt-4.x) list no endpoints but serve chat.
		return routeChat
	}
}

type httpError struct {
	Status int
	Body   string
}

func (h *httpError) Error() string {
	return fmt.Sprintf("gateway HTTP %d: %s", h.Status, truncate(h.Body, 400))
}

func (g *Gateway) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	for attempt := 0; ; attempt++ {
		if rd != nil {
			if s, ok := rd.(io.Seeker); ok {
				s.Seek(0, io.SeekStart)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, g.BaseURL+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+g.Key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := g.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) && attempt < 3 {
			select {
			case <-time.After(time.Duration(5*(attempt+1)) * time.Second):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if resp.StatusCode != http.StatusOK {
			return nil, &httpError{resp.StatusCode, string(raw)}
		}
		return raw, nil
	}
}

func (e *Env) recordTokens(model string, in, out int64) {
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
	m.Input += in
	m.Output += out
	e.Usage.Calls++
}

type toolCall struct {
	ID, Name, Args string
}

// runCalls runs one turn's tool calls in parallel and returns their outputs
// in order.
func (e *Env) runCalls(ctx context.Context, calls []toolCall) ([]string, error) {
	outs := make([]string, len(calls))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for i, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, isErr, err := e.runTool(ctx, c.Name, json.RawMessage(c.Args))
			if err != nil {
				mu.Lock()
				firstErr = errors.Join(firstErr, fmt.Errorf("tool %s: %w", c.Name, err))
				mu.Unlock()
				return
			}
			if isErr {
				out = "ERROR: " + out
			}
			e.logf("  tool %s %s -> %d bytes", c.Name, truncate(c.Args, 120), len(out))
			outs[i] = out
		}()
	}
	wg.Wait()
	e.mu.Lock()
	e.Usage.ToolCalls += len(calls)
	e.mu.Unlock()
	return outs, firstErr
}

const budgetMsg = "Tool budget used up. Reply now with the final JSON using what you have; drop claims you couldn't verify."

// oaLoop is loop() for OpenAI-style models. effort is "low", "medium" or
// "high". The schema goes in the request as strict structured output and in
// the prompt, and the reply is parsed leniently, since support varies.
func (e *Env) oaLoop(ctx context.Context, model string, r route, system, user string, schema map[string]any, withTools bool, maxTurns int, effort string, dst any) error {
	sch, _ := json.Marshal(schema)
	system += "\n\nYour final reply must be only a JSON object, with no prose or code fences, matching this JSON schema:\n" + string(sch)
	if maxTurns == 0 {
		maxTurns = 30
	}
	if r == routeResponses {
		return e.responsesLoop(ctx, model, system, user, schema, withTools, maxTurns, effort, dst)
	}
	return e.chatLoop(ctx, model, system, user, schema, withTools, maxTurns, dst)
}

func (e *Env) responsesLoop(ctx context.Context, model, system, user string, schema map[string]any, withTools bool, maxTurns int, effort string, dst any) error {
	var tools []map[string]any
	if withTools {
		for _, sp := range toolSpecs() {
			tools = append(tools, map[string]any{"type": "function", "name": sp.Name, "description": sp.Desc, "parameters": jsonParams(sp)})
		}
	}
	input := []any{map[string]any{"role": "user", "content": user}}
	useSchema := true
	for turn := 1; ; turn++ {
		if err := e.check(ctx); err != nil {
			return err
		}
		body := map[string]any{
			"model": model, "instructions": system, "input": input,
			"max_output_tokens": 32000, "store": false,
			"reasoning": map[string]any{"effort": effort},
		}
		if len(tools) > 0 {
			body["tools"] = tools
			if turn > maxTurns {
				body["tool_choice"] = "none"
			}
		}
		if useSchema {
			body["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": "output", "strict": true, "schema": schema}}
		}
		raw, err := e.Gateway.do(ctx, http.MethodPost, "/v1/responses", body)
		var he *httpError
		if errors.As(err, &he) && he.Status == http.StatusBadRequest && useSchema {
			e.logf("  %s rejected the request with a schema (%s); retrying with the schema in the prompt only", model, truncate(he.Body, 160))
			useSchema = false
			turn--
			continue
		}
		if err != nil {
			return err
		}
		var resp struct {
			Model  string            `json:"model"`
			Status string            `json:"status"`
			Output []json.RawMessage `json:"output"`
			Usage  struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("decode responses reply: %w", err)
		}
		e.recordTokens(model, resp.Usage.InputTokens, resp.Usage.OutputTokens)

		var calls []toolCall
		var text strings.Builder
		for _, item := range resp.Output {
			var it struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Content   []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			json.Unmarshal(item, &it)
			switch it.Type {
			case "function_call":
				calls = append(calls, toolCall{it.CallID, it.Name, it.Arguments})
				input = append(input, item)
			case "message":
				for _, c := range it.Content {
					if c.Type == "output_text" {
						text.WriteString(c.Text)
					}
				}
				input = append(input, item)
			}
			// Reasoning items are dropped: with store=false they can't be
			// replayed without encrypted content.
		}
		if len(calls) == 0 {
			if resp.Status == "incomplete" && resp.IncompleteDetails != nil {
				return fmt.Errorf("%s stopped early: %s", model, resp.IncompleteDetails.Reason)
			}
			return parseLenientJSON(text.String(), dst)
		}
		outs, err := e.runCalls(ctx, calls)
		if err != nil {
			return err
		}
		for i, c := range calls {
			input = append(input, map[string]any{"type": "function_call_output", "call_id": c.ID, "output": outs[i]})
		}
		if turn == maxTurns {
			input = append(input, map[string]any{"role": "user", "content": budgetMsg})
		}
	}
}

func (e *Env) chatLoop(ctx context.Context, model, system, user string, schema map[string]any, withTools bool, maxTurns int, dst any) error {
	var tools []map[string]any
	if withTools {
		for _, sp := range toolSpecs() {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": sp.Name, "description": sp.Desc, "parameters": jsonParams(sp)}})
		}
	}
	msgs := []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": user}}
	useSchema := true
	for turn := 1; ; turn++ {
		if err := e.check(ctx); err != nil {
			return err
		}
		body := map[string]any{"model": model, "messages": msgs, "max_tokens": 32000}
		if len(tools) > 0 {
			body["tools"] = tools
			if turn > maxTurns {
				body["tool_choice"] = "none"
			}
		}
		if useSchema {
			body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "output", "strict": true, "schema": schema}}
		}
		raw, err := e.Gateway.do(ctx, http.MethodPost, "/v1/chat/completions", body)
		var he *httpError
		if errors.As(err, &he) && he.Status == http.StatusBadRequest && useSchema {
			e.logf("  %s rejected the request with a schema (%s); retrying with the schema in the prompt only", model, truncate(he.Body, 160))
			useSchema = false
			turn--
			continue
		}
		if err != nil {
			return err
		}
		var resp struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("decode chat reply: %w", err)
		}
		if len(resp.Choices) == 0 {
			return fmt.Errorf("%s returned no choices", model)
		}
		e.recordTokens(model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		ch := resp.Choices[0]
		content := ""
		if ch.Message.Content != nil {
			content = *ch.Message.Content
		}
		if len(ch.Message.ToolCalls) == 0 {
			if ch.FinishReason == "length" {
				return fmt.Errorf("%s hit its output limit", model)
			}
			return parseLenientJSON(content, dst)
		}
		var calls []toolCall
		var tcs []map[string]any
		for _, tc := range ch.Message.ToolCalls {
			calls = append(calls, toolCall{tc.ID, tc.Function.Name, tc.Function.Arguments})
			tcs = append(tcs, map[string]any{"id": tc.ID, "type": "function", "function": map[string]any{"name": tc.Function.Name, "arguments": tc.Function.Arguments}})
		}
		msgs = append(msgs, map[string]any{"role": "assistant", "content": content, "tool_calls": tcs})
		outs, err := e.runCalls(ctx, calls)
		if err != nil {
			return err
		}
		for i, c := range calls {
			msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": c.ID, "content": outs[i]})
		}
		if turn == maxTurns {
			msgs = append(msgs, map[string]any{"role": "user", "content": budgetMsg})
		}
	}
}

func jsonParams(sp toolSpec) map[string]any {
	p := map[string]any{"type": "object", "properties": sp.Props}
	if len(sp.Required) > 0 {
		p["required"] = sp.Required
	}
	return p
}

// parseLenientJSON accepts a bare object, one in code fences, or one
// surrounded by prose.
func parseLenientJSON(s string, dst any) error {
	s = strings.TrimSpace(s)
	if err := json.Unmarshal([]byte(s), dst); err == nil {
		return nil
	}
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return fmt.Errorf("no JSON object in reply (%d chars): %s", len(s), truncate(s, 200))
	}
	if err := json.Unmarshal([]byte(s[i:j+1]), dst); err != nil {
		return fmt.Errorf("parse JSON reply: %w", err)
	}
	return nil
}

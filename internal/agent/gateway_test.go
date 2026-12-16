package agent

import "testing"

func TestRoute(t *testing.T) {
	g := &Gateway{endpoints: map[string][]string{
		"claude-opus-5.5":   {"/v1/messages", "/chat/completions"},
		"gpt-6.3-astra":     {"/responses", "ws:/responses"},
		"gemini-4-hydrogen": {"/chat/completions"},
		"gpt-4.1":           nil,
	}}
	e := &Env{Gateway: g}
	cases := map[string]route{
		"claude-opus-5.5":   routeMessages,
		"claude-new-model":  routeMessages, // claude-* always uses Messages
		"gpt-6.3-astra":     routeResponses,
		"gemini-4-hydrogen": routeChat,
		"gpt-4.1":           routeChat,
		"not-in-catalog":    routeMessages,
	}
	for model, want := range cases {
		if got := e.route(model); got != want {
			t.Errorf("route(%q) = %d, want %d", model, got, want)
		}
	}
	if got := (&Env{}).route("gpt-6.3-astra"); got != routeMessages {
		t.Errorf("without a gateway everything should use Messages, got %d", got)
	}
}

func TestParseLenientJSON(t *testing.T) {
	var v struct{ A int }
	for _, s := range []string{`{"A":1}`, "```json\n{\"A\":1}\n```", `Here it is: {"A":1} done`} {
		v.A = 0
		if err := parseLenientJSON(s, &v); err != nil || v.A != 1 {
			t.Errorf("parseLenientJSON(%q) = %v, A=%d", s, err, v.A)
		}
	}
	if err := parseLenientJSON("no json", &v); err == nil {
		t.Error("want error for text without JSON")
	}
}

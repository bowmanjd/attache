package web_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
)

// llamaServerCompat is how the README says to send thinking levels to llama-server.
var llamaServerCompat = map[string]any{
	"supportsDeveloperRole": false,
	"thinkingFormat":        "chat-template",
	"chatTemplateKwargs": map[string]any{
		"enable_thinking":  map[string]any{"$var": "thinking.enabled"},
		"reasoning_effort": map[string]any{"$var": "thinking.effort"},
	},
}

type modelRequest struct {
	Model  string `json:"model"`
	Kwargs struct {
		EnableThinking  *bool  `json:"enable_thinking"`
		ReasoningEffort string `json:"reasoning_effort"`
	} `json:"chat_template_kwargs"`
}

func (r modelRequest) String() string {
	thinks := "unset"
	if r.Kwargs.EnableThinking != nil {
		thinks = fmt.Sprint(*r.Kwargs.EnableThinking)
	}
	return fmt.Sprintf("%s thinking=%s effort=%s", r.Model, thinks, r.Kwargs.ReasoningEffort)
}

func (p *webMockProxy) recordRequest(w http.ResponseWriter, r *http.Request) {
	var req modelRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","model":"smart","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello."},"finish_reason":null}]}

data: {"id":"1","object":"chat.completion.chunk","model":"smart","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`)
}

// The fake pi cannot show whether pi passes a level on to the model server.
func TestRealPiSendsTheThinkingLevel(t *testing.T) {
	pi := os.Getenv("ATTACHE_TEST_PI")
	if pi == "" {
		t.Skip("ATTACHE_TEST_PI does not name a pi binary")
	}
	e := newThinkingEnvWith(t, pi)
	sent := func(what, want string) {
		t.Helper()
		e.proxy.mu.Lock()
		defer e.proxy.mu.Unlock()
		if len(e.proxy.requests) == 0 {
			t.Fatalf("%s: pi sent no request", what)
		}
		got := slices.Clone(e.proxy.requests)
		e.proxy.requests = nil
		if last := got[len(got)-1].String(); last != want {
			t.Errorf("%s: pi sent %q, want %q", what, last, want)
		}
	}

	e.startChat("xhigh")
	sent("new chat at xhigh", "smart thinking=true effort=xhigh")
	id := e.startChat("off")
	sent("new chat at off", "smart thinking=false effort=none")

	// From here on the same agent process keeps running.
	for _, level := range []string{"low", "medium", "high", "xhigh"} {
		e.do(http.MethodPost, "/ui/conversations/"+id+"/model", url.Values{"thinking": {level}})
		e.send(id, "Think again")
		sent("after choosing "+level, "smart thinking=true effort="+level)
	}

	e.do(http.MethodPost, "/ui/thinking-settings", url.Values{"level:smart-pi": {"off"}, "level:fast": {"low"}})
	e.load("smart-pi")
	e.send(id, "Hello, other model")
	sent("after another Shared Model was loaded", "smart thinking=false effort=none")

	e.do(http.MethodPost, "/ui/conversations/"+id+"/model", url.Values{"model": {"fast"}})
	e.send(id, "Be quick")
	sent("after switching to Fast", "fast thinking=true effort=low")
}

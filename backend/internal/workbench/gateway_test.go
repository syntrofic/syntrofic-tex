package workbench

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestChatCompletionsRelaysBrowserToolHistory(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := fixtureRequest(t, w, r, "/v1/chat/completions")
		if body == "" {
			return
		}
		switch calls.Add(1) {
		case 1:
			if !strings.Contains(body, `"include_usage":true`) || !strings.Contains(body, `"name":"get_lines"`) {
				t.Errorf("missing requested usage or tool schema: %s", body)
			}
			fixtureSSE(w,
				`{"choices":[{"index":0,"delta":{"reasoning_content":"Plan"},"finish_reason":null}]}`,
				`{"choices":[{"index":0,"delta":{"content":"Reading"},"finish_reason":null}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_read","function":{"name":"get_lines","arguments":"{\"path\":\"main.tex\","}},{"index":1,"id":"call_extra","function":{"name":"get_file","arguments":"{\"path\":\"other.tex\"}"}}]},"finish_reason":null}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"start\":1,\"end\":2}"}}]},"finish_reason":"tool_calls"}]}`,
				`{"choices":[],"usage":{"total_tokens":21}}`, "[DONE]")
		case 2:
			if !strings.Contains(body, `"tool_call_id":"call_read"`) || !strings.Contains(body, "Current TeX content") {
				t.Errorf("browser tool result was not forwarded: %s", body)
			}
			fixtureSSE(w, `{"choices":[{"index":0,"delta":{"content":"Found the document."},"finish_reason":"stop"}]}`, "[DONE]")
		default:
			t.Errorf("unexpected provider call")
		}
	}))
	defer server.Close()
	service := testService(t, server.URL, "chat")
	user := uiMessage{ID: "user-one", Role: "user", Parts: []uiPart{{Type: "text", Text: "Check the file"}}}
	first := testChatStep(t, service, []uiMessage{user}, 1)
	for _, want := range []string{`"type":"reasoning-start"`, `"delta":"Plan"`, `"type":"text-start"`,
		`"type":"tool-input-delta"`, `"input":{"path":"main.tex","start":1,"end":2}`, `"type":"finish-step"`} {
		if !strings.Contains(first, want) {
			t.Fatalf("missing %q from browser stream: %s", want, first)
		}
	}
	if strings.Contains(first, "call_extra") {
		t.Fatalf("over-budget tool reached the browser: %s", first)
	}
	next := testChatStep(t, service, []uiMessage{user, {
		ID: "assistant-one", Role: "assistant",
		Parts: []uiPart{{Type: "step-start"}, {Type: "text", Text: "Reading"},
			{Type: "tool-get_lines", State: "output-available", ToolCallID: "call_read",
				Input:  json.RawMessage(`{"path":"main.tex","start":1,"end":2}`),
				Output: json.RawMessage(`{"lines":[{"content":"Current TeX content"}]}`)}},
	}}, 2)
	if !strings.Contains(next, "Found the document.") || calls.Load() != 2 {
		t.Fatalf("tool continuation did not finish: %s", next)
	}
}

func TestResponsesUsesBoundItemsWithoutLeakingAcrossAccounts(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := fixtureRequest(t, w, r, "/v1/responses")
		if body == "" {
			return
		}
		switch calls.Add(1) {
		case 1:
			if !strings.Contains(body, `"type":"input_file"`) || !strings.Contains(body, `"filename":"proof.pdf"`) {
				t.Errorf("PDF did not reach the Responses API inline: %s", body)
			}
			fixtureSSE(w,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_fixture","type":"reasoning","summary":[]}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_fixture","type":"function_call","call_id":"call_fixture","name":"get_problems","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_fixture","delta":"{"}`,
				`{"type":"response.function_call_arguments.done","output_index":1,"item_id":"fc_fixture","arguments":"{}"}`,
				`{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","usage":{"total_tokens":13}}}`)
		case 2:
			for _, want := range []string{`"id":"rs_fixture","type":"item_reference"`, `"id":"fc_fixture","type":"item_reference"`, `"type":"function_call_output"`, "Fixture compile log"} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q from the Responses continuation: %s", want, body)
				}
			}
			fixtureSSE(w,
				`{"type":"response.output_text.delta","item_id":"msg_fixture","delta":"Ready."}`,
				`{"type":"response.completed","response":{"id":"resp_next","status":"completed","usage":{"total_tokens":12}}}`)
		}
	}))
	defer server.Close()
	service := testService(t, server.URL, "responses")
	user := uiMessage{ID: "user-one", Role: "user", Parts: []uiPart{
		{Type: "text", Text: "Check this PDF"},
		{Type: "file", MediaType: "application/pdf", URL: "data:application/pdf;base64,JVBERi0=", Filename: "proof.pdf"},
	}}
	first := testChatStep(t, service, []uiMessage{user}, 1)
	metadata := func(item string) providerItem {
		t.Helper()
		for line := range strings.SplitSeq(first, "\n") {
			raw, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var event uiPart
			if json.Unmarshal([]byte(raw), &event) == nil && event.ProviderMetadata.Workbench.ID == item {
				return event.ProviderMetadata.Workbench
			}
		}
		t.Fatalf("missing signed item %q: %s", item, first)
		return providerItem{}
	}
	assistant := uiMessage{ID: "assistant-one", Role: "assistant", Parts: []uiPart{
		{Type: "reasoning"}, {Type: "tool-get_problems", State: "output-available", ToolCallID: "call_fixture",
			Input: json.RawMessage(`{}`), Output: json.RawMessage(`"Fixture compile log"`)},
	}}
	assistant.Parts[0].ProviderMetadata.Workbench = metadata("rs_fixture")
	assistant.Parts[1].CallProviderMetadata.Workbench = metadata("fc_fixture")
	replay := []uiMessage{user, assistant}
	result := testChatStep(t, service, replay, 2)
	if !strings.Contains(result, "Ready.") {
		t.Fatalf("Responses continuation was empty: %s", result)
	}
	converted, err := modelMessages(replay, knownTools(clientTools))
	if err != nil {
		t.Fatal(err)
	}
	stolen, _ := json.Marshal(service.responseMessages("other-account", converted))
	if strings.Contains(string(stolen), "item_reference") || strings.Contains(string(stolen), "rs_fixture") {
		t.Fatalf("a different user could reuse provider items: %s", stolen)
	}
}

func TestConfiguredServerSearchContinuesOneBrowserMessage(t *testing.T) {
	var generation atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			body := fixtureRequest(t, w, r, r.URL.Path)
			if body == "" {
				return
			}
			if generation.Add(1) == 1 {
				if !strings.Contains(body, `"name":"web_search"`) || strings.Contains(body, `"name":"web_fetch"`) {
					t.Errorf("the gateway did not limit the advertised server tools: %s", body)
				}
				fixtureSSE(w, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_search","function":{"name":"web_search","arguments":"{\"query\":\"fixture question\"}"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]")
			} else {
				if !strings.Contains(body, `"tool_call_id":"call_search"`) || !strings.Contains(body, "Fixture public article") {
					t.Errorf("gateway did not receive the server tool result: %s", body)
				}
				fixtureSSE(w, `{"choices":[{"index":0,"delta":{"content":"A fixture answer."},"finish_reason":"stop"}]}`, "[DONE]")
			}
		case "/search":
			if r.Header.Get("Authorization") != "Bearer search-fixture" {
				t.Errorf("invalid local search fixture credentials")
			}
			_, _ = fmt.Fprint(w, `{"results":[{"title":"Fixture public article","url":"https://example.org/article","content":"Search passage"},{"title":"Invalid link","url":"javascript:location.href"}]}`)
		case "/url-proxy":
			if r.URL.Query().Get("url") != "https://example.org/help" {
				t.Errorf("unapproved URL reached the local proxy")
				http.Error(w, "unapproved target", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, "<html><title>Fixture help</title><script>discard()</script><p>Page text</p></html>")
		case "/docs":
			fixtureSSE(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"Documentation fixture"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer local.Close()
	service := testService(t, local.URL, "chat")
	service.config.WebSearchKey = "search-fixture"
	service.config.WebSearchURL = local.URL + "/search"
	service.config.WebFetchProxyURL = local.URL + "/url-proxy"
	service.config.DocsMCPURL = local.URL + "/docs"
	stream := testChatStep(t, service, []uiMessage{{
		ID: "user", Role: "user", Parts: []uiPart{{Type: "text", Text: "Read the current source"}},
	}}, 2, "web_search")
	if !strings.Contains(stream, `"providerExecuted":true,"toolCallId":"call_search","type":"tool-output-available"`) ||
		strings.Contains(stream, "javascript:") || !strings.Contains(stream, "A fixture answer.") || generation.Load() != 2 {
		t.Fatalf("server tool did not continue the same reply safely: %s", stream)
	}
	page := service.webFetch(t.Context(), "https://example.org/help")
	if !strings.Contains(page.text, "Page text") || strings.Contains(page.text, "discard") {
		t.Fatalf("public page escaped text extraction: %v", page)
	}
	if blocked := service.webFetch(t.Context(), "https://127.0.0.1/"); !strings.Contains(blocked.text, "Could not") {
		t.Fatalf("nonpublic address passed the proxy's application check: %v", blocked)
	}
	if docs := service.docsSearch(t.Context(), "settings"); !strings.Contains(docs.text, "Documentation fixture") {
		t.Fatalf("local MCP docs fixture did not return its output: %v", docs)
	}
}

func TestLongConversationKeepsRecentTurns(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := fixtureRequest(t, w, r, "/v1/chat/completions")
		if !strings.Contains(body, "Earlier question") || strings.Contains(body, "Newest question") {
			t.Error("compaction sent the wrong part of the conversation")
		}
		fixtureSSE(w, `{"choices":[{"index":0,"delta":{"content":"The earlier goal was documented."},"finish_reason":"stop"}]}`, "[DONE]")
	}))
	defer provider.Close()
	service := testService(t, provider.URL, "chat")
	chat := []uiMessage{
		{ID: "old", Role: "user", Parts: []uiPart{{Type: "text", Text: "Earlier question " + strings.Repeat("文", 100000)}}},
		{ID: "prior", Role: "assistant", Parts: []uiPart{{Type: "text", Text: "An earlier answer."}}},
		{ID: "now", Role: "user", Parts: []uiPart{{Type: "text", Text: "Newest question"}}},
	}
	result := service.compactHistory(t.Context(), "", chat, "")
	if result == nil || result.upTo != "prior" || len(result.messages) != 1 ||
		result.messages[0].ID != "now" || !strings.Contains(result.summary, "earlier goal") {
		t.Fatalf("wrong recent conversation: %+v", result)
	}
}

func testService(t *testing.T, base, mode string) *Service {
	t.Helper()
	service, err := New(&sql.DB{}, Config{Enabled: true, Model: "fixture", BaseURL: base + "/v1", APIKey: "fixture-key", APIMode: mode})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func testChatStep(t *testing.T, service *Service, messages []uiMessage, budget int, available ...string) string {
	t.Helper()
	if err := validateMessages(messages); err != nil {
		t.Fatal(err)
	}
	tools, serverTools, prompt := service.configuredTools(available)
	converted, err := modelMessages(messages, knownTools(tools))
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	ui := &uiStream{w: w, controller: http.NewResponseController(w), service: service, budget: budget}
	model, _ := service.chooseModel(messages)
	if finish, err := service.runChat(t.Context(), ui, model, prompt, converted, tools, serverTools); err != nil || finish == "" {
		t.Fatalf("model stream failed: %q / %v\n%s", finish, err, w.Body.String())
	}
	return w.Body.String()
}

func fixtureRequest(t *testing.T, w http.ResponseWriter, r *http.Request, expectedPath string) string {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.Path != expectedPath || r.Header.Get("Authorization") != "Bearer fixture-key" {
		t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected request", http.StatusBadRequest)
		return ""
	}
	var body json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decode gateway request: %v", err)
		http.Error(w, "invalid request", http.StatusBadRequest)
		return ""
	}
	return string(body)
}

func fixtureSSE(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, line := range lines {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", line)
		w.(http.Flusher).Flush()
	}
}

func TestWorkbenchPolishHelpers(t *testing.T) {
	sse := "event: message\ndata: {\"id\":1,\"result\":{\"ok\":true}}\n\n"
	got := mcpSearchResult(strings.NewReader(sse), false)
	if string(got) != `{"ok":true}` {
		t.Fatalf("mcpSearchResult body SSE sniff = %q", got)
	}

	title, body := plainHTML("<html><head><title>Doc</title></head><body><h1>Head</h1><p>First line</p><p>Second line</p></body></html>")
	if title != "Doc" || body != "Head\nFirst line\nSecond line" {
		t.Fatalf("plainHTML = (%q, %q)", title, body)
	}

	condensed := condensedToolOutput("get_file", json.RawMessage(`{"path":"chapters/a.tex"}`), nil)
	if !strings.Contains(condensed, "chapters/a.tex") {
		t.Fatalf("condensed get_file missing path: %q", condensed)
	}
	condensedCompile := condensedToolOutput("run_compile", nil, json.RawMessage(`{"status":"failure","errors":[{"file":"main.tex","raw":"very bulky raw log"}]}`))
	if strings.Contains(condensedCompile, "very bulky raw log") || !strings.Contains(condensedCompile, "main.tex") {
		t.Fatalf("condensed run_compile unexpected: %q", condensedCompile)
	}

	for _, blocked := range []string{
		"http://127.0.0.1/",
		"http://[::1%25lo0]/",
		"http://0x7f.0.0.1/",
		"http://100.64.0.1/",
		"http://intranet/",
		"http://example.org/bad\x00path",
	} {
		if _, ok := publicTarget(blocked); ok {
			t.Fatalf("publicTarget unexpectedly accepted %q", blocked)
		}
	}
	if u, ok := publicTarget("https://example.org/help"); !ok || u.Host != "example.org" {
		t.Fatalf("publicTarget rejected valid public target: %v %v", u, ok)
	}
	if est := estimateTurnTokens("sys", []modelMessage{{role: "user", parts: []modelPart{{kind: "text", content: "hello"}}}}, 20); est < 6 {
		t.Fatalf("estimateTurnTokens = %d, want >= 6", est)
	}
}

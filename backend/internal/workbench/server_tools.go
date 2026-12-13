package workbench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

type serverTool func(context.Context, json.RawMessage) toolOutput

type toolOutput struct {
	output any
	text   string
}

const toolResponseLimit = 2 << 20

func (s *Service) configuredTools(enabled []string) ([]Tool, map[string]serverTool, string) {
	tools := slices.Clone(clientTools)
	server := map[string]serverTool{}
	prompt := workbenchPrompt
	toolHTTP := func(name, description, argument string, run func(context.Context, string) toolOutput) {
		if !slices.Contains(enabled, name) {
			return
		}
		definition := tool(name, description, properties{argument: stringProperty("The " + argument + ".")}, argument)
		tools = append(tools, definition)
		server[name] = func(ctx context.Context, raw json.RawMessage) toolOutput {
			var input map[string]string
			if err := json.Unmarshal(raw, &input); err != nil || len(input[argument]) > 4096 || strings.TrimSpace(input[argument]) == "" {
				return toolOutput{output: wireObject{"error": "invalid_input"}, text: "The tool needs a valid " + argument + "."}
			}
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return run(ctx, input[argument])
		}
	}
	if s.config.WebSearchKey != "" {
		toolHTTP("web_search", "Search for up-to-date public information and return passages with their sources.", "query", s.webSearch)
	}
	if s.config.DocsMCPURL != "" {
		toolHTTP("search_docs", "Search the editor's help pages about its features, settings, projects, accounts or administration.", "query", s.docsSearch)
	}
	if s.config.WebFetchProxyURL != "" {
		toolHTTP("web_fetch", "Read a public web page through the configured URL proxy.", "url", s.webFetch)
	}
	if server["web_search"] != nil || server["web_fetch"] != nil {
		prompt += "\n\nToday is " + time.Now().UTC().Format(time.DateOnly) + ". Cite sources used from the available web tools."
	}
	if server["search_docs"] != nil {
		prompt += "\n\nUse search_docs for questions about this editor. Cite the relevant help pages."
	}
	return tools, server, prompt
}

func (s *Service) toolRequest(ctx context.Context, method, target, accept, key string, data any) (*http.Response, error) {
	var body io.Reader
	if data != nil {
		payload, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return s.toolHTTP.Do(req)
}

type webResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

func (s *Service) webSearch(ctx context.Context, query string) toolOutput {
	action := wireObject{"type": "search", "query": query}
	values := wireObject{"action": action, "sources": []any{}, "results": []any{}}
	fail := func() toolOutput {
		values["error"] = "web_search_failed"
		return toolOutput{output: values, text: "The web search failed."}
	}
	target := s.config.WebSearchURL
	if target == "" {
		target = "https://api.tavily.com/search"
	}
	target, err := configuredURL(target)
	if err != nil {
		return fail()
	}
	depth := "basic"
	if s.config.WebSearchDepth == "advanced" {
		depth = "advanced"
	}
	limit := s.config.WebSearchResults
	if limit <= 0 {
		limit = 5
	}
	limit = min(20, limit)
	key := s.config.WebSearchKey
	response, err := s.toolRequest(ctx, http.MethodPost, target, "application/json", key, wireObject{
		"query": query, "api_key": key, "search_depth": depth, "max_results": limit, "include_answer": false,
	})
	if err != nil {
		return fail()
	}
	defer response.Body.Close()
	var decoded struct {
		Results []webResult `json:"results"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, toolResponseLimit)).Decode(&decoded) != nil {
		return fail()
	}
	results := []webResult{}
	sources := []wireObject{}
	lines := []string{}
	for _, result := range decoded.Results {
		if len(results) >= limit {
			break
		}
		if _, ok := publicTarget(result.URL); !ok {
			continue
		}
		if result.Title == "" {
			result.Title = result.URL
		}
		result.Title, result.Content = clipRunes(result.Title, 400), clipRunes(result.Content, 8000)
		results = append(results, result)
		sources = append(sources, wireObject{"type": "url", "url": result.URL, "title": result.Title})
		lines = append(lines, "## ["+result.Title+"]("+result.URL+")\n\n"+result.Content)
	}
	values["sources"], values["results"] = sources, results
	text := strings.Join(lines, "\n\n")
	if text == "" {
		text = "No results."
	}
	return toolOutput{output: values, text: text}
}

func (s *Service) docsSearch(ctx context.Context, query string) toolOutput {
	failed := toolOutput{output: wireObject{"content": []any{}, "error": "docs_search_failed"}, text: "Documentation search failed."}
	target, err := configuredURL(s.config.DocsMCPURL)
	if err != nil {
		return failed
	}
	response, err := s.toolRequest(ctx, http.MethodPost, target, "application/json, text/event-stream", "", wireObject{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": wireObject{"name": "searchDocumentation", "arguments": wireObject{"query": query}},
	})
	if err != nil {
		return failed
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return failed
	}
	data := io.LimitReader(response.Body, toolResponseLimit)
	body := mcpSearchResult(data, strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream"))
	if len(body) == 0 {
		return failed
	}
	return toolOutput{output: body, text: clipRunes(string(body), 40000)}
}

func mcpSearchResult(reader io.Reader, sse bool) json.RawMessage {
	raw, err := io.ReadAll(io.LimitReader(reader, toolResponseLimit))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var packet struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	trimmed := bytes.TrimSpace(raw)
	if !sse && bytes.HasPrefix(trimmed, []byte("{")) {
		if err := json.Unmarshal(trimmed, &packet); err == nil && packet.ID == 1 {
			return packet.Result
		}
		return nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), toolResponseLimit)
	for scanner.Scan() {
		message, valid := strings.CutPrefix(scanner.Text(), "data:")
		if valid && json.Unmarshal([]byte(strings.TrimSpace(message)), &packet) == nil && packet.ID == 1 {
			return packet.Result
		}
	}
	return nil
}

func (s *Service) webFetch(ctx context.Context, target string) toolOutput {
	failed := toolOutput{output: wireObject{"url": target, "error": "web_fetch_failed"}, text: "Could not read the public page."}
	source, ok := publicTarget(target)
	if !ok {
		return failed
	}
	proxy, err := configuredURL(s.config.WebFetchProxyURL)
	if err != nil {
		return failed
	}
	// The operator-configured URL proxy, not this process, resolves, checks
	// and dials the public destination and its redirects.
	value := url.Values{"url": {source.String()}}
	response, err := s.toolRequest(ctx, http.MethodGet, proxy+"?"+value.Encode(), "", "", nil)
	if err != nil {
		return failed
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		failed.output.(wireObject)["status"] = response.StatusCode
		return failed
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	isHTML := mediaType == "text/html" || mediaType == "application/xhtml+xml"
	if !strings.HasPrefix(mediaType, "text/") && !isHTML && !strings.HasSuffix(mediaType, "+xml") &&
		!strings.HasSuffix(mediaType, "+json") && mediaType != "application/json" && mediaType != "application/xml" {
		return toolOutput{output: wireObject{
			"url": target, "error": "unsupported_content_type", "contentType": mediaType,
		}, text: "The public page does not contain readable text."}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, toolResponseLimit))
	if err != nil {
		return failed
	}
	title, content := "", strings.ToValidUTF8(string(data), "\uFFFD")
	if isHTML {
		title, content = plainHTML(content)
	}
	length := len(content)
	content = clipRunes(content, 40000)
	heading := title
	if heading == "" {
		heading = target
	}
	page := "# " + heading + "\nURL: " + target + "\n\n" + content
	if len(content) < length {
		page += "\n\n[Showing the first " + strconv.Itoa(40000) + " characters]"
	}
	return toolOutput{output: wireObject{"url": target, "title": title, "content": content, "length": length}, text: page}
}

func publicTarget(target string) (*url.URL, bool) {
	address, err := url.Parse(target)
	if err != nil || address.User != nil || address.Hostname() == "" || address.Scheme != "https" && address.Scheme != "http" {
		return nil, false
	}
	host := strings.TrimSuffix(strings.ToLower(address.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return nil, false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return nil, false
		}
	}
	return address, true
}

func plainHTML(page string) (string, string) {
	tokenizer := html.NewTokenizer(strings.NewReader(page))
	title, content := strings.Builder{}, strings.Builder{}
	drop, inTitle := "", false
	isBlock := func(tag string) bool {
		switch tag {
		case "p", "div", "br", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "blockquote", "section", "article", "header", "footer":
			return true
		}
		return false
	}
	normalizeLines := func(raw string) string {
		var out []string
		for line := range strings.SplitSeq(raw, "\n") {
			if compact := strings.Join(strings.Fields(line), " "); compact != "" {
				out = append(out, compact)
			}
		}
		return strings.Join(out, "\n")
	}
	for {
		switch next := tokenizer.Next(); next {
		case html.ErrorToken:
			return strings.Join(strings.Fields(title.String()), " "), normalizeLines(content.String())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if drop != "" {
				if next == html.EndTagToken && tag == drop {
					drop = ""
				}
				continue
			}
			if next == html.StartTagToken {
				switch tag {
				case "script", "style", "noscript", "template", "textarea", "option":
					drop = tag
				case "title":
					inTitle = true
				}
			} else if tag == "title" {
				inTitle = false
			}
			if isBlock(tag) && !inTitle {
				content.WriteByte('\n')
			}
		case html.TextToken:
			if drop == "" {
				data := tokenizer.Text()
				if inTitle {
					title.Write(data)
				} else {
					content.Write(data)
					content.WriteByte(' ')
				}
			}
		}
	}
}

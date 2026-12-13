package webpages

import (
	"html/template"
	"io"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
)

func htmlPolicy() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements(strings.Fields("a abbr address article aside b blockquote br caption code col colgroup dd del details div dl dt em figure figcaption h1 h2 h3 h4 h5 h6 hr i img ins kbd li main ol p pre s section small span strong sub summary sup table tbody td tfoot th thead time tr u ul video source iframe")...)
	p.AllowAttrs("aria-describedby", "aria-hidden", "aria-label", "class", "dir", "id", "lang", "role", "title", "translate").Globally()
	p.AllowAttrs("href", "name", "target", "rel").OnElements("a")
	p.AllowAttrs("alt", "decoding", "height", "loading", "src", "srcset", "width").OnElements("img")
	p.AllowAttrs("allowfullscreen", "frameborder", "height", "loading", "referrerpolicy", "src", "title", "width").OnElements("iframe")
	p.AllowAttrs("colspan", "rowspan", "headers").OnElements("td", "th")
	p.AllowAttrs("abbr", "scope").OnElements("th")
	p.AllowAttrs("datetime").OnElements("time")
	p.AllowAttrs("controls", "height", "poster", "src", "width").OnElements("video")
	p.AllowAttrs("src", "type").OnElements("source")
	p.AllowRelativeURLs(true)
	p.AllowURLSchemes("http", "https", "mailto")
	p.RequireNoReferrerOnLinks(true)
	p.AllowStyles("text-align", "color", "background-color", "font-size", "font-weight", "font-style", "margin-left", "width", "height").Globally()
	return p
}

func (s *LearnWiki) sanitize(page string) template.HTML {
	input := html.NewTokenizer(strings.NewReader(page))
	var adjusted strings.Builder
	for {
		typ := input.Next()
		if typ == html.ErrorToken {
			if input.Err() != io.EOF {
				return ""
			}
			break
		}
		if typ != html.StartTagToken && typ != html.SelfClosingTagToken {
			adjusted.Write(input.Raw())
			continue
		}
		tag := input.Token()
		basePrefix := strings.TrimRight(s.base.String(), "/")
		for i, attribute := range tag.Attr {
			if tag.Data == "a" && attribute.Key == "href" {
				if rest, ok := strings.CutPrefix(attribute.Val, "/learn/"); ok && !strings.HasPrefix(rest, "latex/") && !strings.HasPrefix(rest, "how-to/") {
					tag.Attr[i].Val = "/learn/latex/" + rest
				}
			}
			if (tag.Data == "img" || tag.Data == "video" || tag.Data == "source") &&
				(attribute.Key == "src" || (tag.Data == "video" && attribute.Key == "poster")) &&
				strings.HasPrefix(attribute.Val, "/learn-scripts/") {
				tag.Attr[i].Val = basePrefix + attribute.Val
			}
			if tag.Data == "img" && attribute.Key == "srcset" && strings.Contains(attribute.Val, "/learn-scripts/") {
				tag.Attr[i].Val = rewriteSrcset(basePrefix, attribute.Val)
			}
			if tag.Data == "iframe" && attribute.Key == "src" && !strings.HasPrefix(attribute.Val, "https://www.youtube-nocookie.com/embed/") && !strings.HasPrefix(attribute.Val, "https://www.youtube.com/embed/") {
				tag.Attr[i].Val = ""
			}
		}
		adjusted.WriteString(tag.String())
	}
	return template.HTML(s.policy.Sanitize(adjusted.String()))
}

func rewriteSrcset(basePrefix, raw string) string {
	candidates := strings.Split(raw, ",")
	for i, candidate := range candidates {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if strings.HasPrefix(fields[0], "/learn-scripts/") {
			fields[0] = basePrefix + fields[0]
			candidates[i] = strings.Join(fields, " ")
		}
	}
	return strings.Join(candidates, ", ")
}

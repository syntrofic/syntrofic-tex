package templates

import (
	"bytes"
	"html"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	nethtml "golang.org/x/net/html"
)

type presentation int

const (
	plainText presentation = iota
	linksOnly
	richText
)

var markdownParser = goldmark.New(goldmark.WithExtensions(extension.GFM))

var richElements = map[string]bool{
	"a": true, "p": true, "blockquote": true, "ul": true, "ol": true, "li": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"em": true, "strong": true, "del": true, "code": true, "pre": true, "hr": true,
}

// PlainText converts a template's markdown by the gallery's presentation rules.
func PlainText(source string) string { return markdown(source, plainText) }

// Goldmark omits raw HTML and unsafe URLs; this final allowlist matches the
// markup displayed in the gallery and on template detail pages.
func markdown(source string, style presentation) string {
	var rendered bytes.Buffer
	if err := markdownParser.Convert([]byte(source), &rendered); err != nil {
		return ""
	}
	tokens := nethtml.NewTokenizer(&rendered)
	var output strings.Builder
	for {
		kind := tokens.Next()
		switch kind {
		case nethtml.ErrorToken:
			return strings.TrimSpace(output.String())
		case nethtml.TextToken:
			if style == plainText {
				output.Write(tokens.Text())
			} else {
				output.WriteString(html.EscapeString(string(tokens.Text())))
			}
		case nethtml.StartTagToken, nethtml.EndTagToken, nethtml.SelfClosingTagToken:
			if style == plainText {
				continue
			}
			token := tokens.Token()
			if token.Data != "a" && (style != richText || !richElements[token.Data]) {
				continue
			}
			if token.Data == "del" {
				token.Data = "s"
			}
			if token.Data == "a" && kind == nethtml.StartTagToken {
				attrs := token.Attr[:0]
				for _, attr := range token.Attr {
					if attr.Key == "href" && safeTemplateLink(attr.Val) {
						attrs = append(attrs, attr)
					}
				}
				token.Attr = attrs
			} else {
				token.Attr = nil
			}
			output.WriteString(token.String())
		}
	}
}

func safeTemplateLink(href string) bool {
	trimmed := strings.TrimSpace(href)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "mailto:") {
		return true
	}
	if strings.HasPrefix(trimmed, "#") {
		return true
	}
	return strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") && !strings.Contains(trimmed, "\\")
}

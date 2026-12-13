package openin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxFormBytes = 50 << 20
	maxJSONBytes = 50 << 20
	maxSnipURIs  = 50
)

type sourceFile struct {
	URL  string
	Name string
}

type params struct {
	Snippet     *string
	Files       []sourceFile
	ZIP         string
	Engine      string
	Main        string
	ProjectName string
}

func parseParams(w http.ResponseWriter, r *http.Request) (params, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return params{}, invalid("invalid Open in Overleaf parameters")
	}
	values := knownParameters(query)
	if r.Method == http.MethodPost {
		body, err := postParameters(w, r)
		if err != nil {
			return params{}, err
		}
		for key, value := range body {
			values[key] = value
		}
	}
	first := func(key string) string { return values.Get(key) }
	p := params{ZIP: first("zip_uri"), Engine: first("engine"), Main: first("main_document"), ProjectName: first("name")}
	if p.ProjectName == "" {
		p.ProjectName = first("project_name")
	}
	if values.Has("encoded_snip") {
		encoded := first("encoded_snip")
		body, err := url.QueryUnescape(encoded)
		if err != nil {
			body = strings.ReplaceAll(encoded, "+", " ")
		}
		p.Snippet = &body
	} else if values.Has("snip") {
		body := first("snip")
		p.Snippet = &body
	}
	uris, names := values["snip_uri"], values["snip_name"]
	if p.ZIP == "" && len(uris) > maxSnipURIs {
		return params{}, invalid("too many snip_uri entries (maximum 50)")
	}
	for i, uri := range uris {
		if uri != "" {
			file := sourceFile{URL: uri}
			if i < len(names) {
				file.Name = names[i]
			}
			p.Files = append(p.Files, file)
		}
	}
	if p.ZIP == "" && len(p.Files) == 0 && p.Snippet == nil {
		return params{}, invalid("no snippet, snip_uri or zip_uri provided")
	}
	return p, nil
}

var supportedParams = []string{"snip", "encoded_snip", "snip_uri", "snip_name", "zip_uri", "engine", "main_document", "name", "project_name"}

func knownParameters(values url.Values) url.Values {
	result := make(url.Values, len(supportedParams))
	for _, name := range supportedParams {
		data := append(append([]string(nil), values[name]...), values[name+"[]"]...)
		if len(data) != 0 {
			result[name] = data
		}
	}
	return result
}

func postParameters(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil && r.ContentLength != 0 {
		return nil, invalid("invalid Open in Overleaf request format")
	}
	switch mediaType {
	case "", "application/x-www-form-urlencoded":
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		if err := r.ParseForm(); err != nil {
			return nil, invalid("invalid or oversized Open in Overleaf form")
		}
		return knownParameters(r.PostForm), nil
	case "application/json":
		var source map[string]json.RawMessage
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&source); err != nil || decoder.Decode(new(any)) != io.EOF {
			return nil, invalid("invalid or oversized Open in Overleaf request")
		}
		parsed := make(url.Values, len(supportedParams))
		for _, field := range supportedParams {
			for _, name := range []string{field, field + "[]"} {
				value, ok := source[name]
				if !ok {
					continue
				}
				var items []string
				if json.Unmarshal(value, &items) == nil && items != nil {
					parsed[name] = items
					continue
				}
				var scalar any
				if json.Unmarshal(value, &scalar) != nil {
					continue
				}
				switch typed := scalar.(type) {
				case string:
					parsed[name] = []string{typed}
				case float64, bool:
					if field == "snip" || field == "encoded_snip" {
						parsed[name] = []string{fmt.Sprint(typed)}
					}
				}
			}
		}
		return knownParameters(parsed), nil
	default:
		return nil, invalid("unsupported Open in Overleaf request format")
	}
}

type badInput string

func (e badInput) Error() string   { return string(e) }
func invalid(message string) error { return badInput(message) }

var errExpired = errors.New("This Open in Overleaf link has expired, please submit it again.")

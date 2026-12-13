package compilejobs

import (
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type WordCount struct {
	Encoding    string `json:"encode"`
	TextWords   int    `json:"textWords"`
	HeadWords   int    `json:"headWords"`
	Outside     int    `json:"outside"`
	Headers     int    `json:"headers"`
	Elements    int    `json:"elements"`
	MathInline  int    `json:"mathInline"`
	MathDisplay int    `json:"mathDisplay"`
	Errors      int    `json:"errors"`
	Messages    string `json:"messages"`
}

func (s *Service) wordCountHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	projectID := r.PathValue("projectID")
	file := r.URL.Query().Get("file")
	if file == "" {
		file = r.URL.Query().Get("rootResourcePath")
	}
	file = strings.TrimPrefix(file, "/")
	if file != "" && !validRelativePath(file) {
		http.Error(w, "Invalid TeX file path", http.StatusBadRequest)
		return
	}
	result, err := s.ProjectWordCount(r.Context(), userID, projectID, file)
	if errors.Is(err, errLargeInput) {
		http.Error(w, "Project sources exceed word count size limit", http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, projects.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Count WordCount `json:"texcount"`
	}{Count: result})
}

type wcMode uint8

const (
	wcPreamble wcMode = iota
	wcBody
	wcHead
	wcOutside
	wcFloat
)

// EvalWordCount counts words, headers, floats, and math expressions directly
// in Go from a project's snapshot without launching a sandboxed container.
func EvalWordCount(snapshot projects.Snapshot) (WordCount, error) {
	files := make(map[string][]byte, len(snapshot.Files))
	for _, f := range snapshot.Files {
		if f.Kind == "doc" || f.Content != nil {
			files[f.Path] = f.Content
		}
	}
	rootData, ok := files[snapshot.RootDocumentPath]
	if !ok {
		return WordCount{}, errors.New("root document missing from snapshot")
	}

	ev := &wordCountEvaluator{
		files:  files,
		active: make(map[string]bool),
		count:  WordCount{Encoding: "utf8"},
	}
	ev.active[snapshot.RootDocumentPath] = true
	src := string(rootData)
	startMode := wcBody
	if hasBeginDocument(src) {
		startMode = wcPreamble
	}
	ev.eval(snapshot.RootDocumentPath, src, startMode, true, 0)
	ev.count.Messages = ev.messages.String()
	return ev.count, nil
}

type wordCountEvaluator struct {
	files    map[string][]byte
	active   map[string]bool
	count    WordCount
	messages strings.Builder
}

func hasBeginDocument(src string) bool {
	i := 0
	for i < len(src) {
		switch src[i] {
		case '%':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case '\\':
			if i+1 >= len(src) {
				return false
			}
			if !isASCIILetter(src[i+1]) {
				i += 2
				continue
			}
			j := i + 1
			for j < len(src) && isASCIILetter(src[j]) {
				j++
			}
			cmd := src[i+1 : j]
			if cmd == "verb" {
				i = skipVerb(src, j)
				continue
			}
			if cmd == "begin" {
				env, next := readBracedArg(src, j)
				if env == "document" {
					return true
				}
				if isVerbatimEnv(env) {
					i = skipToEndEnv(src, next, env)
					continue
				}
			}
			i = j
		default:
			i++
		}
	}
	return false
}

func (e *wordCountEvaluator) eval(filePath, src string, mode wcMode, isRoot bool, depth int) {
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == '%' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if mode != wcPreamble {
			if ch == '$' {
				if i+1 < len(src) && src[i+1] == '$' {
					if mode != wcFloat {
						e.count.MathDisplay++
					}
					i = skipDisplayDollar(src, i+2)
					continue
				}
				if mode != wcFloat {
					e.count.MathInline++
				}
				i = skipInlineDollar(src, i+1)
				continue
			}
		}

		if ch == '\\' {
			if i+1 >= len(src) {
				break
			}
			nextChar := src[i+1]
			if !isASCIILetter(nextChar) {
				if mode != wcPreamble {
					if nextChar == '(' {
						if mode != wcFloat {
							e.count.MathInline++
						}
						i = skipUntilClosing(src, i+2, `\)`)
						continue
					}
					if nextChar == '[' {
						if mode != wcFloat {
							e.count.MathDisplay++
						}
						i = skipUntilClosing(src, i+2, `\]`)
						continue
					}
				}
				i += 2
				continue
			}

			j := i + 1
			for j < len(src) && isASCIILetter(src[j]) {
				j++
			}
			cmd := src[i+1 : j]
			i = e.handleCommand(filePath, src, cmd, j, &mode, isRoot, depth)
			if isRoot && mode == wcPreamble && cmd == "end" {
				// handled inside handleCommand if \end{document} returned len(src)
			}
			continue
		}

		if ch == '{' {
			end := findGroupEnd(src, i)
			e.eval(filePath, src[i+1:end], mode, false, depth)
			if end < len(src) {
				i = end + 1
			} else {
				i = end
			}
			continue
		}

		if mode == wcBody || mode == wcHead || mode == wcOutside {
			if isWordStartOrRune(src[i:]) {
				words, advance := scanWordRun(src[i:])
				e.addWords(mode, words)
				i += advance
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(src[i:])
		if size <= 0 {
			size = 1
		}
		i += size
	}
}

func (e *wordCountEvaluator) addWords(mode wcMode, n int) {
	if n <= 0 {
		return
	}
	switch mode {
	case wcBody:
		e.count.TextWords += n
	case wcHead:
		e.count.HeadWords += n
	case wcOutside:
		e.count.Outside += n
	}
}

func (e *wordCountEvaluator) handleCommand(filePath, src, cmd string, pos int, mode *wcMode, isRoot bool, depth int) int {
	switch cmd {
	case "verb":
		return skipVerb(src, pos)

	case "title":
		pos = skipOptionalStar(src, pos)
		pos = skipOptionalBrackets(src, pos)
		arg, next, ok := takeBracedGroup(src, pos)
		if ok {
			e.count.Headers++
			e.eval(filePath, arg, wcHead, false, depth)
			return next
		}
		return pos

	case "part", "chapter", "section", "subsection", "subsubsection", "paragraph", "subparagraph":
		pos = skipOptionalStar(src, pos)
		pos = skipOptionalBrackets(src, pos)
		arg, next, ok := takeBracedGroup(src, pos)
		if ok {
			if *mode != wcPreamble && *mode != wcFloat {
				e.count.Headers++
				e.eval(filePath, arg, wcHead, false, depth)
			}
			return next
		}
		return pos

	case "caption":
		pos = skipOptionalStar(src, pos)
		pos = skipOptionalBrackets(src, pos)
		arg, next, ok := takeBracedGroup(src, pos)
		if ok {
			if *mode != wcPreamble {
				e.eval(filePath, arg, wcOutside, false, depth)
			}
			return next
		}
		return pos

	case "footnote", "marginpar":
		pos = skipOptionalBrackets(src, pos)
		arg, next, ok := takeBracedGroup(src, pos)
		if ok {
			if *mode != wcPreamble {
				e.eval(filePath, arg, wcOutside, false, depth)
			}
			return next
		}
		return pos

	case "input", "include", "subfile":
		target, next := readIncludeTarget(src, pos)
		if target != "" {
			e.includeFile(filePath, target, *mode, depth)
		}
		return next

	case "begin":
		env, next := readBracedArg(src, pos)
		if env == "" {
			return pos
		}
		if env == "document" {
			*mode = wcBody
			return next
		}
		if isVerbatimEnv(env) {
			return skipToEndEnv(src, next, env)
		}
		if env == "math" {
			if *mode != wcPreamble && *mode != wcFloat {
				e.count.MathInline++
			}
			return skipToEndEnv(src, next, env)
		}
		if isDisplayMathEnv(env) {
			if *mode != wcPreamble && *mode != wcFloat {
				e.count.MathDisplay++
			}
			return skipToEndEnv(src, next, env)
		}
		if env == "figure" || env == "figure*" || env == "table" || env == "table*" {
			if *mode != wcPreamble {
				e.count.Elements++
				next = skipOptionalBrackets(src, next)
				body, after := extractEnvBody(src, next, env)
				e.eval(filePath, body, wcFloat, false, depth)
				return after
			}
			return skipToEndEnv(src, next, env)
		}
		if env == "tabular" || env == "tabular*" || env == "array" || env == "minipage" || env == "thebibliography" || env == "wrapfigure" {
			next = skipOptionalBrackets(src, next)
			if env == "tabular*" || env == "wrapfigure" {
				next = skipOptionalBrackets(src, next)
				_, next, _ = takeBracedGroup(src, next)
			}
			_, next, _ = takeBracedGroup(src, next)
		}
		return next

	case "end":
		env, next := readBracedArg(src, pos)
		if env == "" {
			return pos
		}
		if isRoot && env == "document" {
			return len(src)
		}
		return next

	case "item":
		return skipOptionalBrackets(src, pos)

	case "href", "textcolor", "colorbox":
		pos = skipOptionalBrackets(src, pos)
		_, pos, _ = takeBracedGroup(src, pos)
		arg, next, ok := takeBracedGroup(src, pos)
		if ok {
			e.eval(filePath, arg, *mode, false, depth)
			return next
		}
		return pos

	case "fcolorbox":
		pos = skipOptionalBrackets(src, pos)
		_, pos, _ = takeBracedGroup(src, pos)
		_, pos, _ = takeBracedGroup(src, pos)
		arg, next, ok := takeBracedGroup(src, pos)
		if ok {
			e.eval(filePath, arg, *mode, false, depth)
			return next
		}
		return pos

	case "newcommand", "renewcommand", "providecommand", "DeclareRobustCommand":
		pos = skipOptionalStar(src, pos)
		pos = skipSpaces(src, pos)
		if pos < len(src) && src[pos] == '{' {
			_, pos, _ = takeBracedGroup(src, pos)
		} else if pos < len(src) && src[pos] == '\\' {
			pos++
			for pos < len(src) && isASCIILetter(src[pos]) {
				pos++
			}
		}
		pos = skipOptionalBrackets(src, pos)
		pos = skipOptionalBrackets(src, pos)
		_, next, _ := takeBracedGroup(src, pos)
		return next

	case "def", "gdef", "edef", "xdef":
		for pos < len(src) && src[pos] != '{' && src[pos] != '\n' {
			pos++
		}
		_, next, _ := takeBracedGroup(src, pos)
		return next

	case "let":
		pos = skipSpaces(src, pos)
		for pos < len(src) && src[pos] != '\n' && src[pos] != '%' {
			pos++
		}
		return pos

	case "documentclass", "usepackage", "RequirePackage", "bibliographystyle",
		"bibliography", "addbibresource", "label", "ref", "eqref", "pageref",
		"autoref", "cref", "Cref", "cite", "citep", "citet", "citealp",
		"citeauthor", "citeyear", "nocite", "includegraphics", "url",
		"pagestyle", "thispagestyle", "pagenumbering", "setcounter",
		"addtocounter", "setlength", "addtolength", "vspace", "hspace",
		"phantom", "hphantom", "vphantom", "color", "inputencoding",
		"fontencoding", "selectlanguage", "usetikzlibrary", "graphicspath":
		pos = skipOptionalStar(src, pos)
		pos = skipOptionalBrackets(src, pos)
		pos = skipOptionalBrackets(src, pos)
		_, next, _ := takeBracedGroup(src, pos)
		return next
	}

	return pos
}

func (e *wordCountEvaluator) includeFile(currentFile, target string, mode wcMode, depth int) {
	if depth >= 32 {
		e.count.Errors++
		e.messages.WriteString("!!! Include depth exceeded: ")
		e.messages.WriteString(target)
		e.messages.WriteByte('\n')
		return
	}
	clean := strings.TrimSpace(target)
	clean = strings.Trim(clean, `"'`)
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.ReplaceAll(clean, "\\", "/")
	if clean == "" || strings.HasPrefix(clean, "/") || !validRelativePath(clean) {
		e.count.Errors++
		e.messages.WriteString("!!! Invalid included file path: ")
		e.messages.WriteString(target)
		e.messages.WriteByte('\n')
		return
	}

	candidates := []string{clean}
	if path.Ext(clean) == "" {
		candidates = append(candidates, clean+".tex")
	}
	if dir := path.Dir(currentFile); dir != "." {
		rel := path.Clean(path.Join(dir, clean))
		candidates = append(candidates, rel)
		if path.Ext(rel) == "" {
			candidates = append(candidates, rel+".tex")
		}
	}

	var resolved string
	var content []byte
	for _, cand := range candidates {
		if !validRelativePath(cand) {
			continue
		}
		if data, ok := e.files[cand]; ok {
			resolved, content = cand, data
			break
		}
	}
	if resolved == "" {
		e.count.Errors++
		e.messages.WriteString("!!! File not found: ")
		e.messages.WriteString(target)
		e.messages.WriteByte('\n')
		return
	}
	if e.active[resolved] {
		e.count.Errors++
		e.messages.WriteString("!!! Cyclic file inclusion: ")
		e.messages.WriteString(resolved)
		e.messages.WriteByte('\n')
		return
	}
	e.active[resolved] = true
	e.eval(resolved, string(content), mode, false, depth+1)
	delete(e.active, resolved)
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hangul, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r)
}

func isWordStartOrRune(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r != utf8.RuneError && (isCJK(r) || unicode.IsLetter(r) || unicode.IsNumber(r))
}

func scanWordRun(s string) (count int, advance int) {
	r, sz := utf8.DecodeRuneInString(s)
	if isCJK(r) {
		return 1, sz
	}
	i := sz
	for i < len(s) {
		nr, nsz := utf8.DecodeRuneInString(s[i:])
		if nr == utf8.RuneError {
			break
		}
		if isCJK(nr) {
			break
		}
		if unicode.IsLetter(nr) || unicode.IsNumber(nr) {
			i += nsz
			continue
		}
		if (nr == '-' || nr == '\'' || nr == '’') && i+nsz < len(s) {
			after, _ := utf8.DecodeRuneInString(s[i+nsz:])
			if !isCJK(after) && (unicode.IsLetter(after) || unicode.IsNumber(after)) {
				i += nsz
				continue
			}
		}
		break
	}
	return 1, i
}

func isVerbatimEnv(env string) bool {
	switch env {
	case "verbatim", "verbatim*", "lstlisting", "minted", "comment", "filecontents", "filecontents*", "tikzpicture":
		return true
	default:
		return false
	}
}

func isDisplayMathEnv(env string) bool {
	switch env {
	case "displaymath", "equation", "equation*", "align", "align*", "gather", "gather*",
		"multline", "multline*", "eqnarray", "eqnarray*", "flalign", "flalign*", "alignat", "alignat*":
		return true
	default:
		return false
	}
}

func skipSpaces(src string, pos int) int {
	for pos < len(src) {
		if src[pos] == ' ' || src[pos] == '\t' || src[pos] == '\r' || src[pos] == '\n' {
			pos++
			continue
		}
		if src[pos] == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		break
	}
	return pos
}

func skipOptionalStar(src string, pos int) int {
	if pos < len(src) && src[pos] == '*' {
		return pos + 1
	}
	return pos
}

func skipOptionalBrackets(src string, pos int) int {
	pos = skipSpaces(src, pos)
	if pos >= len(src) || src[pos] != '[' {
		return pos
	}
	depth := 0
	i := pos
	for i < len(src) {
		switch src[i] {
		case '\\':
			if i+1 < len(src) {
				i += 2
				continue
			}
		case '%':
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ']':
			if depth == 0 {
				return i + 1
			}
		}
		i++
	}
	return len(src)
}

func findGroupEnd(src string, openPos int) int {
	depth := 0
	i := openPos
	for i < len(src) {
		switch src[i] {
		case '\\':
			if i+1 < len(src) {
				i += 2
				continue
			}
		case '%':
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return len(src)
}

func takeBracedGroup(src string, pos int) (content string, next int, ok bool) {
	pos = skipSpaces(src, pos)
	if pos >= len(src) || src[pos] != '{' {
		return "", pos, false
	}
	end := findGroupEnd(src, pos)
	if end < len(src) {
		return src[pos+1 : end], end + 1, true
	}
	return src[pos+1 : end], end, true
}

func readBracedArg(src string, pos int) (string, int) {
	content, next, ok := takeBracedGroup(src, pos)
	if !ok {
		return "", pos
	}
	return strings.TrimSpace(content), next
}

func readIncludeTarget(src string, pos int) (string, int) {
	if arg, next, ok := takeBracedGroup(src, pos); ok {
		return strings.TrimSpace(arg), next
	}
	pos = skipSpaces(src, pos)
	start := pos
	for pos < len(src) && src[pos] != ' ' && src[pos] != '\t' && src[pos] != '\r' && src[pos] != '\n' && src[pos] != '%' && src[pos] != '{' && src[pos] != '}' {
		pos++
	}
	return src[start:pos], pos
}

func skipVerb(src string, pos int) int {
	pos = skipOptionalStar(src, pos)
	for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t') {
		pos++
	}
	if pos >= len(src) {
		return len(src)
	}
	delim, sz := utf8.DecodeRuneInString(src[pos:])
	if sz <= 0 {
		sz = 1
	}
	pos += sz
	for pos < len(src) {
		r, rsz := utf8.DecodeRuneInString(src[pos:])
		if rsz <= 0 {
			rsz = 1
		}
		pos += rsz
		if r == delim || r == '\n' {
			break
		}
	}
	return pos
}

func skipToEndEnv(src string, pos int, env string) int {
	_, next := extractEnvBody(src, pos, env)
	return next
}

func extractEnvBody(src string, pos int, env string) (string, int) {
	needle := `\end{` + env + `}`
	if idx := strings.Index(src[pos:], needle); idx >= 0 {
		return src[pos : pos+idx], pos + idx + len(needle)
	}
	return src[pos:], len(src)
}

func skipDisplayDollar(src string, pos int) int {
	for pos < len(src) {
		if src[pos] == '\\' && pos+1 < len(src) {
			pos += 2
			continue
		}
		if src[pos] == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if src[pos] == '$' && pos+1 < len(src) && src[pos+1] == '$' {
			return pos + 2
		}
		pos++
	}
	return len(src)
}

func skipInlineDollar(src string, pos int) int {
	for pos < len(src) {
		if src[pos] == '\\' && pos+1 < len(src) {
			pos += 2
			continue
		}
		if src[pos] == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if src[pos] == '\n' {
			j := pos + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r') {
				j++
			}
			if j < len(src) && src[j] == '\n' {
				// Blank line terminates unclosed inline math in TeX.
				return j
			}
		}
		if src[pos] == '$' {
			return pos + 1
		}
		pos++
	}
	return len(src)
}

func skipUntilClosing(src string, pos int, closing string) int {
	for pos < len(src) {
		if strings.HasPrefix(src[pos:], closing) {
			return pos + len(closing)
		}
		if src[pos] == '\\' && pos+1 < len(src) {
			pos += 2
			continue
		}
		if src[pos] == '%' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		pos++
	}
	return len(src)
}

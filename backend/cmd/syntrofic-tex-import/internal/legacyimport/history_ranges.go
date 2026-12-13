package legacyimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type historyMarks struct {
	Comments []historyComment  `json:"comments"`
	Changes  []historyTracking `json:"trackedChanges"`
}

type historySpan struct {
	Pos    int `json:"pos"`
	Length int `json:"length"`
}

func (r historySpan) end() int { return r.Pos + r.Length }

func (r historySpan) valid(body []uint16) bool {
	return r.Length >= 0 && r.Pos >= 0 && r.Pos <= len(body) && r.Length <= len(body)-r.Pos && boundary(body, r.Pos) && boundary(body, r.end())
}

type historyComment struct {
	ID       string        `json:"id"`
	Ranges   []historySpan `json:"ranges"`
	Resolved bool          `json:"resolved"`
}

type trackingProps struct {
	Type string    `json:"type"`
	User string    `json:"userId"`
	Time time.Time `json:"ts"`
}

type historyTracking struct {
	Range    historySpan   `json:"range"`
	Tracking trackingProps `json:"tracking"`
}

type scanOperation struct {
	Insert     *string        `json:"i"`
	Retain     *int           `json:"r"`
	CommentIDs []string       `json:"commentIds"`
	Tracking   *trackingProps `json:"tracking"`
	Remove     int            `json:"-"`
}

func decodeScan(raw json.RawMessage) (scanOperation, error) {
	var result scanOperation
	switch raw[0] {
	case '"':
		if json.Unmarshal(raw, &result.Insert) != nil {
			return result, errors.New("invalid historical insertion")
		}
	case '{':
		d := json.NewDecoder(strings.NewReader(string(raw)))
		d.DisallowUnknownFields()
		if d.Decode(&result) != nil || (result.Insert == nil) == (result.Retain == nil) || result.Retain != nil && *result.Retain <= 0 {
			return result, errors.New("invalid historical decorated scan operation")
		}
	default:
		var width int
		if json.Unmarshal(raw, &width) != nil || width == 0 {
			return result, errors.New("invalid historical scan width")
		}
		if width > 0 {
			result.Retain = &width
		} else {
			result.Remove = width
		}
	}
	if props := result.Tracking; props != nil && !validTracking(*props, result.Retain != nil) {
		return result, errors.New("invalid historical tracking information")
	}
	return result, nil
}

func validTracking(props trackingProps, allowNone bool) bool {
	return allowNone && props.Type == "none" || (props.Type == "insert" || props.Type == "delete") && validID(props.User) && !props.Time.IsZero()
}

func (f *replayFile) edit(op historyEdit, number int64) error {
	if f.Kind != "doc" {
		return errors.New("upstream text operation targets a binary file")
	}
	if op.Comment != "" || op.DeleteComment != "" {
		return f.applyComment(op)
	}
	if op.Text == nil {
		return nil
	}
	original := utf16.Encode([]rune(f.Body))
	out := make([]uint16, 0, len(original))
	comments := maps.Clone(f.Comments)
	changes := make([]historyTracking, 0, len(f.Changes))
	position := 0
	for _, raw := range op.Text {
		scan, err := decodeScan(raw)
		if err != nil {
			return err
		}
		cursor := len(out)
		switch {
		case scan.Insert != nil:
			insert := utf16.Encode([]rune(*scan.Insert))
			if len(insert) == 0 {
				continue
			}
			comments = insertComments(comments, cursor, len(insert), scan.CommentIDs)
			if scan.Tracking != nil {
				changes = appendTracking(changes, historySpan{Pos: cursor, Length: len(insert)}, *scan.Tracking)
			}
			out = append(out, insert...)
		case scan.Retain != nil:
			width := *scan.Retain
			if width > len(original)-position || !boundary(original, position+width) {
				return errors.New("history retain exceeds UTF-16 bounds")
			}
			if scan.Tracking != nil {
				changes = appendTracking(changes, historySpan{Pos: cursor, Length: width}, *scan.Tracking)
			} else {
				changes = retainTracking(changes, f.Changes, position, width, cursor)
			}
			out = append(out, original[position:position+width]...)
			position += width
		default:
			if scan.Remove < -(len(original)-position) || !boundary(original, position-scan.Remove) {
				return errors.New("history removal exceeds UTF-16 bounds")
			}
			comments = deleteComments(comments, cursor, -scan.Remove)
			position -= scan.Remove
		}
	}
	if position != len(original) {
		return errors.New("upstream history operation did not consume its input")
	}
	f.Body = string(utf16.Decode(out))
	f.Comments, f.Changes = comments, changes
	f.Version = number
	if strings.ContainsRune(f.Body, 0) || op.Hash != "" && projects.GitBlobHash([]byte(f.Body)) != op.Hash {
		return errors.New("upstream history edit has invalid text or a mismatched content hash")
	}
	return nil
}

func (f *replayFile) applyComment(op historyEdit) error {
	comments := maps.Clone(f.Comments)
	switch {
	case op.DeleteComment != "":
		if !validID(op.DeleteComment) {
			return errors.New("invalid history comment deletion")
		}
		delete(comments, op.DeleteComment)
	case !validID(op.Comment):
		return errors.New("invalid history comment ID")
	case op.Ranges != nil:
		comment := historyComment{ID: op.Comment, Ranges: *op.Ranges, Resolved: op.Resolved != nil && *op.Resolved}
		if err := validateComment(comment, utf16.Encode([]rune(f.Body))); err != nil {
			return err
		}
		comment.Ranges = mergeSpans(comment.Ranges)
		comments[op.Comment] = comment
	case op.Resolved != nil:
		if comment, ok := comments[op.Comment]; ok {
			comment.Resolved = *op.Resolved
			comments[op.Comment] = comment
		}
	default:
		return errors.New("invalid historical comment operation")
	}
	f.Comments = comments
	return nil
}

func validateComment(comment historyComment, body []uint16) error {
	if !validID(comment.ID) {
		return errors.New("invalid historical comment ID")
	}
	for _, span := range comment.Ranges {
		if !span.valid(body) {
			return errors.New("historical comment is outside document text")
		}
	}
	return nil
}

func insertComments(comments map[string]historyComment, cursor, width int, extend []string) map[string]historyComment {
	for id, comment := range comments {
		spans := make([]historySpan, 0, len(comment.Ranges)+1)
		if slices.Contains(extend, id) {
			spans = append(spans, historySpan{Pos: cursor, Length: width})
		}
		for _, source := range comment.Ranges {
			if source.Pos >= cursor {
				source.Pos += width
			} else if source.end() > cursor {
				spans = append(spans, historySpan{Pos: source.Pos, Length: cursor - source.Pos})
				source = historySpan{Pos: cursor + width, Length: source.end() - cursor}
			}
			spans = append(spans, source)
		}
		comment.Ranges = mergeSpans(spans)
		comments[id] = comment
	}
	return comments
}

func deleteComments(comments map[string]historyComment, cursor, width int) map[string]historyComment {
	for id, comment := range comments {
		spans := make([]historySpan, 0, len(comment.Ranges))
		for _, source := range comment.Ranges {
			start := source.Pos - min(width, max(0, source.Pos-cursor))
			end := source.end() - min(width, max(0, source.end()-cursor))
			if start < end {
				spans = append(spans, historySpan{Pos: start, Length: end - start})
			}
		}
		comment.Ranges = mergeSpans(spans)
		comments[id] = comment
	}
	return comments
}

func mergeSpans(spans []historySpan) []historySpan {
	slices.SortFunc(spans, func(a, b historySpan) int { return a.Pos - b.Pos })
	var out []historySpan
	for _, span := range spans {
		if span.Length == 0 {
			continue
		}
		if n := len(out); n > 0 && out[n-1].end() >= span.Pos {
			out[n-1].Length = max(out[n-1].end(), span.end()) - out[n-1].Pos
		} else {
			out = append(out, span)
		}
	}
	return out
}

func retainTracking(out, existing []historyTracking, start, width, cursor int) []historyTracking {
	for _, mark := range existing {
		lo, hi := max(start, mark.Range.Pos), min(start+width, mark.Range.end())
		if lo < hi {
			out = appendTracking(out, historySpan{Pos: lo - start + cursor, Length: hi - lo}, mark.Tracking)
		}
	}
	return out
}

func appendTracking(out []historyTracking, span historySpan, props trackingProps) []historyTracking {
	if props.Type == "none" {
		return out
	}
	if n := len(out); n > 0 && out[n-1].Range.end() == span.Pos && out[n-1].Tracking == props {
		out[n-1].Range.Length += span.Length
		return out
	}
	return append(out, historyTracking{Range: span, Tracking: props})
}

func (f replayFile) editorEntry() (entry, error) {
	e := f.entry
	if len(f.Comments) == 0 && len(f.Changes) == 0 {
		return e, nil
	}
	original := utf16.Encode([]rune(f.Body))
	starts := make([]int, len(original)+1)
	edited := make([]uint16, 0, len(original))
	var start, pos int
	for _, change := range f.Changes {
		span, props := change.Range, change.Tracking
		if !span.valid(original) || span.Length == 0 || span.Pos < start || !validTracking(props, false) {
			return entry{}, errors.New("invalid or overlapping historical tracking range")
		}
		for start < span.Pos {
			starts[start] = pos
			edited = append(edited, original[start])
			start++
			pos++
		}
		value := string(utf16.Decode(original[span.Pos:span.end()]))
		var mark sourceRange
		mark.Op.Position = pos
		mark.Meta.User, mark.Meta.Date = props.User, props.Time.Format(time.RFC3339Nano)
		if props.Type == "delete" {
			mark.Op.Delete = &value
			for start < span.end() {
				starts[start] = pos
				start++
			}
		} else {
			mark.Op.Insert = &value
			for start < span.end() {
				starts[start] = pos
				edited = append(edited, original[start])
				start++
				pos++
			}
		}
		e.Ranges.Changes = append(e.Ranges.Changes, mark)
	}
	for start < len(original) {
		starts[start] = pos
		edited = append(edited, original[start])
		start++
		pos++
	}
	starts[len(original)] = pos
	for _, id := range sortedKeys(f.Comments) {
		c := f.Comments[id]
		if err := validateComment(c, original); err != nil {
			return entry{}, err
		}
		var mark sourceRange
		mark.Op.Thread, mark.Op.Resolved = id, c.Resolved
		if len(c.Ranges) > 0 {
			from, to := starts[c.Ranges[0].Pos], starts[c.Ranges[len(c.Ranges)-1].end()]
			if from > to {
				from, to = to, from
			}
			mark.Op.Position, mark.Op.Text = from, string(utf16.Decode(edited[from:to]))
		}
		e.Ranges.Comments = append(e.Ranges.Comments, mark)
	}
	e.Body = string(utf16.Decode(edited))
	if err := validateRanges(e); err != nil {
		return entry{}, fmt.Errorf("normalize upstream history review: %w", err)
	}
	return e, nil
}

package anchors

import (
	"encoding/base64"
	"errors"
	"unicode/utf16"

	"github.com/Deln0r/ygo"
)

const maxEncodedPosition = 128

// Range is an immutable pair of Yjs-compatible relative text positions.
type Range struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

var ErrRange = errors.New("invalid collaborative comment range")

// Create attaches the start and end to characters inside the selection.
// Insertions at the two outer boundaries stay outside the comment.
func Create(text *ygo.Text, start, end int) (Range, error) {
	if start < 0 || end <= start || uint64(end) > text.Length() {
		return Range{}, ErrRange
	}
	startAnchor, err := encodedPosition(text, start, 0)
	if err != nil {
		return Range{}, err
	}
	endAnchor, err := encodedPosition(text, end, -1)
	if err != nil {
		return Range{}, err
	}
	return Range{Start: startAnchor, End: endAnchor}, nil
}

// CreatePoint anchors deleted text just before the next surviving character.
func CreatePoint(text *ygo.Text, offset int) (Range, error) {
	if offset < 0 || uint64(offset) > text.Length() {
		return Range{}, ErrRange
	}
	anchor, err := encodedPosition(text, offset, 0)
	return Range{Start: anchor, End: anchor}, err
}

func encodedPosition(text *ygo.Text, index int, association int64) (string, error) {
	position, err := ygo.CreateRelativePositionFromTypeIndex(text, uint64(index), association)
	if err != nil {
		return "", err
	}
	data, err := ygo.EncodeRelativePosition(position)
	return base64.StdEncoding.EncodeToString(data), err
}

// Resolve locates the range in this replica and returns the UTF-16 start and
// the current selected text. A wholly deleted selection can resolve to a point.
func (r Range) Resolve(doc *ygo.Doc, text *ygo.Text) (int, string, error) {
	start, err := absolutePosition(doc, text, r.Start)
	if err != nil {
		return 0, "", err
	}
	end, err := absolutePosition(doc, text, r.End)
	if err != nil {
		return 0, "", err
	}
	if end < start {
		end = start
	}
	content := utf16.Encode([]rune(text.String()))
	if end > len(content) || !characterBoundary(content, start) || !characterBoundary(content, end) {
		return 0, "", ErrRange
	}
	return start, string(utf16.Decode(content[start:end])), nil
}

func characterBoundary(content []uint16, index int) bool {
	return index == len(content) || content[index] < 0xDC00 || content[index] > 0xDFFF
}

func absolutePosition(doc *ygo.Doc, text *ygo.Text, encoded string) (int, error) {
	if len(encoded) == 0 || len(encoded) > maxEncodedPosition {
		return 0, ErrRange
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return 0, ErrRange
	}
	position, err := ygo.DecodeRelativePosition(data)
	if err != nil {
		return 0, ErrRange
	}
	absolute, ok := ygo.CreateAbsolutePositionFromRelativePosition(doc, position)
	if !ok || absolute.Branch != text.Branch() || absolute.Index > text.Length() {
		return 0, ErrRange
	}
	return int(absolute.Index), nil
}

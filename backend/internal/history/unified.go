package history

import (
	"fmt"
	"strings"
)

type unifiedLine struct {
	kind byte
	text string
	eol  bool
}

// unifiedDiff formats the committed history diff without recalculating text edits.
func unifiedDiff(pathname string, changes []docChange) string {
	lines := unifiedLines(changes)
	const contextLines = 3
	keep := make([]bool, len(lines))
	for index, line := range lines {
		if line.kind != ' ' {
			for nearby := max(0, index-contextLines); nearby < min(len(lines), index+contextLines+1); nearby++ {
				keep[nearby] = true
			}
		}
	}
	var output strings.Builder
	oldLine, newLine := 1, 1
	for start := 0; start < len(lines); {
		if !keep[start] {
			oldLine, newLine = advanceUnifiedNumbers(lines[start], oldLine, newLine)
			start++
			continue
		}
		if output.Len() == 0 {
			fmt.Fprintf(&output, "--- a/%s\n+++ b/%s", pathname, pathname)
		}
		oldStart, newStart := oldLine, newLine
		end := start
		for end < len(lines) && keep[end] {
			oldLine, newLine = advanceUnifiedNumbers(lines[end], oldLine, newLine)
			end++
		}
		fmt.Fprintf(&output, "\n@@ -%d,%d +%d,%d @@", oldStart, oldLine-oldStart, newStart, newLine-newStart)
		for _, line := range lines[start:end] {
			output.WriteByte('\n')
			output.WriteByte(line.kind)
			output.WriteString(line.text)
			if !line.eol {
				output.WriteString("\n\\ No newline at end of file")
			}
		}
		start = end
	}
	return output.String()
}

func advanceUnifiedNumbers(line unifiedLine, oldLine, newLine int) (int, int) {
	if line.kind != '+' {
		oldLine++
	}
	if line.kind != '-' {
		newLine++
	}
	return oldLine, newLine
}

func unifiedLines(changes []docChange) []unifiedLine {
	var lines, removed, added []unifiedLine
	var oldLine, newLine strings.Builder
	var oldTouched, newTouched bool
	same := func(a, b unifiedLine) bool { return a.text == b.text && a.eol == b.eol }
	flush := func() {
		common := min(len(removed), len(added))
		var prefix, suffix int
		for prefix < common && same(removed[prefix], added[prefix]) {
			prefix++
		}
		for suffix < common-prefix && same(removed[len(removed)-1-suffix], added[len(added)-1-suffix]) {
			suffix++
		}
		for _, line := range removed[:prefix] {
			line.kind = ' '
			lines = append(lines, line)
		}
		lines = append(lines, removed[prefix:len(removed)-suffix]...)
		lines = append(lines, added[prefix:len(added)-suffix]...)
		for _, line := range removed[len(removed)-suffix:] {
			line.kind = ' '
			lines = append(lines, line)
		}
		removed, added = removed[:0], added[:0]
	}
	endBoth := func(eol bool) {
		oldText, newText := oldLine.String(), newLine.String()
		if (eol || oldText != "") && !oldTouched && !newTouched && oldText == newText {
			flush()
			lines = append(lines, unifiedLine{' ', oldText, eol})
		} else {
			if eol || oldText != "" {
				removed = append(removed, unifiedLine{'-', oldText, eol})
			}
			if eol || newText != "" {
				added = append(added, unifiedLine{'+', newText, eol})
			}
		}
		oldLine.Reset()
		newLine.Reset()
		oldTouched, newTouched = false, false
	}
	for _, change := range changes {
		kind, content := byte(' '), change.Unchanged
		switch {
		case change.Delete != "":
			kind, content = '-', change.Delete
		case change.Insert != "":
			kind, content = '+', change.Insert
		}
		for {
			segment, rest, eol := strings.Cut(content, "\n")
			switch kind {
			case '-':
				oldLine.WriteString(segment)
				oldTouched = oldTouched || segment != ""
				if eol {
					removed = append(removed, unifiedLine{'-', oldLine.String(), true})
					newTouched = newTouched || newLine.Len() > 0
					oldLine.Reset()
					oldTouched = false
				}
			case '+':
				newLine.WriteString(segment)
				newTouched = newTouched || segment != ""
				if eol {
					added = append(added, unifiedLine{'+', newLine.String(), true})
					oldTouched = oldTouched || oldLine.Len() > 0
					newLine.Reset()
					newTouched = false
				}
			default:
				oldLine.WriteString(segment)
				newLine.WriteString(segment)
				if eol {
					endBoth(true)
				}
			}
			if !eol {
				break
			}
			content = rest
		}
	}
	endBoth(false)
	flush()
	return lines
}

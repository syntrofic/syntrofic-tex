package integrations

import (
	"bytes"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
)

type blob struct {
	data    []byte
	present bool
}

func fileMap(files []gitbridge.File) map[string]blob {
	entries := make(map[string]blob, len(files))
	for _, file := range files {
		entries[file.Path] = blob{file.Content, true}
	}
	return entries
}

func sameBlob(a, b blob) bool { return a.present == b.present && bytes.Equal(a.data, b.data) }

func SameTree(a, b []gitbridge.File) bool {
	return maps.EqualFunc(fileMap(a), fileMap(b), sameBlob)
}

func MergeTree(base, project, remote []gitbridge.File) ([]gitbridge.File, bool) {
	bases, projects, remotes := fileMap(base), fileMap(project), fileMap(remote)
	paths := map[string]bool{}
	for _, entries := range []map[string]blob{bases, projects, remotes} {
		for path := range entries {
			paths[path] = true
		}
	}
	result := make([]gitbridge.File, 0, len(paths))
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		original, local, upstream := bases[path], projects[path], remotes[path]
		var selected blob
		switch {
		case sameBlob(local, upstream), sameBlob(original, upstream):
			selected = local
		case sameBlob(original, local):
			selected = upstream
		default:
			if !original.present || !local.present || !upstream.present {
				return nil, false
			}
			merged, ok := MergeText(original.data, local.data, upstream.data)
			if !ok {
				return nil, false
			}
			selected = blob{merged, true}
		}
		if selected.present {
			result = append(result, gitbridge.File{Path: path, Content: selected.data})
		}
	}
	for _, item := range result {
		for index, char := range item.Path {
			if char == '/' {
				ancestor := item.Path[:index]
				if _, found := slices.BinarySearchFunc(result, ancestor, func(file gitbridge.File, key string) int { return strings.Compare(file.Path, key) }); found {
					return nil, false
				}
			}
		}
	}
	return result, true
}

func MergeText(base, project, remote []byte) ([]byte, bool) {
	for _, content := range [][]byte{base, project, remote} {
		if len(content) > 2<<20 || !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
			return nil, false
		}
	}
	ours, theirs := textEdits(string(base), string(project)), textEdits(string(base), string(remote))
	var all []textEdit
	for len(ours) > 0 && len(theirs) > 0 {
		a, b := ours[0], theirs[0]
		switch {
		case a == b:
			all = append(all, a)
			ours, theirs = ours[1:], theirs[1:]
		case a.start == b.start:
			return nil, false
		case a.end <= b.start:
			all = append(all, a)
			ours = ours[1:]
		case b.end <= a.start:
			all = append(all, b)
			theirs = theirs[1:]
		default:
			return nil, false
		}
	}
	all = append(append(all, ours...), theirs...)
	original := []rune(string(base))
	var merged strings.Builder
	var cursor int
	for _, change := range all {
		merged.WriteString(string(original[cursor:change.start]))
		merged.WriteString(change.text)
		cursor = change.end
	}
	merged.WriteString(string(original[cursor:]))
	return []byte(merged.String()), true
}

type textEdit struct {
	start, end int
	text       string
}

func textEdits(original, modified string) []textEdit {
	diff := diffmatchpatch.New().DiffMain(original, modified, false)
	var result []textEdit
	var cursor int
	active := false
	var current textEdit
	for _, part := range diff {
		width := utf8.RuneCountInString(part.Text)
		if part.Type == diffmatchpatch.DiffEqual {
			if active {
				result = append(result, current)
				active = false
			}
			cursor += width
			continue
		}
		if !active {
			current = textEdit{start: cursor, end: cursor}
			active = true
		}
		if part.Type == diffmatchpatch.DiffDelete {
			cursor += width
			current.end = cursor
		} else {
			current.text += part.Text
		}
	}
	if active {
		result = append(result, current)
	}
	return result
}

// ReplayProjectEdits keeps remote-only changes when producing a manual branch
// after a remote history rewrite. It carries the browser choices for paths
// edited on both sides without reconnecting the abandoned Git history.
func ReplayProjectEdits(base, project, remote []gitbridge.File) []gitbridge.File {
	bases, projects, remotes := fileMap(base), fileMap(project), fileMap(remote)
	for path, before := range bases {
		if !projects[path].present && before.present {
			delete(remotes, path)
		}
	}
	for path, item := range projects {
		if !sameBlob(item, bases[path]) {
			remotes[path] = item
		}
	}
	out := make([]gitbridge.File, 0, len(remotes))
	for _, path := range slices.Sorted(maps.Keys(remotes)) {
		out = append(out, gitbridge.File{Path: path, Content: remotes[path].data})
	}
	return out
}

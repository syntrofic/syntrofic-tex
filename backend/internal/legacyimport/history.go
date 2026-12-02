package legacyimport

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const maxChunkBytes = 128 << 20

type version struct {
	Number             int64
	Time               time.Time
	Authors            []string
	Origin             json.RawMessage
	Tree               []entry
	Root, Bibliography string
}

type historyFile struct {
	Hash         string          `json:"hash"`
	RangesHash   string          `json:"rangesHash"`
	Content      *string         `json:"content"`
	ByteLength   *int            `json:"byteLength"`
	StringLength *int            `json:"stringLength"`
	Operations   []historyEdit   `json:"operations"`
	Metadata     historyMetadata `json:"metadata"`
	historyMarks
}

type historyMetadata struct {
	Main         bool `json:"main"`
	Bibliography bool `json:"mainBibliography"`
	source       json.RawMessage
}

func (m *historyMetadata) UnmarshalJSON(input []byte) error {
	var flags struct {
		Main         bool `json:"main"`
		Bibliography bool `json:"mainBibliography"`
	}
	_ = json.Unmarshal(input, &flags)
	m.Main, m.Bibliography = flags.Main, flags.Bibliography
	m.source = bytes.Clone(input)
	return nil
}

type historyEdit struct {
	Text          []json.RawMessage `json:"textOperation"`
	Hash          string            `json:"contentHash"`
	Comment       string            `json:"commentId"`
	DeleteComment string            `json:"deleteComment"`
	Ranges        *[]historySpan    `json:"ranges"`
	Resolved      *bool             `json:"resolved"`
}

type historyOperation struct {
	historyEdit
	Path     string           `json:"pathname"`
	Move     *string          `json:"newPathname"`
	File     *historyFile     `json:"file"`
	Metadata *historyMetadata `json:"metadata"`
}

type docPosition struct {
	Path    string `json:"pathname"`
	Version int64  `json:"v"`
}

type historyChunk struct {
	Snapshot struct {
		Files     map[string]historyFile `json:"files"`
		Timestamp time.Time              `json:"timestamp"`
		Docs      map[string]docPosition `json:"v2DocVersions"`
	} `json:"snapshot"`
	Changes []struct {
		Ops           []historyOperation     `json:"operations"`
		Time          time.Time              `json:"timestamp"`
		Authors       []string               `json:"v2Authors"`
		LegacyAuthors []*int64               `json:"authors"`
		Origin        json.RawMessage        `json:"origin"`
		Docs          map[string]docPosition `json:"v2DocVersions"`
	} `json:"changes"`
}

type replayFile struct {
	entry
	Flags    historyMetadata
	Comments map[string]historyComment
	Changes  []historyTracking
}

type replay struct {
	ctx       context.Context
	blobs     map[string]blobMetadata
	importer  *Importer
	plan      *importPlan
	historyID string
	state     map[string]replayFile
	versions  []version
	folders   map[string]entry
	kinds     map[string]string
	bound     map[string]string
}

func validHistoryID(id string) bool {
	if validID(id) {
		return true
	}
	_, ok := parseLegacyHistoryID(id)
	return ok
}

func stableID(parts ...string) string {
	return digest([]byte(strings.Join(parts, "\x00")))[:24]
}

func (i *Importer) readHistory(ctx context.Context, p *importPlan, id string) error {
	r := replay{ctx: ctx, importer: i, plan: p, historyID: id, state: map[string]replayFile{}, folders: map[string]entry{}, kinds: map[string]string{}, bound: map[string]string{}}
	for _, e := range p.Tree {
		if e.Kind == "folder" {
			r.folders[e.Path] = e
		} else {
			r.kinds[e.Path] = e.Kind
		}
	}
	switch postgresID, numeric := parseLegacyHistoryID(id); {
	case numeric:
		chunks, blobs, err := i.postgresHistory(ctx, postgresID)
		if err != nil {
			return err
		}
		r.blobs = blobs
		for _, chunk := range chunks {
			if err := r.addChunk(chunk); err != nil {
				return fmt.Errorf("PostgreSQL history chunk %s: %w", chunk.ID, err)
			}
		}
	case validID(id):
		identity, _ := bson.ObjectIDFromHex(id)
		var err error
		r.blobs, err = i.projectBlobs(ctx, identity)
		if err != nil {
			return err
		}
		chunks, err := query[sourceChunk](ctx, i.source, "projectHistoryChunks", bson.M{"projectId": identity, "state": bson.M{"$in": []string{"active", "closed"}}}, "_id", "startVersion", "endVersion")
		if err != nil {
			return err
		}
		sort.Slice(chunks, func(a, b int) bool { return chunks[a].Start < chunks[b].Start })
		for _, chunk := range chunks {
			meta := historyChunkMetadata{ID: chunk.ID.Hex(), Start: chunk.Start, End: chunk.End}
			if err := r.addChunk(meta); err != nil {
				return fmt.Errorf("MongoDB history chunk %s: %w", meta.ID, err)
			}
		}
	case id != "":
		return errors.New("invalid upstream history project ID")
	}
	r.finish()
	return nil
}

func (r *replay) addChunk(meta historyChunkMetadata) error {
	if meta.Start < 0 || meta.End < meta.Start || (len(r.versions) == 0 && meta.Start != 0) || (len(r.versions) > 0 && r.versions[len(r.versions)-1].Number != meta.Start) {
		return errors.New("upstream history chunks are not contiguous")
	}
	filename := path.Join("history", "overleaf-chunks", diskProjectKey(r.historyID), meta.ID)
	raw, err := r.importer.readFile(filename, maxChunkBytes)
	if err != nil {
		return err
	}
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return errors.New("invalid compressed upstream history")
	}
	defer reader.Close()
	var chunk historyChunk
	bounded := &io.LimitedReader{R: reader, N: maxChunkBytes + 1}
	decoder := json.NewDecoder(bounded)
	if decoder.Decode(&chunk) != nil || decoder.Decode(new(any)) != io.EOF || bounded.N == 0 || int64(len(chunk.Changes)) != meta.End-meta.Start {
		return errors.New("history chunk contents do not match source revision bounds")
	}
	snapshot := map[string]replayFile{}
	for _, name := range sortedKeys(chunk.Snapshot.Files) {
		file := chunk.Snapshot.Files[name]
		item, err := r.makeFile(name, file, meta.Start)
		if err != nil {
			return err
		}
		if existing, ok := r.state[name]; ok {
			item.ID = existing.ID
		}
		snapshot[name] = item
	}
	if len(r.versions) > 0 && !sameFiles(r.state, snapshot, false) {
		return errors.New("history chunk snapshot does not match the previous chunk")
	}
	if len(r.versions) > 0 {
		last := &r.versions[len(r.versions)-1]
		for idx := range last.Tree {
			e := &last.Tree[idx]
			if item, ok := snapshot[e.Path]; ok && e.Kind == "file" {
				e.Linked = item.Linked
			}
		}
	}
	r.state = snapshot
	if err := r.bindDocs(chunk.Snapshot.Docs); err != nil {
		return err
	}
	if len(r.versions) == 0 {
		at := chunk.Snapshot.Timestamp
		if at.IsZero() {
			at = r.plan.Created
		}
		if err := r.record(meta.Start, at, nil, nil); err != nil {
			return err
		}
	}
	for offset, change := range chunk.Changes {
		number := meta.Start + int64(offset) + 1
		if change.Time.IsZero() {
			return errors.New("history change has no timestamp")
		}
		for _, op := range change.Ops {
			if err := r.apply(op, number); err != nil {
				return err
			}
		}
		if err := r.bindDocs(change.Docs); err != nil {
			return err
		}
		authors := make([]string, 0, len(change.Authors))
		for _, id := range change.Authors {
			if user := r.plan.author(r.importer.users, id); user != "" && !slices.Contains(authors, user) {
				authors = append(authors, user)
			}
		}
		if len(change.Authors) == 0 {
			for _, id := range change.LegacyAuthors {
				if id != nil {
					key := strconv.FormatInt(*id, 10)
					if user := r.plan.author(r.importer.historyAuthors, key); user != "" && !slices.Contains(authors, user) {
						authors = append(authors, user)
					}
				}
			}
		}
		if err := r.record(number, change.Time, authors, change.Origin); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sameFiles(a, b map[string]replayFile, metadata bool) bool {
	if len(a) != len(b) {
		return false
	}
	for name, one := range a {
		two, ok := b[name]
		if !ok || one.Body != two.Body || one.Hash != two.Hash || one.Kind != two.Kind || metadata && !sameLink(one.Linked, two.Linked) {
			return false
		}
	}
	return true
}

func (r *replay) makeFile(name string, file historyFile, number int64) (replayFile, error) {
	if !validPath(name) {
		return replayFile{}, errors.New("invalid upstream history pathname")
	}
	e := entry{ID: stableID(r.plan.ID, strconv.FormatInt(number, 10), name), Path: name, Name: path.Base(name), Created: r.plan.Created, Version: number, Kind: "doc"}
	var data []byte
	switch {
	case file.Content != nil:
		data = []byte(*file.Content)
	case file.Hash != "":
		var err error
		data, err = r.importer.blob(r.historyID, file.Hash)
		if err != nil {
			return replayFile{}, err
		}
	default:
		return replayFile{}, errors.New("history file has no restorable contents")
	}
	var meta blobMetadata
	var hasMetadata bool
	if file.Hash != "" {
		var err error
		meta, hasMetadata, err = r.lookupBlobMetadata(file.Hash)
		if err != nil {
			return replayFile{}, err
		}
		if hasMetadata && len(data) != meta.Bytes {
			return replayFile{}, errors.New("blob length differs from upstream metadata")
		}
	}
	if file.ByteLength != nil && len(data) != *file.ByteLength {
		return replayFile{}, errors.New("history file byte length does not match")
	}
	binary := file.ByteLength != nil || file.Content == nil && file.StringLength == nil && file.RangesHash == "" && binaryBlob(meta, hasMetadata, r.kinds[name], data)
	if binary {
		e.Kind, e.Hash, e.Data, e.DataDigest = "file", projects.GitBlobHash(data), data, digest(data)
		e.Linked = r.importer.readHistoryLink(r.plan, e.ID, file.Metadata.source)
	} else {
		if !utf8.Valid(data) || bytes.ContainsRune(data, 0) {
			return replayFile{}, errors.New("invalid text in upstream history")
		}
		e.Body = string(data)
		if hasMetadata && meta.Units != nil && len(utf16.Encode([]rune(e.Body))) != *meta.Units {
			return replayFile{}, errors.New("blob text length differs from upstream metadata")
		}
	}
	if file.RangesHash != "" {
		blob, err := r.importer.blob(r.historyID, file.RangesHash)
		if err != nil {
			return replayFile{}, err
		}
		if err := json.Unmarshal(blob, &file.historyMarks); err != nil {
			return replayFile{}, errors.New("invalid upstream history review blob")
		}
	}
	item := replayFile{entry: e, Flags: file.Metadata, Comments: map[string]historyComment{}, Changes: file.Changes}
	body := utf16.Encode([]rune(item.Body))
	for _, comment := range file.Comments {
		if err := validateComment(comment, body); err != nil {
			return replayFile{}, err
		}
		comment.Ranges = mergeSpans(comment.Ranges)
		item.Comments[comment.ID] = comment
	}
	for _, op := range file.Operations {
		if err := item.edit(op, number); err != nil {
			return replayFile{}, err
		}
	}
	if file.StringLength != nil && len(utf16.Encode([]rune(item.Body))) != *file.StringLength {
		return replayFile{}, errors.New("history document length does not match")
	}
	return item, nil
}

func binaryBlob(meta blobMetadata, known bool, liveKind string, data []byte) bool {
	if known {
		return meta.Units == nil
	}
	return liveKind == "file" || !utf8.Valid(data) || bytes.ContainsRune(data, 0)
}

func (r *replay) bindDocs(docs map[string]docPosition) error {
	for id, pos := range docs {
		item, ok := r.state[pos.Path]
		if !validID(id) || !ok || pos.Version < 0 {
			return errors.New("invalid document identity in upstream history")
		}
		if bound := r.bound[item.ID]; bound != "" && bound != id {
			return errors.New("conflicting document identity in upstream history")
		}
		r.bound[item.ID] = id
		item.Kind = "doc"
		item.Linked = nil
		if item.Hash != "" {
			if !utf8.Valid(item.Data) || bytes.ContainsRune(item.Data, 0) {
				return errors.New("invalid document contents in upstream history")
			}
			item.Body = string(item.Data)
			item.Hash, item.Data, item.DataDigest = "", nil, ""
		}
		item.Version = pos.Version
		r.state[pos.Path] = item
	}
	return nil
}

func (r *replay) apply(op historyOperation, number int64) error {
	if op.Path == "" {
		return nil
	}
	if !validPath(op.Path) {
		return errors.New("invalid upstream history operation path")
	}
	item, found := r.state[op.Path]
	switch {
	case op.File != nil:
		replacement, err := r.makeFile(op.Path, *op.File, number)
		if err != nil {
			return err
		}
		r.state[op.Path] = replacement
		return nil
	case !found:
		return errors.New("upstream history operation refers to a missing file")
	case op.Move != nil:
		if *op.Move == op.Path {
			return nil
		}
		delete(r.state, op.Path)
		if *op.Move != "" {
			if !validPath(*op.Move) {
				return errors.New("invalid upstream history move destination")
			}
			item.Path, item.Name = *op.Move, path.Base(*op.Move)
			r.state[item.Path] = item
		}
		return nil
	case op.Metadata != nil:
		item.Flags = *op.Metadata
		if item.Kind == "file" {
			item.Linked = r.importer.readHistoryLink(r.plan, item.ID, op.Metadata.source)
		}
	default:
		if err := item.edit(op.historyEdit, number); err != nil {
			return err
		}
	}
	r.state[op.Path] = item
	return nil
}

func validPath(value string) bool {
	for _, name := range strings.Split(value, "/") {
		if !validName(name) {
			return false
		}
	}
	return true
}

func (r *replay) record(number int64, at time.Time, authors []string, origin json.RawMessage) error {
	v := version{Number: number, Time: at, Authors: authors, Origin: origin}
	if len(r.state) > 0 {
		v.Tree = append(v.Tree, r.folders[""])
	}
	written := map[string]bool{"": true}
	for _, name := range sortedKeys(r.state) {
		item := r.state[name]
		parent := filepathParent(name)
		r.addFolders(&v, parent, written)
		item.Parent = r.folders[parent].ID
		if item.Flags.Main {
			v.Root = item.ID
		}
		if item.Flags.Bibliography {
			v.Bibliography = item.ID
		}
		editor, err := item.editorEntry()
		if err != nil {
			return err
		}
		for _, mark := range editor.Ranges.Changes {
			r.plan.author(r.importer.users, mark.Meta.User)
		}
		v.Tree = append(v.Tree, editor)
	}
	r.versions = append(r.versions, v)
	return nil
}

func filepathParent(name string) string {
	if parent := path.Dir(name); parent != "." {
		return parent
	}
	return ""
}

func (r *replay) addFolders(v *version, name string, written map[string]bool) {
	if written[name] {
		return
	}
	parent := filepathParent(name)
	r.addFolders(v, parent, written)
	folder, ok := r.folders[name]
	if !ok {
		folder = entry{ID: stableID(r.plan.ID, "folder", name), Parent: r.folders[parent].ID, Kind: "folder", Path: name, Name: path.Base(name), Created: r.plan.Created}
		r.folders[name] = folder
	}
	written[name] = true
	v.Tree = append(v.Tree, folder)
}

func (r *replay) finish() {
	p := r.plan
	if len(r.versions) == 0 {
		r.versions = append(r.versions, version{Number: 0, Time: p.Created})
	}
	current := make(map[string]replayFile)
	currentIDs := make(map[string]entry)
	for _, e := range p.Tree {
		if e.Kind == "folder" {
			continue
		}
		current[e.Path] = replayFile{entry: e}
		currentIDs[e.ID] = e
		if previous, ok := r.state[e.Path]; ok && previous.Kind == e.Kind && (r.bound[previous.ID] == "" || r.bound[previous.ID] == e.ID) {
			r.bound[previous.ID] = e.ID
		}
	}
	for index := range r.versions {
		v := &r.versions[index]
		for idx := range v.Tree {
			e := &v.Tree[idx]
			id := r.bound[e.ID]
			if id == "" {
				continue
			}
			if e.ID == v.Root || v.Root == "" && id == p.Root {
				v.Root = id
			}
			if e.ID == v.Bibliography || v.Bibliography == "" && id == p.Bibliography {
				v.Bibliography = id
			}
			e.ID = id
			if live, ok := currentIDs[id]; ok {
				e.Created = live.Created
			}
		}
	}
	last := &r.versions[len(r.versions)-1]
	lastFiles := make(map[string]replayFile)
	for _, e := range last.Tree {
		if e.Kind != "folder" {
			lastFiles[e.Path] = replayFile{entry: e}
		}
	}
	if last.Number > 0 && sameFiles(lastFiles, current, true) {
		// The Mongo tree also tracks empty folders, main docs and current editor
		// versions, which do not all have independent history-v1 operations.
		last.Tree, last.Root, last.Bibliography = p.Tree, p.Root, p.Bibliography
	} else {
		authors := []string{}
		if p.UpdatedBy != "" {
			authors = append(authors, p.UpdatedBy)
		}
		at := p.Updated
		if at.Before(last.Time) {
			at = last.Time
		}
		r.versions = append(r.versions, version{Number: last.Number + 1, Time: at, Authors: authors, Tree: p.Tree, Root: p.Root, Bibliography: p.Bibliography})
	}
	p.History = r.versions
}

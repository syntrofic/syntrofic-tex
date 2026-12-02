package legacyimport

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// A missing or null optional field is valid. A field of the wrong type is not.
type linkedGetter func(string) (string, bool)

type linkedWarning struct {
	FileID string `json:"file_id"`
	Reason string `json:"reason"`
}

var (
	zoteroGroup   = regexp.MustCompile(`^[0-9]{1,20}$`)
	mendeleyGroup = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)
	linkedBuild   = regexp.MustCompile(`^[0-9a-f]{1,64}-[0-9a-f]{1,64}$`)
)

func mongoLinked(data bson.RawValue) linkedGetter {
	record, ok := data.DocumentOK()
	if !ok {
		return nil
	}
	return func(key string) (string, bool) {
		value := record.Lookup(key)
		if value.Type == 0 || value.Type == bson.TypeNull {
			return "", true
		}
		if text, ok := value.StringValueOK(); ok {
			return text, true
		}
		switch key {
		case "source_project_id", "importer_id":
			if id, ok := value.ObjectIDOK(); ok {
				return sourceKey(id), !id.IsZero()
			}
		case "importedAt":
			if date, ok := value.TimeOK(); ok {
				return date.UTC().Format(time.RFC3339Nano), true
			}
		case "v1_importer_id":
			if number, ok := value.AsInt64OK(); ok && number > 0 {
				if decimal, isDouble := value.DoubleOK(); !isDouble || decimal == float64(number) {
					return strconv.FormatInt(number, 10), true
				}
			}
		}
		return "", false
	}
}

func (i *Importer) readHistoryLink(p *importPlan, file string, data json.RawMessage) *projects.LinkedReference {
	if len(data) == 0 {
		return nil
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(data, &record); err != nil {
		p.noteLinkedWarning(file, "invalid historical linked file metadata omitted")
		return nil
	}
	if _, linked := record["provider"]; !linked {
		// Empty metadata clears a link. Ordinary uploads can carry only an
		// import date, and files that were once docs can retain document flags.
		for key := range record {
			switch key {
			case "importedAt", "main", "mainBibliography":
			default:
				p.noteLinkedWarning(file, "unsupported historical linked file metadata omitted")
				return nil
			}
		}
		return nil
	}
	return i.readLinkedReference(p, file, func(key string) (string, bool) {
		raw := record[key]
		var text string
		if len(raw) == 0 || json.Unmarshal(raw, &text) == nil {
			return text, true
		}
		if key == "v1_importer_id" {
			var numeric int64
			if json.Unmarshal(raw, &numeric) == nil && numeric > 0 {
				return strconv.FormatInt(numeric, 10), true
			}
		}
		return "", false
	})
}

func (i *Importer) readLinkedReference(p *importPlan, file string, source linkedGetter) *projects.LinkedReference {
	if source == nil {
		return nil
	}
	provider, _ := source("provider")
	record := projects.LinkedReference{Provider: provider}
	switch record.Provider {
	case "url":
		record.URL, _ = source("url")
		address, err := url.Parse(record.URL)
		if err != nil || address.User != nil || address.Hostname() == "" || address.Scheme != "http" && address.Scheme != "https" ||
			len(record.URL) > 8192 {
			p.noteLinkedWarning(file, "invalid remote file URL omitted")
			return nil
		}
	case "project_file", "project_output_file":
		record.SourceProject, _ = source("source_project_id")
		if !validID(record.SourceProject) {
			p.noteLinkedWarning(file, "linked source project has no usable project ID")
			return nil
		}
		if record.Provider == "project_file" {
			record.SourceEntity, _ = source("source_entity_path")
			if !validPath(strings.TrimPrefix(record.SourceEntity, "/")) {
				p.noteLinkedWarning(file, "invalid linked source project path omitted")
				return nil
			}
		} else {
			record.SourceOutput, _ = source("source_output_file_path")
			if !validPath(record.SourceOutput) {
				p.noteLinkedWarning(file, "invalid linked compiled output path omitted")
				return nil
			}
			build, buildValid := source("build_id")
			record.BuildID = build
			if !buildValid || build != "" && !validID(build) && !linkedBuild.MatchString(build) {
				record.BuildID = ""
				p.noteLinkedWarning(file, "invalid linked build ID omitted; the output can be rebuilt")
			}
		}
	case "zotero", "mendeley":
		group, groupValid := source("group_id")
		format, formatValid := source("format")
		record.GroupID, record.Format = group, format
		if !groupValid || !formatValid || !validLinkedLibrary(record) {
			p.noteLinkedWarning(file, "invalid linked library group or format omitted")
			return nil
		}
		sourceUser, userValid := source("importer_id")
		mapping := i.users
		if userValid && sourceUser == "" {
			sourceUser, userValid = source("v1_importer_id")
			mapping = i.historyAuthors
		}
		if !userValid || mapping[sourceUser] == "" {
			p.noteLinkedWarning(file, "linked library requires an explicitly mapped importer")
			return nil
		}
		record.ImporterID = p.author(mapping, sourceUser)
	default:
		p.noteLinkedWarning(file, "unrecognized linked file provider omitted")
		return nil
	}
	imported, valid := source("importedAt")
	if imported != "" {
		at, err := time.Parse(time.RFC3339Nano, imported)
		record.ImportedAt, valid = at.UTC(), err == nil
	}
	if !valid {
		p.noteLinkedWarning(file, "invalid linked file import timestamp omitted")
	}
	return &record
}

func validLinkedLibrary(ref projects.LinkedReference) bool {
	if ref.Provider == "zotero" {
		return (ref.GroupID == "" || zoteroGroup.MatchString(ref.GroupID)) &&
			(ref.Format == "" || ref.Format == "bibtex" || ref.Format == "biblatex")
	}
	return (ref.GroupID == "" || mendeleyGroup.MatchString(ref.GroupID)) && ref.Format == ""
}

func (p *importPlan) noteLinkedWarning(file, reason string) {
	if p.linkedWarnings == nil {
		p.linkedWarnings = map[linkedWarning]bool{}
	}
	p.linkedWarnings[linkedWarning{FileID: file, Reason: reason}] = true
}

func sameLink(a, b *projects.LinkedReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

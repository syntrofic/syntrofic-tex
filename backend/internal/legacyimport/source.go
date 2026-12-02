// Package legacyimport transfers an offline Ayakaleaf CE 6.3.4 snapshot into
// the Syntrofic TeX application schema using explicit Casdoor identity mappings.
package legacyimport

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type sourceProject struct {
	ID           bson.ObjectID   `bson:"_id"`
	Owner        bson.ObjectID   `bson:"owner_ref"`
	Editors      []bson.ObjectID `bson:"collaberator_refs"`
	Reviewers    []bson.ObjectID `bson:"reviewer_refs"`
	Readers      []bson.ObjectID `bson:"readOnly_refs"`
	Archived     []bson.ObjectID `bson:"archived"`
	Trashed      []bson.ObjectID `bson:"trashed"`
	RootDoc      bson.ObjectID   `bson:"rootDoc_id"`
	Bibliography bson.ObjectID   `bson:"mainBibliographyDoc_id"`
	UpdatedBy    bson.ObjectID   `bson:"lastUpdatedBy"`
	Updated      time.Time       `bson:"lastUpdated"`
	Name         string          `bson:"name"`
	Compiler     string          `bson:"compiler"`
	Image        string          `bson:"imageName"`
	Spell        string          `bson:"spellCheckLanguage"`
	Reference    string          `bson:"referenceFormat"`
	PNGToPDF     bool            `bson:"png2pdf"`
	Root         []folder        `bson:"rootFolder"`
	Tracking     bson.RawValue   `bson:"track_changes"`
	PublicAccess string          `bson:"publicAccesLevel"`
	Overleaf     struct {
		History struct {
			ID bson.RawValue `bson:"id"`
		} `bson:"history"`
	} `bson:"overleaf"`
}

type entity struct {
	ID       bson.ObjectID `bson:"_id"`
	Name     string        `bson:"name"`
	Hash     string        `bson:"hash"`
	Created  time.Time     `bson:"created"`
	Revision int64         `bson:"rev"`
	Linked   bson.RawValue `bson:"linkedFileData"`
}

type folder struct {
	Entity   entity   `bson:",inline"`
	Docs     []entity `bson:"docs"`
	Files    []entity `bson:"fileRefs"`
	Children []folder `bson:"folders"`
}

type sourceDoc struct {
	ID      bson.ObjectID  `bson:"_id"`
	Lines   []string       `bson:"lines"`
	Version int64          `bson:"version"`
	Ranges  documentRanges `bson:"ranges"`
}

type sourceChunk struct {
	ID    bson.ObjectID `bson:"_id"`
	Start int64         `bson:"startVersion"`
	End   int64         `bson:"endVersion"`
}

type sourceLabel struct {
	ID      bson.ObjectID `bson:"_id"`
	User    bson.ObjectID `bson:"user_id"`
	Version int64         `bson:"version"`
	Comment string        `bson:"comment"`
	Created time.Time     `bson:"created_at"`
}

type room struct {
	ID       bson.ObjectID `bson:"_id"`
	Thread   bson.ObjectID `bson:"thread_id"`
	Resolved struct {
		User bson.RawValue `bson:"user_id"`
		Date time.Time     `bson:"ts"`
	} `bson:"resolved"`
}

type sourceTag struct {
	ID    bson.ObjectID `bson:"_id"`
	User  string        `bson:"user_id"`
	Name  string        `bson:"name"`
	Color string        `bson:"color"`
}

type sourceMessage struct {
	ID      bson.ObjectID `bson:"_id"`
	Room    bson.ObjectID `bson:"room_id"`
	User    bson.ObjectID `bson:"user_id"`
	Content string        `bson:"content"`
	Sent    int64         `bson:"timestamp"`
	Edited  *int64        `bson:"edited_at"`
}

var projectProjection = projection("_id", "owner_ref", "collaberator_refs", "reviewer_refs", "readOnly_refs", "archived", "trashed", "rootDoc_id", "mainBibliographyDoc_id", "lastUpdatedBy", "lastUpdated", "name", "compiler", "imageName", "spellCheckLanguage", "referenceFormat", "png2pdf", "rootFolder", "track_changes", "overleaf.history.id", "publicAccesLevel")

func projection(fields ...string) bson.D {
	result := make(bson.D, 0, len(fields))
	for _, field := range fields {
		result = append(result, bson.E{Key: field, Value: 1})
	}
	return result
}

func query[T any](ctx context.Context, db *mongo.Database, collection string, filter bson.M, fields ...string) ([]T, error) {
	cursor, err := db.Collection(collection).Find(ctx, filter, options.Find().SetProjection(projection(fields...)).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("read source collection %s", collection)
	}
	defer cursor.Close(ctx)
	var out []T
	if err := cursor.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("decode source collection %s", collection)
	}
	return out, nil
}

func Projects(ctx context.Context, source *mongo.Database, include []string) ([]string, error) {
	if len(include) > 0 {
		for _, id := range include {
			if !validID(id) {
				return nil, errors.New("invalid source project ID")
			}
		}
		return uniqueIDs(include), nil
	}
	projects, err := query[entity](ctx, source, "projects", bson.M{}, "_id")
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(projects))
	for _, project := range projects {
		ids = append(ids, project.ID.Hex())
	}
	return ids, nil
}

func uniqueIDs(ids []string) []string {
	set := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !set[id] {
			out = append(out, id)
		}
		set[id] = true
	}
	sort.Strings(out)
	return out
}

func sourceKey(id bson.ObjectID) string {
	if id.IsZero() {
		return ""
	}
	return id.Hex()
}

func sourceID(value bson.RawValue) string {
	if id, ok := value.ObjectIDOK(); ok {
		return sourceKey(id)
	}
	if id, ok := value.StringValueOK(); ok {
		return id
	}
	return ""
}

func findProjectOptions() *options.FindOneOptionsBuilder {
	return options.FindOne().SetProjection(projectProjection)
}

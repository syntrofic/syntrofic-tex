package legacyimport

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type blobRecord struct {
	Hash  bson.Binary `bson:"h"`
	Bytes int         `bson:"b"`
	Units *int        `bson:"s"`
}

type blobBucket struct {
	Blobs map[string][]blobRecord `bson:"blobs"`
}

type blobMetadata struct {
	Bytes int  `bson:"byteLength"`
	Units *int `bson:"stringLength"`
}

func (i *Importer) projectBlobs(ctx context.Context, id bson.ObjectID) (map[string]blobMetadata, error) {
	buckets, err := query[blobBucket](ctx, i.source, "projectHistoryBlobs", bson.M{"_id": id}, "blobs")
	if err != nil {
		return nil, err
	}
	shardID := func(n byte) bson.Binary { return bson.Binary{Data: append(id[:], n)} }
	shards, err := query[blobBucket](ctx, i.source, "projectHistoryShardedBlobs", bson.M{"_id": bson.M{"$gte": shardID(0), "$lte": shardID(15)}}, "blobs")
	if err != nil {
		return nil, err
	}
	out := map[string]blobMetadata{}
	for _, bucket := range append(buckets, shards...) {
		for _, records := range bucket.Blobs {
			for _, record := range records {
				hash := hex.EncodeToString(record.Hash.Data)
				if !gitHash.MatchString(hash) || record.Bytes < 0 || record.Units != nil && *record.Units < 0 {
					return nil, errors.New("invalid project blob metadata")
				}
				out[hash] = blobMetadata{Bytes: record.Bytes, Units: record.Units}
			}
		}
	}
	return out, nil
}

func (r *replay) lookupBlobMetadata(hash string) (blobMetadata, bool, error) {
	if value, ok := r.blobs[hash]; ok {
		return value, true, nil
	}
	var value blobMetadata
	err := r.importer.source.Collection("projectHistoryGlobalBlobs").FindOne(r.ctx, bson.M{"_id": hash}, options.FindOne().SetProjection(projection("byteLength", "stringLength"))).Decode(&value)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return blobMetadata{}, false, nil
	}
	if err != nil {
		return blobMetadata{}, false, fmt.Errorf("read global blob metadata %s", hash)
	}
	r.blobs[hash] = value
	return value, true, nil
}

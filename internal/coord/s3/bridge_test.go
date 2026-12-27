package s3

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
)

// The tests of this package are also those of package object, from when the two
// were one. These are the names that they know its parts by.
type (
	envelope = object.Envelope
	entry    = object.Entry
	// These two as types without a name: the tests give their one field without
	// its name, which go vet allows for no type of another package.
	indexed = struct {
		ID string `json:"id"`
	}
	written = struct {
		Writes []coord.Write `json:"writes"`
	}
)

// They must stay the same.
var (
	_ = object.Indexed(indexed{})
	_ = object.Written(written{})
)

const (
	indexComplete = object.IndexComplete
	indexKey      = object.IndexKey
	keepWrites    = object.KeepWrites
	maxSkew       = object.MaxSkew
	stampAlways   = object.StampAlways
	stampLayout   = object.StampLayout
)

var (
	errCondition = object.ErrCondition

	entryAt    = object.EntryAt
	eventKey   = object.EventKey
	indexEntry = object.IndexEntry
	indexedID  = object.IndexedID
	recordKey  = object.RecordKey
	writesKey  = object.WritesKey
)

func (s *store) getJSON(ctx context.Context, key string, v any) (string, error) {
	return s.GetJSON(ctx, key, v)
}

func (s *store) put(ctx context.Context, key string, v any, etag string) error {
	return s.Store.Put(ctx, key, v, etag)
}

func (s *store) replace(ctx context.Context, key string, v any) error {
	return s.Replace(ctx, key, v)
}

func (s *store) registry(ctx context.Context) (envelope, string, error) { return s.Registry(ctx) }

// openReader opens the place of a coordinator once more, to read.
func openReader(t *testing.T, client *s3.Client, bucket, prefix string) *store {
	t.Helper()
	c, err := OpenReadOnly(ctx, client, bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	return c.(*store)
}

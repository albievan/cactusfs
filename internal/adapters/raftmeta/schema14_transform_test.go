package raftmeta

import (
	"errors"
	"testing"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// TestADocumentOfVersion3NeedsSchema14 (PLAN Goal AQ): a transformations
// document of version 3 - a rule with sub-buckets around its item - is
// refused in an entry below schema 14, as the release of schema 13 refuses a
// version it does not read, and the state stays below 14; it is kept by an
// entry of 14; and refused again by an entry of 13, though the state is of
// 14. A document of version 2 is kept by an entry of 13 as before.
func TestADocumentOfVersion3NeedsSchema14(t *testing.T) {
	t.Parallel()
	m := newMachine11(t)
	for _, name := range []string{"photos", "items"} {
		m.ok11(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: name, CreatedAt: m.at}})
	}
	v1, v2 := transformDoc(t, "items"), transformDocInto(t, "items", "catalogue")
	v3 := transformDocAround(t, "items", "north", "photos")
	stored := func() string {
		t.Helper()
		var document string
		if err := m.f.view(func(tx *bbolt.Tx) error {
			b, err := readBucket(tx, "photos")
			document = string(b.Config[bucket.ConfigTransformations])
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return document
	}
	m.ok11(configEntry("photos", bucket.ConfigTransformations, v1))
	for _, schema := range []byte{entrySchema11, entrySchema12, entrySchema13} {
		if r := m.as(schema, configEntry("photos", bucket.ConfigTransformations, v3)); !errors.Is(r.err, domain.ErrInvalidArgument) {
			t.Errorf("a document of version 3 in an entry of schema %d = %v, want %v", schema, r.err, domain.ErrInvalidArgument)
		}
		if got := stored(); got != string(v1) || stateSchemaOf(t, m.f) >= stateSchema14 {
			t.Errorf("after the refusal at %d: %s, state of schema %d", schema, got, stateSchemaOf(t, m.f))
		}
	}
	if r := m.as(entrySchema13, configEntry("photos", bucket.ConfigTransformations, v2)); r.err != nil {
		t.Errorf("a document of version 2 in an entry of schema 13 = %v", r.err)
	}
	if r := m.as(entrySchema14, configEntry("photos", bucket.ConfigTransformations, v3)); r.err != nil {
		t.Fatalf("a document of version 3 in an entry of schema 14 = %v", r.err)
	}
	if got := stored(); got != string(v3) || stateSchemaOf(t, m.f) != stateSchema14 {
		t.Errorf("after an entry of schema 14: %s, state of schema %d", got, stateSchemaOf(t, m.f))
	}
	if r := m.as(entrySchema13, configEntry("photos", bucket.ConfigTransformations, v1)); r.err != nil {
		t.Errorf("a document of version 1 in an entry of schema 13 = %v", r.err)
	}
	if r := m.as(entrySchema13, configEntry("photos", bucket.ConfigTransformations, v3)); !errors.Is(r.err, domain.ErrInvalidArgument) {
		t.Errorf("a document of version 3 in an entry of schema 13, in a state of 14 = %v, want %v", r.err, domain.ErrInvalidArgument)
	}
	if got := stored(); got != string(v1) {
		t.Errorf("after the last refusal: %s", got)
	}
	// Each document is of the schema that first says it.
	for name, test := range map[string]struct {
		document []byte
		want     byte
	}{
		"version 1": {v1, entrySchema11},
		"version 2": {v2, entrySchema12},
		"version 3": {v3, entrySchema14},
	} {
		if got := versionOf(configEntry("photos", bucket.ConfigTransformations, test.document)); got != test.want {
			t.Errorf("versionOf(a document of %s) = %d, want %d", name, got, test.want)
		}
	}
}

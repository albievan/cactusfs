package app

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// TestVersionEntryRoundTrip: what a catalogue entry keeps of a version is
// the version a restore makes again: its ID, time, ETag, headers, user
// metadata, tags and lock.
func TestVersionEntryRoundTrip(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	id := object.ID{1, 2, 3}
	for _, tc := range []struct {
		name string
		v    object.Version
	}{
		{"versioned, with everything", object.Version{
			Bucket: "photos", Key: "a/b.jpg", VersionID: id, Versioned: true, DataID: object.ID{9}, Size: 10, ETag: `"e"`,
			ModifiedAt: at, ContentType: "image/jpeg", ContentEncoding: "gzip", ContentDisposition: "inline",
			ContentLanguage: "en", CacheControl: "no-cache", CreatedBy: "alice", UserMetadata: map[string]string{"camera": "x"},
			Tags: map[string]string{"t": "1"},
			Lock: object.Lock{Retention: &object.Retention{Mode: object.Compliance, Until: at.Add(time.Hour)}, LegalHold: true},
		}},
		{"null version", object.Version{Bucket: "photos", Key: "n", DataID: object.ID{8}, Size: 1, ETag: `"n"`, ModifiedAt: at}},
		{"delete marker", object.Version{Bucket: "photos", Key: "gone", VersionID: id, Versioned: true, DeleteMarker: true, ModifiedAt: at}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := versionEntry(tc.v, true)
			if err := e.Validate(); e.DeleteMarker && err != nil {
				t.Fatalf("a delete marker's entry: %v", err)
			}
			got, err := versionOf(e, 7)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.v
			want.Seq, want.DataID = 7, object.ID{}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("versionOf(versionEntry(v)) =\n%+v\nwant\n%+v", got, want)
			}
		})
	}
	if _, err := versionOf(repo.Entry{Kind: repo.EntryVersion, Bucket: "photos", Key: "k", VersionID: "not an ID"}, 1); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a bad version ID = %v", err)
	}
}

// TestDecodeBucket: a bucket's configuration reads back only as the schema
// it was written in.
func TestDecodeBucket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data string
		want error
	}{
		{"schema 1", `{"schema":1,"name":"photos","versioning":"Enabled","object_lock":true}`, nil},
		{"schema 2", `{"schema":2,"name":"photos"}`, repo.ErrFormat},
		{"not JSON", `{`, repo.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := decodeBucket([]byte(tc.data))
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("decodeBucket = %v, want %v", err, tc.want)
			}
			if err == nil && (doc.Name != "photos" || !doc.ObjectLock) {
				t.Errorf("decodeBucket = %+v", doc)
			}
		})
	}
}

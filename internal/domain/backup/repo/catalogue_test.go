package repo_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

var at = time.Date(2026, 12, 24, 2, 0, 0, 123, time.UTC)

func chunkRefs(size int64) []repo.Ref {
	var refs []repo.Ref
	var i byte
	for left := size; left > 0; left -= repo.ChunkSize {
		n := uint32(min(left, repo.ChunkSize))
		refs = append(refs, repo.Ref{ID: repo.ID{i}, Size: n, SealedSize: n + 100})
		i++
	}
	return refs
}

func version(bucket, key string, size int64) repo.Entry {
	return repo.Entry{
		Kind: repo.EntryVersion, Bucket: bucket, Key: key, VersionID: "v-" + key, Latest: true, Size: size,
		ETag: "etag", ModifiedAt: at, ContentType: "text/plain", Metadata: map[string]string{"a": "1", "b": "2"},
		Tags: map[string]string{"t": "x"}, DataID: "data-" + key, Chunks: chunkRefs(size),
	}
}

func bucketEntry(name string) repo.Entry {
	return repo.Entry{Kind: repo.EntryBucket, Bucket: name, Config: []byte(`{"versioning":"Enabled"}`)}
}

// catalogue makes n versions in two buckets, in order.
func catalogue(n int) []repo.Entry {
	out := []repo.Entry{bucketEntry("alpha")}
	for i := range n {
		if i == n/2 {
			out = append(out, bucketEntry("beta"))
		}
		b := "alpha"
		if i >= n/2 {
			b = "beta"
		}
		out = append(out, version(b, fmt.Sprintf("dir/%06d.txt", i), int64(i%3)*1000))
	}
	return out
}

func TestEntryValidate(t *testing.T) {
	t.Parallel()
	with := func(e repo.Entry, change func(*repo.Entry)) repo.Entry {
		e.Chunks = slices.Clone(e.Chunks)
		change(&e)
		return e
	}
	big := int64(repo.MaxInlineChunks)*repo.ChunkSize + 1
	good := version("photos", "a.jpg", 2*repo.ChunkSize+5)
	tests := []struct {
		name string
		e    repo.Entry
		ok   bool
	}{
		{"a version", good, true},
		{"empty", version("photos", "empty", 0), true},
		{"a bucket", bucketEntry("photos"), true},
		{"a delete marker", repo.Entry{Kind: repo.EntryVersion, Bucket: "photos", Key: "k", VersionID: "v", DeleteMarker: true, ModifiedAt: at}, true},
		{"locked", with(good, func(e *repo.Entry) {
			e.LockMode, e.RetainUntil, e.LegalHold = repo.LockCompliance, at.AddDate(1, 0, 0), true
		}), true},
		{"chunk lists", with(good, func(e *repo.Entry) { e.Size, e.Chunks, e.Lists = big, nil, []repo.Ref{{Size: 100}} }), true},
		{"no kind", with(good, func(e *repo.Entry) { e.Kind = 0 }), false},
		{"a bad bucket", with(good, func(e *repo.Entry) { e.Bucket = "Photos" }), false},
		{"a bucket with a key", with(bucketEntry("photos"), func(e *repo.Entry) { e.Key = "k" }), false},
		{"a bucket's configuration too large", with(bucketEntry("photos"), func(e *repo.Entry) { e.Config = make([]byte, repo.MaxBucketConfigBytes+1) }), false},
		{"a version with configuration", with(good, func(e *repo.Entry) { e.Config = []byte("x") }), false},
		{"no key", with(good, func(e *repo.Entry) { e.Key = "" }), false},
		{"a key not UTF-8", with(good, func(e *repo.Entry) { e.Key = "\xff" }), false},
		{"a long key", with(good, func(e *repo.Entry) { e.Key = strings.Repeat("k", 1025) }), false},
		{"a long ETag", with(good, func(e *repo.Entry) { e.ETag = strings.Repeat("e", 257) }), false},
		{"a time out of range", with(good, func(e *repo.Entry) { e.ModifiedAt = time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC) }), false},
		{"a negative size", with(good, func(e *repo.Entry) { e.Size = -1 }), false},
		{"too large", with(good, func(e *repo.Entry) { e.Size = repo.MaxObjectSize + 1 }), false},
		{"too many tags", with(good, func(e *repo.Entry) {
			e.Tags = map[string]string{}
			for i := range repo.MaxTags + 1 {
				e.Tags[fmt.Sprint(i)] = ""
			}
		}), false},
		{"a huge value", with(good, func(e *repo.Entry) { e.Metadata = map[string]string{"k": strings.Repeat("v", repo.MaxMetadataBytes+1)} }), false},
		{"a retention without a mode", with(good, func(e *repo.Entry) { e.RetainUntil = at }), false},
		{"a mode without a retention", with(good, func(e *repo.Entry) { e.LockMode = repo.LockGovernance }), false},
		{"a bad mode", with(good, func(e *repo.Entry) { e.LockMode, e.RetainUntil = "LEGAL", at }), false},
		{"a marker with data", with(good, func(e *repo.Entry) { e.DeleteMarker = true }), false},
		{"chunks short", with(good, func(e *repo.Entry) { e.Chunks = e.Chunks[:2] }), false},
		{"a chunk of the wrong size", with(good, func(e *repo.Entry) { e.Chunks[0].Size-- }), false},
		{"the last chunk of the wrong size", with(good, func(e *repo.Entry) { e.Chunks[2].Size++ }), false},
		{"lists and chunks", with(good, func(e *repo.Entry) { e.Size, e.Lists = big, []repo.Ref{{}} }), false},
		{"lists for a small version", with(good, func(e *repo.Entry) { e.Chunks, e.Lists = nil, []repo.Ref{{}} }), false},
		{"too many lists", with(good, func(e *repo.Entry) { e.Size, e.Chunks, e.Lists = big, nil, make([]repo.Ref, repo.MaxChunkLists+1) }), false},
		{"a list too large", with(good, func(e *repo.Entry) { e.Size, e.Chunks, e.Lists = big, nil, []repo.Ref{{Size: repo.MaxPageBytes + 1}} }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.e.Validate()
			if (err == nil) != tt.ok {
				t.Fatalf("Validate = %v", err)
			}
			_, encErr := repo.EncodeEntry(tt.e)
			if (encErr == nil) != tt.ok {
				t.Errorf("EncodeEntry = %v", encErr)
			}
		})
	}
}

// TestEntriesRoundTrip is the property of entries: decoding an encoding
// gives the entry back, and encoding it again gives the same bytes.
func TestEntriesRoundTrip(t *testing.T) {
	t.Parallel()
	property := func(key string, size uint32, marker, latest, hold bool, tags map[string]string, nanos int64) bool {
		if key == "" || len(key) > repo.MaxKeyBytes || !utf8Valid(key) || len(tags) > repo.MaxTags {
			return true
		}
		for k, v := range tags {
			if len(k) > repo.MaxMetadataBytes || len(v) > repo.MaxMetadataBytes {
				return true
			}
		}
		e := version("bucket", key, int64(size%(3*repo.ChunkSize)))
		e.Latest, e.LegalHold, e.Tags = latest, hold, tags
		if len(tags) == 0 {
			e.Tags = nil
		}
		e.ModifiedAt = time.Unix(0, nanos%(1<<62)).UTC()
		if hold {
			e.LockMode, e.RetainUntil = repo.LockGovernance, e.ModifiedAt.Add(time.Hour)
		}
		if marker {
			e = repo.Entry{Kind: repo.EntryVersion, Bucket: "bucket", Key: key, DeleteMarker: true, Latest: latest}
		}
		b, err := repo.EncodeEntry(e)
		if err != nil {
			return false
		}
		got, err := repo.DecodeEntry(b)
		if err != nil || !reflect.DeepEqual(normal(got), normal(e)) {
			return false
		}
		again, err := repo.EncodeEntry(got)
		return err == nil && bytes.Equal(again, b)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\uFFFD") == s }

// normal makes times comparable with reflect.DeepEqual.
func normal(e repo.Entry) repo.Entry {
	if !e.ModifiedAt.IsZero() {
		e.ModifiedAt = e.ModifiedAt.UTC()
	}
	if !e.RetainUntil.IsZero() {
		e.RetainUntil = e.RetainUntil.UTC()
	}
	return e
}

func TestPages(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	entries := catalogue(5000)
	pages, err := k.Paginate(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) < 5 || len(pages) > 200 {
		t.Errorf("%d pages for %d entries", len(pages), len(entries))
	}
	var back []repo.Entry
	for i, p := range pages {
		if p.Entries < repo.PageMinEntries && i != len(pages)-1 {
			t.Errorf("page %d holds %d entries", i, p.Entries)
		}
		if k.PageID(p.Plaintext) != p.ID {
			t.Errorf("page %d: ID", i)
		}
		sealed, ref, err := k.SealPage(p, &counter{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := k.OpenPage(ref, sealed)
		if err != nil || len(got) != p.Entries || repo.PositionOf(got[0]) != ref.First {
			t.Fatalf("OpenPage %d = %d entries, %v", i, len(got), err)
		}
		back = append(back, got...)
	}
	if len(back) != len(entries) {
		t.Fatalf("%d entries back of %d", len(back), len(entries))
	}
	for i := range back {
		if !reflect.DeepEqual(normal(back[i]), normal(entries[i])) {
			t.Fatalf("entry %d changed", i)
		}
	}

	// The same contents give the same pages.
	again, _ := k.Paginate(catalogue(5000))
	if !samePages(pages, again) {
		t.Error("the same catalogue gave other pages")
	}

	// One version changed rewrites its own page and at most one beside it.
	changed := catalogue(5000)
	changed[2600].ETag = "changed"
	after, _ := k.Paginate(changed)
	if n := newPages(pages, after); n < 1 || n > 2 {
		t.Errorf("one change rewrote %d pages", n)
	}
	// A version inserted, or one removed, does the same.
	inserted := append(append(append([]repo.Entry(nil), changed[:1001]...), version("alpha", "dir/000999.txt~", 1)), changed[1001:]...)
	afterInsert, err := k.Paginate(inserted)
	if err != nil {
		t.Fatal(err)
	}
	if n := newPages(after, afterInsert); n < 1 || n > 2 {
		t.Errorf("an insertion rewrote %d pages", n)
	}
	removed := append(append([]repo.Entry(nil), changed[:3001]...), changed[3002:]...)
	afterRemove, err := k.Paginate(removed)
	if err != nil {
		t.Fatal(err)
	}
	if n := newPages(after, afterRemove); n < 1 || n > 2 {
		t.Errorf("a removal rewrote %d pages", n)
	}
	// Another repository cuts the same catalogue elsewhere.
	other, _ := repo.DeriveKeys(seq(9, 32), repoID)
	otherPages, _ := other.Paginate(catalogue(5000))
	if newPages(pages, otherPages) == 0 {
		t.Error("another repository's pages are named alike")
	}
}

func samePages(a, b []repo.Page) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func newPages(before, after []repo.Page) int {
	old := map[repo.ID]bool{}
	for _, p := range before {
		old[p.ID] = true
	}
	n := 0
	for _, p := range after {
		if !old[p.ID] {
			n++
		}
	}
	return n
}

func TestPagerRefusesDisorder(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	tests := []struct {
		name    string
		entries []repo.Entry
	}{
		{"keys out of order", []repo.Entry{version("a12", "b", 1), version("a12", "a", 1)}},
		{"buckets out of order", []repo.Entry{version("b12", "a", 1), version("a12", "a", 1)}},
		{"a bucket after its versions", []repo.Entry{version("a12", "a", 1), bucketEntry("a12")}},
		{"a bucket twice", []repo.Entry{bucketEntry("a12"), bucketEntry("a12")}},
		{"an invalid entry", []repo.Entry{{Kind: repo.EntryVersion, Bucket: "a12"}}},
	}
	for _, tt := range tests {
		if _, err := k.Paginate(tt.entries); !errors.Is(err, repo.ErrInvalid) {
			t.Errorf("%s: Paginate = %v", tt.name, err)
		}
		if _, err := repo.EncodePage(tt.entries); err == nil {
			t.Errorf("%s: EncodePage succeeded", tt.name)
		}
	}
	// Versions of one key follow each other in any order.
	two := []repo.Entry{version("a12", "k", 1), version("a12", "k", 2)}
	two[1].VersionID = "older"
	if _, err := repo.EncodePage(two); err != nil {
		t.Errorf("two versions of a key: %v", err)
	}
	if _, err := repo.EncodePage(nil); err == nil {
		t.Error("an empty page encoded")
	}
	if p, ok := k.NewPager().Finish(); ok {
		t.Errorf("an empty pager finished a page %v", p.ID)
	}
}

func TestPagesStayWithinBounds(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	// Entries of about 600 KiB each: a page holds at most 4 MiB.
	var entries []repo.Entry
	for i := range 20 {
		e := version("big", fmt.Sprintf("k%02d", i), 1)
		e.Metadata = map[string]string{}
		for j := range 75 {
			e.Metadata[fmt.Sprintf("m%02d", j)] = strings.Repeat("v", repo.MaxMetadataBytes)
		}
		entries = append(entries, e)
	}
	pages, err := k.Paginate(entries)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, p := range pages {
		if len(p.Plaintext) > repo.MaxPageBytes {
			t.Errorf("a page of %d bytes", len(p.Plaintext))
		}
		total += p.Entries
	}
	if total != len(entries) || len(pages) < 3 {
		t.Errorf("%d pages, %d entries", len(pages), total)
	}
	// At most PageMaxEntries entries a page, even without a boundary.
	small := make([]repo.Entry, 0, repo.PageMaxEntries+10)
	for i := range repo.PageMaxEntries + 10 {
		small = append(small, version("many", fmt.Sprintf("%08d", i), 0))
	}
	pages, _ = k.Paginate(small)
	for _, p := range pages {
		if p.Entries > repo.PageMaxEntries {
			t.Errorf("a page of %d entries", p.Entries)
		}
	}
}

func TestOpenPageRefusesAnother(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	pages, _ := k.Paginate(catalogue(3000))
	sealed, ref, err := k.SealPage(pages[1], &counter{})
	if err != nil {
		t.Fatal(err)
	}
	wrongCount := ref
	wrongCount.Entries++
	if _, err := k.OpenPage(wrongCount, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a wrong count = %v", err)
	}
	wrongFirst := ref
	wrongFirst.First.Key = "elsewhere"
	if _, err := k.OpenPage(wrongFirst, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a wrong first position = %v", err)
	}
	notItsID := pages[1]
	notItsID.ID = pages[0].ID
	if _, _, err := k.SealPage(notItsID, &counter{}); !errors.Is(err, repo.ErrInvalid) {
		t.Errorf("a page not of its ID sealed: %v", err)
	}
	// A page sealed under another page's ID is refused by its HMAC.
	forged, _ := k.Seal(repo.ClassPage, pages[0].ID, pages[1].Plaintext, &counter{})
	forgedRef := ref
	forgedRef.Ref = repo.RefOf(pages[0].ID, len(pages[1].Plaintext), forged)
	if _, err := k.OpenPage(forgedRef, forged); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a forged page = %v", err)
	}
}

func TestDecodePageRefusesNonCanonical(t *testing.T) {
	t.Parallel()
	good, err := repo.EncodePage([]repo.Entry{version("abc", "k", 1)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.DecodePage(good); err != nil {
		t.Fatal(err)
	}
	tests := map[string][]byte{
		"empty":           {},
		"another format":  append([]byte{2}, good[1:]...),
		"no entries":      {1, 0},
		"bytes after":     append(bytes.Clone(good), 0),
		"an overlong len": append([]byte{1, 0x81, 0x00}, good[2:]...),
		"cut short":       good[:len(good)-1],
		"too large":       make([]byte, repo.MaxPageBytes+1),
	}
	for name, b := range tests {
		if _, err := repo.DecodePage(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

func TestCheckChunksAndLists(t *testing.T) {
	t.Parallel()
	k := testKeys(t)
	refs := chunkRefs(3*repo.ChunkSize + 7)
	if err := repo.CheckChunks(3*repo.ChunkSize+7, refs); err != nil {
		t.Error(err)
	}
	if err := repo.CheckChunks(0, nil); err != nil {
		t.Error(err)
	}
	if err := repo.CheckChunks(3*repo.ChunkSize+8, refs); err == nil {
		t.Error("chunks of another size")
	}
	sealed, ref, err := k.SealChunkList(refs, &counter{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := k.OpenChunkList(ref, sealed)
	if err != nil || !reflect.DeepEqual(got, refs) {
		t.Errorf("OpenChunkList = %v, %v", got, err)
	}
	bad := ref
	bad.SealedHash[3] ^= 1
	if _, err := k.OpenChunkList(bad, sealed); !errors.Is(err, repo.ErrCorrupt) {
		t.Errorf("a wrong hash = %v", err)
	}
	for _, list := range [][]repo.Ref{nil, make([]repo.Ref, repo.MaxListRefs+1), {{Size: 0}}, {{Size: repo.ChunkSize + 1}}} {
		if _, err := repo.EncodeChunkList(list); err == nil {
			t.Errorf("a list of %d encoded", len(list))
		}
	}
	plain, _ := repo.EncodeChunkList(refs)
	for name, b := range map[string][]byte{
		"another format": append([]byte{9}, plain[1:]...),
		"empty":          {1, 0},
		"cut short":      plain[:len(plain)-1],
		"a zero chunk":   append(bytes.Clone(plain[:2+32]), make([]byte, len(plain)-2-32)...),
	} {
		if _, err := repo.DecodeChunkList(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if k.ListID(plain) == k.PageID(plain) {
		t.Error("a list and a page of one plaintext share an ID")
	}
}

func TestPositions(t *testing.T) {
	t.Parallel()
	a := repo.Position{Bucket: "a", Kind: repo.EntryBucket}
	b := repo.Position{Bucket: "a", Kind: repo.EntryVersion, Key: ""}
	c := repo.Position{Bucket: "a", Kind: repo.EntryVersion, Key: "k"}
	d := repo.Position{Bucket: "b", Kind: repo.EntryBucket}
	order := []repo.Position{a, b, c, d}
	for i, p := range order {
		for j, q := range order {
			got := p.Compare(q)
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got != want {
				t.Errorf("Compare(%d, %d) = %d", i, j, got)
			}
		}
	}
}

// FuzzCataloguePage checks that any bytes either fail to decode as a page,
// or decode to entries that encode to the same bytes: the encoding is
// canonical, so equal pages have equal IDs.
func FuzzCataloguePage(f *testing.F) {
	k := testKeys(f)
	pages, err := k.Paginate(catalogue(40))
	if err != nil {
		f.Fatal(err)
	}
	for _, p := range pages {
		f.Add(p.Plaintext)
	}
	marker, _ := repo.EncodePage([]repo.Entry{bucketEntry("abc"), {Kind: repo.EntryVersion, Bucket: "abc", Key: "k", DeleteMarker: true}})
	f.Add(marker)
	f.Add([]byte{1, 1, 3, 1, 3, 'a', 'b', 'c'})
	f.Fuzz(func(t *testing.T, b []byte) {
		entries, err := repo.DecodePage(b)
		if err != nil {
			return
		}
		again, err := repo.EncodePage(entries)
		if err != nil {
			t.Fatalf("decoded entries do not encode: %v", err)
		}
		if !bytes.Equal(again, b) {
			t.Fatalf("not canonical:\n in %x\nout %x", b, again)
		}
		for _, e := range entries {
			if e.Validate() != nil || !backup.ValidBucketName(e.Bucket) {
				t.Fatal("an invalid entry decoded")
			}
		}
	})
}

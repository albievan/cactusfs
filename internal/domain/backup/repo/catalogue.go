package repo

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

// EntryKind is what a catalogue entry describes.
type EntryKind byte

// The kinds of catalogue entry.
const (
	// EntryBucket is a bucket and its configuration: the first entry of
	// each bucket.
	EntryBucket EntryKind = 1
	// EntryVersion is a version of an object, or a delete marker.
	EntryVersion EntryKind = 2
)

// The bounds of catalogue entries and pages.
const (
	MaxKeyBytes          = 1024
	MaxVersionIDBytes    = 1024
	MaxETagBytes         = 256
	MaxContentTypeBytes  = 1024
	MaxDataIDBytes       = 256
	MaxMetadata          = 128
	MaxMetadataBytes     = 8 << 10
	MaxTags              = 50
	MaxBucketConfigBytes = 1 << 20
	// MaxObjectSize is the largest version a catalogue describes: S3's
	// 5 TiB.
	MaxObjectSize = 5 << 40
	// MaxInlineChunks is how many chunks an entry names itself (32 GiB); a
	// larger version names chunk lists, at most MaxChunkLists of at most
	// MaxListRefs chunks each.
	MaxInlineChunks = 4096
	MaxChunkLists   = 64
	MaxListRefs     = 16384
	// MaxEntryBytes bounds an encoded entry.
	MaxEntryBytes = 2 << 20
	// PageTargetEntries is the mean number of entries a page holds; a page
	// holds at least PageMinEntries (but the last) and at most
	// PageMaxEntries, and never more than MaxPageBytes.
	PageTargetEntries = 256
	PageMinEntries    = 16
	PageMaxEntries    = 4096
	// pageOverhead bounds what a page adds to its entries.
	pageOverhead = 1 + binary.MaxVarintLen64
)

// Lock modes of an entry, as S3 names them.
const (
	LockGovernance = "GOVERNANCE"
	LockCompliance = "COMPLIANCE"
)

// Entry is one entry of a data backup's catalogue: a bucket with its
// configuration, or a version of an object with its metadata and the chunks
// of its data.
type Entry struct {
	Kind   EntryKind
	Bucket string
	// Config is the bucket's configuration, as the app encodes it, of an
	// EntryBucket: versioning, Object Lock, policy, CORS, tagging, tag
	// rules and catalogue, quota, sub-buckets, lifecycle, transformations,
	// notification and replication configuration.
	Config []byte

	// Key and VersionID name a version.
	Key, VersionID string
	// DeleteMarker and Latest say what it was at the cut.
	DeleteMarker, Latest bool
	// Size, ETag, ModifiedAt and ContentType are as S3 shows them.
	Size        int64
	ETag        string
	ModifiedAt  time.Time
	ContentType string
	// Metadata is its user and system metadata, Tags its tags.
	Metadata, Tags map[string]string
	// LockMode and RetainUntil are its Object Lock retention, LegalHold
	// its legal hold.
	LockMode    string
	RetainUntil time.Time
	LegalHold   bool
	// DataID is the version's data ID in the deployment: a later backup
	// that finds the same data ID, size and ETag reuses the chunks unread.
	DataID string
	// Chunks are the chunks of its data, in order; or, of a version larger
	// than MaxInlineChunks chunks, Lists name chunk lists that do.
	Chunks []Ref
	Lists  []Ref
}

// Position is where an entry sorts: by bucket, then the bucket's own entry,
// then by key. The versions of one key follow each other in the order the
// cut lists them.
type Position struct {
	Bucket, Key string
	Kind        EntryKind
}

// PositionOf returns where an entry sorts.
func PositionOf(e Entry) Position {
	return Position{Bucket: e.Bucket, Key: e.Key, Kind: e.Kind}
}

// Compare orders two positions.
func (p Position) Compare(q Position) int {
	if c := strings.Compare(p.Bucket, q.Bucket); c != 0 {
		return c
	}
	if p.Kind != q.Kind {
		if p.Kind < q.Kind {
			return -1
		}
		return 1
	}
	return strings.Compare(p.Key, q.Key)
}

// follows checks that an entry may come after the one before it.
func follows(prev, next Entry) error {
	switch c := PositionOf(prev).Compare(PositionOf(next)); {
	case c > 0:
		return invalid("catalogue entries out of order")
	case c == 0 && next.Kind == EntryBucket:
		return invalid("a bucket listed twice")
	}
	return nil
}

// Validate checks an entry against the format's bounds.
func (e Entry) Validate() error {
	if !backup.ValidBucketName(e.Bucket) {
		return invalid("an entry names a valid bucket")
	}
	switch e.Kind {
	case EntryBucket:
		if len(e.Config) > MaxBucketConfigBytes {
			return invalid("a bucket's configuration is at most 1 MiB")
		}
		if e.Key != "" || e.VersionID != "" || e.DeleteMarker || e.Latest || e.Size != 0 || e.ETag != "" ||
			!e.ModifiedAt.IsZero() || e.ContentType != "" || len(e.Metadata) > 0 || len(e.Tags) > 0 ||
			e.LockMode != "" || !e.RetainUntil.IsZero() || e.LegalHold || e.DataID != "" || len(e.Chunks) > 0 || len(e.Lists) > 0 {
			return invalid("a bucket's entry describes no version")
		}
		return nil
	case EntryVersion:
	default:
		return invalid("an entry is a bucket or a version")
	}
	switch {
	case len(e.Config) > 0:
		return invalid("a version's entry has no bucket configuration")
	case e.Key == "" || len(e.Key) > MaxKeyBytes || !utf8.ValidString(e.Key):
		return invalid("a key is 1 to 1024 bytes of UTF-8")
	case len(e.VersionID) > MaxVersionIDBytes || len(e.ETag) > MaxETagBytes ||
		len(e.ContentType) > MaxContentTypeBytes || len(e.DataID) > MaxDataIDBytes:
		return invalid("a text of a version is too long")
	case !validTime(e.ModifiedAt) || !validTime(e.RetainUntil):
		return invalid("a time out of range")
	case e.Size < 0 || e.Size > MaxObjectSize:
		return invalid("a size is 0 to 5 TiB")
	case len(e.Metadata) > MaxMetadata || len(e.Tags) > MaxTags || !mapFits(e.Metadata) || !mapFits(e.Tags):
		return invalid("too much metadata or too many tags")
	}
	switch e.LockMode {
	case "":
		if !e.RetainUntil.IsZero() {
			return invalid("a retention date needs a lock mode")
		}
	case LockGovernance, LockCompliance:
		if e.RetainUntil.IsZero() {
			return invalid("a lock mode needs a retention date")
		}
	default:
		return invalid("a lock mode is GOVERNANCE or COMPLIANCE")
	}
	if e.DeleteMarker {
		if e.Size != 0 || e.ETag != "" || e.DataID != "" || len(e.Chunks) > 0 || len(e.Lists) > 0 {
			return invalid("a delete marker has no data")
		}
		return nil
	}
	if len(e.Lists) == 0 {
		return CheckChunks(e.Size, e.Chunks)
	}
	switch {
	case len(e.Chunks) > 0:
		return invalid("an entry names its chunks or chunk lists, not both")
	case e.Size <= int64(MaxInlineChunks)*ChunkSize:
		return invalid("a version of at most 4096 chunks names them itself")
	case len(e.Lists) > MaxChunkLists:
		return invalid("too many chunk lists")
	}
	for _, l := range e.Lists {
		if l.Size > MaxPageBytes {
			return invalid("a chunk list is at most 4 MiB")
		}
	}
	return nil
}

// CheckChunks checks that chunks cover a version of a size: every chunk
// but the last ChunkSize bytes, the last at least one byte, none for an
// empty version.
func CheckChunks(size int64, chunks []Ref) error {
	want := (size + ChunkSize - 1) / ChunkSize
	if int64(len(chunks)) != want {
		return invalid("the chunks do not cover the version")
	}
	for i, c := range chunks {
		expect := int64(ChunkSize)
		if i == len(chunks)-1 {
			expect = size - int64(i)*ChunkSize
		}
		if int64(c.Size) != expect {
			return invalid("a chunk of the wrong size")
		}
	}
	return nil
}

func mapFits(m map[string]string) bool {
	for k, v := range m {
		if len(k) > MaxMetadataBytes || len(v) > MaxMetadataBytes {
			return false
		}
	}
	return true
}

// EncodeEntry returns the canonical encoding of an entry.
func EncodeEntry(e Entry) ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	b := appendEntry(nil, e)
	if len(b) > MaxEntryBytes {
		return nil, invalid("an entry is at most 2 MiB")
	}
	return b, nil
}

func appendEntry(b []byte, e Entry) []byte {
	b = append(b, byte(e.Kind))
	b = appendString(b, e.Bucket)
	if e.Kind == EntryBucket {
		return appendBytes(b, e.Config)
	}
	b = appendString(b, e.Key)
	b = appendString(b, e.VersionID)
	var flags byte
	if e.DeleteMarker {
		flags |= 1
	}
	if e.Latest {
		flags |= 2
	}
	if e.LegalHold {
		flags |= 4
	}
	b = append(b, flags)
	b = appendUvarint(b, toUint64(e.Size))
	b = appendString(b, e.ETag)
	b = appendTime(b, e.ModifiedAt)
	b = appendString(b, e.ContentType)
	b = appendMap(b, e.Metadata)
	b = appendMap(b, e.Tags)
	b = appendString(b, e.LockMode)
	b = appendTime(b, e.RetainUntil)
	b = appendString(b, e.DataID)
	b = appendUvarint(b, uint64(len(e.Chunks)))
	for _, c := range e.Chunks {
		b = appendRef(b, c)
	}
	b = appendUvarint(b, uint64(len(e.Lists)))
	for _, l := range e.Lists {
		b = appendRef(b, l)
	}
	return b
}

// DecodeEntry reads an entry from its canonical encoding.
func DecodeEntry(b []byte) (Entry, error) {
	r := &reader{b: b}
	e := decodeEntry(r)
	if err := r.end(); err != nil {
		return Entry{}, err
	}
	if err := e.Validate(); err != nil {
		return Entry{}, corrupt("an entry out of bounds")
	}
	return e, nil
}

func decodeEntry(r *reader) Entry {
	e := Entry{Kind: EntryKind(r.byte()), Bucket: r.string(63)}
	switch e.Kind {
	case EntryBucket:
		e.Config = r.bytes(MaxBucketConfigBytes)
		if len(e.Config) == 0 {
			e.Config = nil
		}
		return e
	case EntryVersion:
	default:
		r.fail("an entry's kind")
		return Entry{}
	}
	e.Key = r.string(MaxKeyBytes)
	e.VersionID = r.string(MaxVersionIDBytes)
	flags := r.byte()
	if flags&^7 != 0 {
		r.fail("an entry's flags")
	}
	e.DeleteMarker, e.Latest, e.LegalHold = flags&1 != 0, flags&2 != 0, flags&4 != 0
	e.Size = toInt64(r.uvarint(MaxObjectSize))
	e.ETag = r.string(MaxETagBytes)
	e.ModifiedAt = r.time()
	e.ContentType = r.string(MaxContentTypeBytes)
	e.Metadata = r.stringMap(MaxMetadata, MaxMetadataBytes)
	e.Tags = r.stringMap(MaxTags, MaxMetadataBytes)
	e.LockMode = r.string(16)
	e.RetainUntil = r.time()
	e.DataID = r.string(MaxDataIDBytes)
	if n := r.uvarint(MaxInlineChunks); n > 0 {
		e.Chunks = make([]Ref, 0, n)
		for range n {
			e.Chunks = append(e.Chunks, r.ref())
		}
	}
	if n := r.uvarint(MaxChunkLists); n > 0 {
		e.Lists = make([]Ref, 0, n)
		for range n {
			e.Lists = append(e.Lists, r.ref())
		}
	}
	return e
}

// EncodePage returns the plaintext of a page of entries, in order:
// format (1) | count | each entry's length and encoding.
func EncodePage(entries []Entry) ([]byte, error) {
	if len(entries) == 0 || len(entries) > PageMaxEntries {
		return nil, invalid("a page holds 1 to 4096 entries")
	}
	b := append([]byte{FormatVersion}, appendUvarint(nil, uint64(len(entries)))...)
	for i, e := range entries {
		if i > 0 {
			if err := follows(entries[i-1], e); err != nil {
				return nil, err
			}
		}
		eb, err := EncodeEntry(e)
		if err != nil {
			return nil, err
		}
		b = appendBytes(b, eb)
	}
	if len(b) > MaxPageBytes {
		return nil, invalid("a page is at most 4 MiB")
	}
	return b, nil
}

// DecodePage reads the entries of a page's plaintext.
func DecodePage(plaintext []byte) ([]Entry, error) {
	if len(plaintext) > MaxPageBytes {
		return nil, corrupt("a page larger than 4 MiB")
	}
	r := &reader{b: plaintext}
	if v := r.byte(); r.err == nil && v != FormatVersion {
		return nil, fmt.Errorf("%w: page of format %d", ErrFormat, v)
	}
	n := r.uvarint(PageMaxEntries)
	if r.err == nil && n == 0 {
		r.fail("an empty page")
	}
	entries := make([]Entry, 0, min(n, PageMaxEntries))
	for range n {
		eb := r.take(r.uvarint(MaxEntryBytes))
		if r.err != nil {
			return nil, r.err
		}
		e, err := DecodeEntry(eb)
		if err != nil {
			return nil, err
		}
		if len(entries) > 0 && follows(entries[len(entries)-1], e) != nil {
			return nil, corrupt("page entries out of order")
		}
		entries = append(entries, e)
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	return entries, nil
}

// PageID names a page: an HMAC of its plaintext under the index key. Equal
// pages have equal IDs, so a page a later backup writes again is not
// uploaded again.
func (k Keys) PageID(plaintext []byte) ID {
	if !k.derived {
		return ID{}
	}
	return mac(k.index[:], []byte("page"), plaintext)
}

// boundary reports whether a page may end after an entry: an HMAC of the
// entry's encoding, under the index key, below 2^32/PageTargetEntries. It
// depends on the entry alone, so a change rewrites only its own page and
// the boundaries after it fall where they fell.
func (k Keys) boundary(encoded []byte) bool {
	h := mac(k.index[:], []byte("boundary"), encoded)
	return binary.BigEndian.Uint32(h[:4]) < (1<<32)/PageTargetEntries
}

// Page is a page of a catalogue, made by a Pager.
type Page struct {
	ID        ID
	Plaintext []byte
	Entries   int
	First     Position
}

// PageRef is a page as a manifest names it: its Ref, how many entries it
// holds, and where its first entry sorts, so that a browse or a restore of
// a prefix opens only the pages it needs.
type PageRef struct {
	Ref
	Entries uint32
	First   Position
}

// Pager cuts the entries of a catalogue, given in order, into pages with
// content-defined boundaries.
type Pager struct {
	keys    Keys
	pending [][]byte
	size    int
	first   Position
	last    Entry
	started bool
}

// NewPager returns a Pager for a catalogue of the repository.
func (k Keys) NewPager() *Pager {
	return &Pager{keys: k}
}

// Add adds the next entry and returns the pages it completes: none, one, or
// two when the entry overflowed the page before and ended its own.
func (p *Pager) Add(e Entry) ([]Page, error) {
	if err := p.keys.usable(); err != nil {
		return nil, err
	}
	if p.started {
		if err := follows(p.last, e); err != nil {
			return nil, err
		}
	}
	eb, err := EncodeEntry(e)
	if err != nil {
		return nil, err
	}
	var out []Page
	if len(p.pending) > 0 && p.size+len(eb)+binary.MaxVarintLen64+pageOverhead > MaxPageBytes {
		out = append(out, p.flush())
	}
	if len(p.pending) == 0 {
		p.first = PositionOf(e)
	}
	p.pending = append(p.pending, eb)
	p.size += len(eb) + len(appendUvarint(nil, uint64(len(eb))))
	p.last, p.started = e, true
	if len(p.pending) >= PageMaxEntries || (len(p.pending) >= PageMinEntries && p.keys.boundary(eb)) {
		out = append(out, p.flush())
	}
	return out, nil
}

// Finish returns the last page, or false when the last entry ended one.
func (p *Pager) Finish() (Page, bool) {
	if len(p.pending) == 0 {
		return Page{}, false
	}
	return p.flush(), true
}

func (p *Pager) flush() Page {
	b := append([]byte{FormatVersion}, appendUvarint(nil, uint64(len(p.pending)))...)
	for _, eb := range p.pending {
		b = appendBytes(b, eb)
	}
	page := Page{ID: p.keys.PageID(b), Plaintext: b, Entries: len(p.pending), First: p.first}
	p.pending, p.size = nil, 0
	return page
}

// Paginate cuts a whole catalogue into pages.
func (k Keys) Paginate(entries []Entry) ([]Page, error) {
	p := k.NewPager()
	var out []Page
	for _, e := range entries {
		pages, err := p.Add(e)
		if err != nil {
			return nil, err
		}
		out = append(out, pages...)
	}
	if last, ok := p.Finish(); ok {
		out = append(out, last)
	}
	return out, nil
}

// EncodeChunkList returns the plaintext of a chunk list: format (1) |
// count | the Refs.
func EncodeChunkList(refs []Ref) ([]byte, error) {
	if len(refs) == 0 || len(refs) > MaxListRefs {
		return nil, invalid("a chunk list names 1 to 16384 chunks")
	}
	b := append([]byte{FormatVersion}, appendUvarint(nil, uint64(len(refs)))...)
	for _, ref := range refs {
		if ref.Size == 0 || ref.Size > ChunkSize {
			return nil, invalid("a chunk of the wrong size")
		}
		b = appendRef(b, ref)
	}
	return b, nil
}

// DecodeChunkList reads the Refs of a chunk list's plaintext.
func DecodeChunkList(plaintext []byte) ([]Ref, error) {
	r := &reader{b: plaintext}
	if v := r.byte(); r.err == nil && v != FormatVersion {
		return nil, fmt.Errorf("%w: chunk list of format %d", ErrFormat, v)
	}
	n := r.uvarint(MaxListRefs)
	if r.err == nil && n == 0 {
		r.fail("an empty chunk list")
	}
	if r.err == nil && uint64(len(r.b)) != n*refSize {
		r.fail("a chunk list of the wrong length")
	}
	refs := make([]Ref, 0, min(n, MaxListRefs))
	for range n {
		ref := r.ref()
		if r.err == nil && (ref.Size == 0 || ref.Size > ChunkSize) {
			r.fail("a chunk of the wrong size")
		}
		refs = append(refs, ref)
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	return refs, nil
}

// ListID names a chunk list: an HMAC of its plaintext under the index key.
func (k Keys) ListID(plaintext []byte) ID {
	if !k.derived {
		return ID{}
	}
	return mac(k.index[:], []byte("list"), plaintext)
}

// sealPage seals a page, and returns its sealed bytes and how a manifest
// names it.
func (k Keys) sealPage(p Page, entropy io.Reader) ([]byte, PageRef, error) {
	if !sameID(k.PageID(p.Plaintext), p.ID) {
		return nil, PageRef{}, invalid("a page that is not its ID's")
	}
	sealed, err := k.Seal(ClassPage, p.ID, p.Plaintext, entropy)
	if err != nil {
		return nil, PageRef{}, err
	}
	return sealed, PageRef{Ref: RefOf(p.ID, len(p.Plaintext), sealed), Entries: sat32i(p.Entries), First: p.First}, nil
}

// OpenPage checks and opens a page a manifest names, and returns its
// entries: sealed hash, authentication, ID, count and first position.
func (k Keys) OpenPage(ref PageRef, sealed []byte) ([]Entry, error) {
	if err := ref.Check(sealed); err != nil {
		return nil, err
	}
	plaintext, err := k.Open(ClassPage, ref.ID, sealed)
	if err != nil {
		return nil, err
	}
	if !sameID(k.PageID(plaintext), ref.ID) {
		return nil, corrupt("a page whose plaintext is not its ID's")
	}
	entries, err := DecodePage(plaintext)
	if err != nil {
		return nil, err
	}
	if uint64(len(entries)) != uint64(ref.Entries) || PositionOf(entries[0]) != ref.First {
		return nil, corrupt("a page that is not the one named")
	}
	return entries, nil
}

// sealChunkList encodes and seals a chunk list, and returns its sealed
// bytes and its Ref.
func (k Keys) sealChunkList(refs []Ref, entropy io.Reader) ([]byte, Ref, error) {
	plaintext, err := EncodeChunkList(refs)
	if err != nil {
		return nil, Ref{}, err
	}
	id := k.ListID(plaintext)
	sealed, err := k.Seal(ClassList, id, plaintext, entropy)
	if err != nil {
		return nil, Ref{}, err
	}
	return sealed, RefOf(id, len(plaintext), sealed), nil
}

// OpenChunkList checks and opens a chunk list a Ref names.
func (k Keys) OpenChunkList(ref Ref, sealed []byte) ([]Ref, error) {
	if err := ref.Check(sealed); err != nil {
		return nil, err
	}
	plaintext, err := k.Open(ClassList, ref.ID, sealed)
	if err != nil {
		return nil, err
	}
	if !sameID(k.ListID(plaintext), ref.ID) {
		return nil, corrupt("a chunk list whose plaintext is not its ID's")
	}
	return DecodeChunkList(plaintext)
}

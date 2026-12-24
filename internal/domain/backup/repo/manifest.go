package repo

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

// The bounds of manifests.
const (
	// MaxManifestPages and MaxManifestConfigs bound what one manifest
	// names; MaxManifestBuckets the buckets of its scope.
	MaxManifestPages   = 1 << 20
	MaxManifestConfigs = 1 << 20
	MaxManifestBuckets = backup.MaxPlanBuckets
)

// manifestMagic begins a manifest's plaintext.
const manifestMagic = "CFSM"

// ManifestStats are a backup's counts, as its manifest records them.
type ManifestStats struct {
	Buckets, Versions, DeleteMarkers, Skipped uint64
	Bytes, Chunks, Pages, Configs             uint64
}

// Manifest seals one backup: what it is of, where its catalogue or its
// documents are, and the hash of the manifest before it in the repository,
// which makes the backups of a repository a chain. Its plaintext ends in an
// HMAC under the repository's MAC key; it is sealed as ClassManifest under
// the name of its run.
type Manifest struct {
	// RepoID and Purpose are those of the repository.
	RepoID  string
	Purpose backup.Purpose
	// RunID names the backup; Sequence counts the backups of the
	// repository from 1, and Previous is the hash of the manifest of
	// sequence one less (zero for the first).
	RunID    string
	Sequence uint64
	Previous ID
	// Cut and CutTime are the applied index and leader time the backup is
	// of; CreatedAt when the manifest was written.
	Cut                uint64
	CutTime, CreatedAt time.Time
	// Plan names the plan, Buckets its scope (none is all).
	Plan    string
	Buckets []string
	// Pages are the catalogue of a data backup, in order; Configs the
	// documents of a configuration backup, by section and name.
	Pages   []PageRef
	Configs []ConfigRef
	// Stats are its counts.
	Stats ManifestStats
	// AuditSequence and AuditHead are the audit trail's newest record and
	// hash at the cut, of a configuration backup: the trail itself is not
	// copied (question 149c), but a restore can tell how far it reached.
	AuditSequence uint64
	AuditHead     ID
}

// Validate checks a manifest against the format's bounds.
func (m Manifest) Validate() error {
	switch {
	case !backup.ValidRepoID(m.RepoID):
		return invalid("a manifest names its repository")
	case !m.Purpose.Valid():
		return invalid("a manifest is of data or of config")
	case !backup.ValidID(m.RunID):
		return invalid("a manifest names its run")
	case m.Sequence == 0:
		return invalid("a manifest's sequence begins at 1")
	case (m.Sequence == 1) != m.Previous.IsZero():
		return invalid("only the first manifest has no previous hash")
	case !validTime(m.CutTime) || !validTime(m.CreatedAt) || m.CutTime.IsZero():
		return invalid("a manifest's times")
	case !backup.ValidName(m.Plan):
		return invalid("a manifest names its plan")
	case len(m.Buckets) > MaxManifestBuckets || len(m.Pages) > MaxManifestPages || len(m.Configs) > MaxManifestConfigs:
		return invalid("a manifest names too much")
	}
	for i, b := range m.Buckets {
		if !backup.ValidBucketName(b) || (i > 0 && b <= m.Buckets[i-1]) {
			return invalid("a manifest's buckets are valid names, sorted, each once")
		}
	}
	if m.Purpose == backup.PurposeData {
		if len(m.Configs) > 0 || m.AuditSequence != 0 || !m.AuditHead.IsZero() {
			return invalid("a data manifest names no document")
		}
		for i, p := range m.Pages {
			if p.Entries == 0 || p.Entries > PageMaxEntries || p.Size > MaxPageBytes ||
				!backup.ValidBucketName(p.First.Bucket) || len(p.First.Key) > MaxKeyBytes ||
				(p.First.Kind != EntryBucket && p.First.Kind != EntryVersion) ||
				(i > 0 && m.Pages[i-1].First.Compare(p.First) > 0) {
				return invalid("a manifest's pages are in order and within bounds")
			}
		}
		return nil
	}
	if len(m.Pages) > 0 || len(m.Buckets) > 0 {
		return invalid("a configuration manifest names no page and no bucket")
	}
	for i, c := range m.Configs {
		d := ConfigDocument{Section: c.Section, Name: c.Name, Schema: 1}
		if d.Validate() != nil || c.Size > MaxPageBytes {
			return invalid("a manifest's documents are within bounds")
		}
		if i > 0 {
			prev := m.Configs[i-1]
			if c := strings.Compare(string(prev.Section)+"\x00"+prev.Name, string(c.Section)+"\x00"+c.Name); c >= 0 {
				return invalid("a manifest's documents are sorted, each once")
			}
		}
	}
	return nil
}

// EncodeManifest returns a manifest's plaintext: its canonical encoding,
// then HMAC-SHA256 of it under the repository's MAC key.
func (k Keys) EncodeManifest(m Manifest) ([]byte, error) {
	if err := k.usable(); err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if m.RepoID != k.RepoID() {
		return nil, invalid("a manifest of another repository")
	}
	b := append([]byte(nil), manifestMagic...)
	b = append(b, FormatVersion)
	b = appendString(b, string(m.Purpose))
	b = appendString(b, m.RunID)
	b = appendUvarint(b, m.Sequence)
	b = append(b, m.Previous[:]...)
	b = appendUvarint(b, m.Cut)
	b = appendTime(b, m.CutTime)
	b = appendTime(b, m.CreatedAt)
	b = appendString(b, m.Plan)
	b = appendUvarint(b, uint64(len(m.Buckets)))
	for _, bucket := range m.Buckets {
		b = appendString(b, bucket)
	}
	b = appendUvarint(b, uint64(len(m.Pages)))
	for _, p := range m.Pages {
		b = appendRef(b, p.Ref)
		b = appendUvarint(b, uint64(p.Entries))
		b = appendString(b, p.First.Bucket)
		b = append(b, byte(p.First.Kind))
		b = appendString(b, p.First.Key)
	}
	b = appendUvarint(b, uint64(len(m.Configs)))
	for _, c := range m.Configs {
		b = appendRef(b, c.Ref)
		b = appendString(b, string(c.Section))
		b = appendString(b, c.Name)
	}
	for _, v := range []uint64{
		m.Stats.Buckets, m.Stats.Versions, m.Stats.DeleteMarkers, m.Stats.Skipped,
		m.Stats.Bytes, m.Stats.Chunks, m.Stats.Pages, m.Stats.Configs,
	} {
		b = appendUvarint(b, v)
	}
	b = appendUvarint(b, m.AuditSequence)
	b = append(b, m.AuditHead[:]...)
	if len(b)+len(ID{}) > MaxManifestBytes {
		return nil, invalid("a manifest is at most 64 MiB")
	}
	sum := mac(k.mac[:], []byte("manifest"), b)
	return append(b, sum[:]...), nil
}

// DecodeManifest checks a manifest's HMAC, then reads it. A manifest whose
// HMAC does not match - of another repository, or changed - is ErrCorrupt
// and is not read at all.
func (k Keys) DecodeManifest(plaintext []byte) (Manifest, error) {
	if err := k.usable(); err != nil {
		return Manifest{}, err
	}
	if len(plaintext) < len(manifestMagic)+1+len(ID{}) || len(plaintext) > MaxManifestBytes {
		return Manifest{}, corrupt("a manifest of the wrong length")
	}
	body, sum := plaintext[:len(plaintext)-len(ID{})], plaintext[len(plaintext)-len(ID{}):]
	want := mac(k.mac[:], []byte("manifest"), body)
	if !hmac.Equal(want[:], sum) {
		return Manifest{}, corrupt("a manifest whose HMAC does not match")
	}
	r := &reader{b: body}
	if string(r.take(uint64(len(manifestMagic)))) != manifestMagic {
		return Manifest{}, corrupt("not a manifest")
	}
	if v := r.byte(); r.err == nil && v != FormatVersion {
		return Manifest{}, fmt.Errorf("%w: manifest of format %d", ErrFormat, v)
	}
	m := Manifest{RepoID: k.RepoID()}
	m.Purpose = backup.Purpose(r.string(16))
	m.RunID = r.string(2 * backup.IDBytes)
	m.Sequence = r.uvarint(1<<63 - 1)
	m.Previous = r.id()
	m.Cut = r.uvarint(1<<64 - 1)
	m.CutTime = r.time()
	m.CreatedAt = r.time()
	m.Plan = r.string(backup.MaxNameBytes)
	if n := r.uvarint(MaxManifestBuckets); n > 0 {
		m.Buckets = make([]string, 0, n)
		for range n {
			m.Buckets = append(m.Buckets, r.string(63))
		}
	}
	if n := r.uvarint(MaxManifestPages); n > 0 && r.err == nil {
		m.Pages = make([]PageRef, 0, min(n, uint64(len(r.b)/refSize)+1))
		for range n {
			p := PageRef{Ref: r.ref()}
			p.Entries = sat32(r.uvarint(PageMaxEntries))
			p.First.Bucket = r.string(63)
			p.First.Kind = EntryKind(r.byte())
			p.First.Key = r.string(MaxKeyBytes)
			if r.err != nil {
				return Manifest{}, r.err
			}
			m.Pages = append(m.Pages, p)
		}
	}
	if n := r.uvarint(MaxManifestConfigs); n > 0 && r.err == nil {
		m.Configs = make([]ConfigRef, 0, min(n, uint64(len(r.b)/refSize)+1))
		for range n {
			c := ConfigRef{Ref: r.ref()}
			c.Section = backup.ConfigSection(r.string(16))
			c.Name = r.string(MaxConfigNameBytes)
			if r.err != nil {
				return Manifest{}, r.err
			}
			m.Configs = append(m.Configs, c)
		}
	}
	for _, v := range []*uint64{
		&m.Stats.Buckets, &m.Stats.Versions, &m.Stats.DeleteMarkers, &m.Stats.Skipped,
		&m.Stats.Bytes, &m.Stats.Chunks, &m.Stats.Pages, &m.Stats.Configs,
	} {
		*v = r.uvarint(1<<64 - 1)
	}
	m.AuditSequence = r.uvarint(1<<64 - 1)
	m.AuditHead = r.id()
	if err := r.end(); err != nil {
		return Manifest{}, err
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, corrupt("a manifest out of bounds")
	}
	return m, nil
}

// ManifestObjectID is the object ID a manifest is sealed under: SHA-256 of
// the format's label and its run's ID, so that a manifest cannot be put in
// another run's place.
func ManifestObjectID(runID string) ID {
	return sha256.Sum256([]byte(label + " manifest " + runID))
}

// ManifestHash is the hash of a sealed manifest: what the next manifest
// names as its previous, and what the deployment records through Raft.
func ManifestHash(sealed []byte) ID {
	return sha256.Sum256(sealed)
}

// SealManifest encodes and seals a manifest, and returns its sealed bytes
// and its hash.
func (k Keys) SealManifest(m Manifest, entropy io.Reader) ([]byte, ID, error) {
	plaintext, err := k.EncodeManifest(m)
	if err != nil {
		return nil, ID{}, err
	}
	sealed, err := k.Seal(ClassManifest, ManifestObjectID(m.RunID), plaintext, entropy)
	if err != nil {
		return nil, ID{}, err
	}
	return sealed, ManifestHash(sealed), nil
}

// OpenManifest opens the sealed manifest of a run, checks its HMAC and that
// it is that run's, and returns it with its hash.
func (k Keys) OpenManifest(runID string, sealed []byte) (Manifest, ID, error) {
	plaintext, err := k.Open(ClassManifest, ManifestObjectID(runID), sealed)
	if err != nil {
		return Manifest{}, ID{}, err
	}
	m, err := k.DecodeManifest(plaintext)
	if err != nil {
		return Manifest{}, ID{}, err
	}
	if m.RunID != runID {
		return Manifest{}, ID{}, corrupt("a manifest of another run")
	}
	return m, ManifestHash(sealed), nil
}

// Link is a manifest of a chain and the hash of its sealed bytes.
type Link struct {
	Manifest Manifest
	Hash     ID
}

// Gap is a run of sequences missing from a chain: those after After and
// before Before. Retention removes manifests, so a gap is not in itself an
// attack; the deployment tells pruned from lost by its own records.
type Gap struct {
	After, Before uint64
}

// ChainReport is what VerifyChain found.
type ChainReport struct {
	// Newest and NewestHash are the newest manifest's sequence and hash.
	Newest     uint64
	NewestHash ID
	// Gaps are the runs of sequences missing.
	Gaps []Gap
}

// VerifyChain checks the manifests of a repository, given in order of
// sequence: one repository and purpose; sequences strictly increasing;
// cuts strictly increasing and their times never going back; each manifest
// that follows its predecessor without a gap names that predecessor's hash.
// When recorded is not zero - the hash the deployment committed through Raft
// for the newest backup - the newest manifest must be it (ErrRolledBack).
// Without it, as in disaster recovery, a destination that drops its newest
// manifests is not detected (ADR-0058, residual risk).
func VerifyChain(links []Link, recorded ID) (ChainReport, error) {
	if len(links) == 0 {
		if !recorded.IsZero() {
			return ChainReport{}, fmt.Errorf("%w: no manifest at all", ErrRolledBack)
		}
		return ChainReport{}, nil
	}
	var report ChainReport
	first := links[0].Manifest
	if first.Sequence > 1 {
		report.Gaps = append(report.Gaps, Gap{After: 0, Before: first.Sequence})
	}
	for i, l := range links {
		m := l.Manifest
		if err := m.Validate(); err != nil {
			return ChainReport{}, corrupt("a manifest of the chain out of bounds")
		}
		if m.RepoID != first.RepoID || m.Purpose != first.Purpose {
			return ChainReport{}, corrupt("a manifest of another repository in the chain")
		}
		if i == 0 {
			continue
		}
		prev := links[i-1]
		switch {
		case m.Sequence <= prev.Manifest.Sequence:
			return ChainReport{}, corrupt("manifests out of sequence")
		case m.Cut <= prev.Manifest.Cut || m.CutTime.Before(prev.Manifest.CutTime):
			return ChainReport{}, corrupt("a manifest's cut before its predecessor's")
		case m.Sequence == prev.Manifest.Sequence+1 && !sameID(m.Previous, prev.Hash):
			return ChainReport{}, corrupt("a manifest that does not name its predecessor")
		case m.Sequence > prev.Manifest.Sequence+1:
			report.Gaps = append(report.Gaps, Gap{After: prev.Manifest.Sequence, Before: m.Sequence})
		}
	}
	last := links[len(links)-1]
	report.Newest, report.NewestHash = last.Manifest.Sequence, last.Hash
	if !recorded.IsZero() && !sameID(recorded, last.Hash) {
		return report, ErrRolledBack
	}
	return report, nil
}

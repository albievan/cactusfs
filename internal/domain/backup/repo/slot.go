package repo

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

// SlotKind is how a key slot's key is had.
type SlotKind string

// The kinds of key slot.
const (
	// SlotDeployment is sealed under a data key of the deployment's KMS
	// (ports.KMS.GenerateDataKey with DeploymentAAD): the deployment opens
	// its repositories without the operator.
	SlotDeployment SlotKind = "deployment"
	// SlotRecovery is sealed under a key derived from a recovery key shown
	// once to the operator: a fresh deployment, or one that lost its KMS
	// key, connects with it.
	SlotRecovery SlotKind = "recovery"
)

// The bounds of a repository's header.
const (
	// MaxHeaderBytes bounds repo.json.
	MaxHeaderBytes = 64 << 10
	// MaxSlots bounds the slots of a repository.
	MaxSlots = 8
	// maxSlotField bounds each byte field of a slot.
	maxSlotField = 4 << 10
	// gcmNonceSize is the nonce size of a slot's AES-256-GCM.
	gcmNonceSize = 12
)

// DeploymentAAD is the associated data a deployment slot's data key is
// generated and unwrapped with: the wrapped key cannot be used for another
// repository.
func DeploymentAAD(repoID string) []byte {
	return []byte("cactusfs-backup-repo:" + repoID)
}

// Slot is the master key sealed under one key: AES-256-GCM with a random
// nonce, the associated data naming the format, the slot's kind and the
// repository. Each slot key seals one master key only.
type Slot struct {
	Kind SlotKind `json:"kind"`
	// KMSKeyID and WrappedKey are the KMS key and the data key wrapped by
	// it, of a deployment slot.
	KMSKeyID   string `json:"kms_key_id,omitempty"`
	WrappedKey []byte `json:"wrapped_key,omitempty"`
	// Salt is the HKDF salt of a recovery slot.
	Salt []byte `json:"salt,omitempty"`
	// Nonce and Ciphertext are the sealed master key.
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

// Fingerprint names a slot as it was written: the SHA-256, in hex, of its
// kind, KMS key, wrapped key, salt, nonce and sealed key, each prefixed by
// its length. Every deployment slot is sealed under a new data key and
// nonce, so a slot written again - by another deployment that connected
// with the recovery key - has another fingerprint: a deployment keeps the
// fingerprint of the slot it wrote, and holds the repository while the
// header's deployment slot still has it (ADR-0058 item 9).
func (s Slot) Fingerprint() string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(s.Kind), []byte(s.KMSKeyID), s.WrappedKey, s.Salt, s.Nonce, s.Ciphertext} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func slotAAD(kind SlotKind, repoID string) []byte {
	return []byte(label + " slot " + string(kind) + " " + repoID)
}

func sealSlot(s Slot, key, master []byte, repoID string, entropy io.Reader) (Slot, error) {
	if len(master) != MasterKeySize {
		return Slot{}, invalid("a master key is 32 bytes")
	}
	if _, err := parseRepoID(repoID); err != nil {
		return Slot{}, err
	}
	aead, err := slotAEAD(key)
	if err != nil {
		return Slot{}, err
	}
	s.Nonce = make([]byte, gcmNonceSize)
	if _, err := io.ReadFull(entropy, s.Nonce); err != nil {
		return Slot{}, fmt.Errorf("repo: slot nonce: %w", err)
	}
	s.Ciphertext = aead.Seal(nil, s.Nonce, master, slotAAD(s.Kind, repoID))
	return s, nil
}

func slotAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != keySize {
		return nil, invalid("a slot's key is 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("repo: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("repo: %w", err)
	}
	return aead, nil
}

// NewDeploymentSlot seals the master key under a data key of the KMS: its
// plaintext, which is not kept, and its wrapped form and the KMS key's ID,
// which are.
func NewDeploymentSlot(kmsKeyID string, dataKey, wrapped, master []byte, repoID string, entropy io.Reader) (Slot, error) {
	if kmsKeyID == "" || len(kmsKeyID) > maxSlotField || len(wrapped) == 0 || len(wrapped) > maxSlotField {
		return Slot{}, invalid("a deployment slot names its KMS key and wrapped key")
	}
	s := Slot{Kind: SlotDeployment, KMSKeyID: kmsKeyID, WrappedKey: append([]byte(nil), wrapped...)}
	return sealSlot(s, dataKey, master, repoID, entropy)
}

// NewRecoverySlot seals the master key under a key derived from a recovery
// key: HKDF-SHA256 with a random salt and the repository in the info.
func NewRecoverySlot(recoveryKey, master []byte, repoID string, entropy io.Reader) (Slot, error) {
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(entropy, salt); err != nil {
		return Slot{}, fmt.Errorf("repo.NewRecoverySlot: %w", err)
	}
	key, err := recoverySlotKey(recoveryKey, salt, repoID)
	if err != nil {
		return Slot{}, err
	}
	return sealSlot(Slot{Kind: SlotRecovery, Salt: salt}, key, master, repoID, entropy)
}

func recoverySlotKey(recoveryKey, salt []byte, repoID string) ([]byte, error) {
	if len(recoveryKey) != RecoveryKeySize {
		return nil, invalid("a recovery key is 32 bytes")
	}
	key, err := hkdf.Key(sha256.New, recoveryKey, salt, label+" recovery "+repoID, keySize)
	if err != nil {
		return nil, fmt.Errorf("repo: %w", err)
	}
	return key, nil
}

// OpenDeployment opens a deployment slot with its data key, as the KMS
// unwrapped it. A key that does not open it is ErrWrongKey.
func (s Slot) OpenDeployment(dataKey []byte, repoID string) ([]byte, error) {
	if s.Kind != SlotDeployment {
		return nil, invalid("not a deployment slot")
	}
	return s.open(dataKey, repoID)
}

// OpenRecovery opens a recovery slot with the recovery key. A key that does
// not open it is ErrWrongKey.
func (s Slot) OpenRecovery(recoveryKey []byte, repoID string) ([]byte, error) {
	if s.Kind != SlotRecovery {
		return nil, invalid("not a recovery slot")
	}
	key, err := recoverySlotKey(recoveryKey, s.Salt, repoID)
	if err != nil {
		return nil, err
	}
	return s.open(key, repoID)
}

func (s Slot) open(key []byte, repoID string) ([]byte, error) {
	aead, err := slotAEAD(key)
	if err != nil {
		return nil, err
	}
	if len(s.Nonce) != gcmNonceSize {
		return nil, corrupt("a slot's nonce")
	}
	master, err := aead.Open(nil, s.Nonce, s.Ciphertext, slotAAD(s.Kind, repoID))
	if err != nil || len(master) != MasterKeySize {
		return nil, ErrWrongKey
	}
	return master, nil
}

func (s Slot) validate() error {
	switch s.Kind {
	case SlotDeployment:
		if s.KMSKeyID == "" || len(s.WrappedKey) == 0 || len(s.Salt) != 0 {
			return corrupt("a deployment slot")
		}
	case SlotRecovery:
		if s.KMSKeyID != "" || len(s.WrappedKey) != 0 || len(s.Salt) != saltSize {
			return corrupt("a recovery slot")
		}
	default:
		return corrupt("a slot of no known kind")
	}
	if len(s.KMSKeyID) > maxSlotField || len(s.WrappedKey) > maxSlotField || len(s.Nonce) != gcmNonceSize ||
		len(s.Ciphertext) != MasterKeySize+16 {
		return corrupt("a slot's fields")
	}
	return nil
}

// Header is a repository's repo.json: its format, ID, purpose and
// parameters, an HMAC of them under the MAC key, and its key slots. The
// HMAC is checked once a slot is open (Verify); the slots are authenticated
// by their own encryption.
type Header struct {
	Format      int            `json:"format"`
	RepoID      string         `json:"repo_id"`
	Purpose     backup.Purpose `json:"purpose"`
	CreatedAt   time.Time      `json:"created_at"`
	ChunkSize   int            `json:"chunk_size"`
	SegmentSize int            `json:"segment_size"`
	MAC         string         `json:"mac"`
	Slots       []Slot         `json:"slots"`
}

func (k Keys) headerMAC(h Header) string {
	b := appendString(nil, h.RepoID)
	b = appendString(b, string(h.Purpose))
	b = appendTime(b, h.CreatedAt)
	b = appendUvarint(b, uint64(FormatVersion))
	b = appendUvarint(b, ChunkSize)
	b = appendUvarint(b, SegmentSize)
	sum := mac(k.mac[:], []byte("header"), b)
	return hex.EncodeToString(sum[:])
}

// NewHeader returns the header of a new repository of the keys, with its
// slots.
func (k Keys) NewHeader(purpose backup.Purpose, createdAt time.Time, slots ...Slot) (Header, error) {
	if err := k.usable(); err != nil {
		return Header{}, err
	}
	h := Header{
		Format: FormatVersion, RepoID: k.RepoID(), Purpose: purpose, CreatedAt: createdAt.UTC().Truncate(time.Second),
		ChunkSize: ChunkSize, SegmentSize: SegmentSize, Slots: slots,
	}
	h.MAC = k.headerMAC(h)
	if err := h.validate(); err != nil {
		return Header{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return h, nil
}

// Verify checks a header's HMAC with the keys its slot opened.
func (k Keys) Verify(h Header) error {
	if err := k.usable(); err != nil {
		return err
	}
	want := k.headerMAC(h)
	if h.RepoID != k.RepoID() || !hmac.Equal([]byte(want), []byte(h.MAC)) {
		return corrupt("a repository header whose HMAC does not match")
	}
	return nil
}

// Slot returns the header's slot of a kind.
func (h Header) Slot(kind SlotKind) (Slot, bool) {
	for _, s := range h.Slots {
		if s.Kind == kind {
			return s, true
		}
	}
	return Slot{}, false
}

// WithSlot returns the header with a slot added, or replacing the slot of
// its kind: a deployment that connects with the recovery key seals the
// master key under its own KMS.
func (h Header) WithSlot(s Slot) Header {
	slots := make([]Slot, 0, len(h.Slots)+1)
	for _, old := range h.Slots {
		if old.Kind != s.Kind {
			slots = append(slots, old)
		}
	}
	h.Slots = append(slots, s)
	return h
}

func (h Header) validate() error {
	switch {
	case h.Format != FormatVersion:
		return fmt.Errorf("%w: repository of format %d", ErrFormat, h.Format)
	case !backup.ValidRepoID(h.RepoID) || !h.Purpose.Valid() || h.CreatedAt.IsZero() || !validTime(h.CreatedAt):
		return corrupt("a repository header's fields")
	case h.ChunkSize != ChunkSize || h.SegmentSize != SegmentSize:
		return corrupt("a repository's parameters are not format 1's")
	case len(h.MAC) != 2*len(ID{}):
		return corrupt("a repository header's HMAC")
	case len(h.Slots) == 0 || len(h.Slots) > MaxSlots:
		return corrupt("a repository has 1 to 8 slots")
	}
	kinds := map[SlotKind]bool{}
	for _, s := range h.Slots {
		if err := s.validate(); err != nil {
			return err
		}
		if kinds[s.Kind] {
			return corrupt("two slots of one kind")
		}
		kinds[s.Kind] = true
	}
	return nil
}

// EncodeHeader returns repo.json.
func EncodeHeader(h Header) ([]byte, error) {
	if err := h.validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	b, err := json.Marshal(h)
	if err != nil {
		return nil, fmt.Errorf("repo.EncodeHeader: %w", err)
	}
	return b, nil
}

// DecodeHeader reads repo.json strictly: no unknown field, nothing after
// it, a format this release reads, parameters of format 1, slots of their
// shape. A header of another format is ErrFormat; anything else wrong is
// ErrCorrupt.
func DecodeHeader(b []byte) (Header, error) {
	if len(b) > MaxHeaderBytes {
		return Header{}, corrupt("a repository header larger than 64 KiB")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var h Header
	if err := dec.Decode(&h); err != nil {
		return Header{}, corrupt("a repository header that is not its JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Header{}, corrupt("bytes after a repository header")
	}
	if err := h.validate(); err != nil {
		return Header{}, err
	}
	return h, nil
}

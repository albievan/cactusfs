package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// The use cases of backups share how a repository at a destination is made,
// connected to and opened with its keys (ADR-0058 items 4 and 5), and how
// what fails there is told as a class (item 14).

// openedRepo is a repository at a destination, opened with its keys.
type openedRepo struct {
	dest   backup.Destination
	store  ports.BackupRepository
	keys   repo.Keys
	header repo.Header
}

// held checks that this deployment still holds the repository: that the
// header's deployment slot is the one it wrote when it created or
// connected it (backup.Destination.Slot), read from the place now. One
// deployment writes to a repository at a time - backs up into it and
// sweeps it - for the fence of a sweep lives in each deployment's own
// metadata: another deployment's sweep would remove what a run of this
// one has uploaded and no manifest names yet. A deployment that lost the
// slot only restores (backup.ErrNotWriter) until it connects again with
// the recovery key, which takes the slot back (ADR-0058 items 5, 9).
func (o *openedRepo) held(ctx context.Context) error {
	h, err := readHeader(ctx, o.store)
	if err != nil {
		return err
	}
	slot, ok := h.Slot(repo.SlotDeployment)
	if !ok || o.dest.Slot == "" || slot.Fingerprint() != o.dest.Slot {
		return fmt.Errorf("destination %s: %w", o.dest.Name, backup.ErrNotWriter)
	}
	return nil
}

// lockedEntropy is a random source shared by goroutines.
type lockedEntropy struct {
	mu sync.Mutex
	r  io.Reader
}

// Read implements io.Reader.
func (l *lockedEntropy) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.r.Read(p)
}

// readRepoObject reads an object of a repository whole, refusing one larger
// than limit bytes.
func readRepoObject(ctx context.Context, store ports.BackupRepository, name string, limit int64) ([]byte, error) {
	body, size, err := store.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	if size < 0 || size > limit {
		return nil, fmt.Errorf("%w: an object larger than its kind may be", repo.ErrCorrupt)
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("%w: an object of another size than said", repo.ErrCorrupt)
	}
	return data, nil
}

// readHeader reads and decodes a repository's header; one that is not
// there wraps domain.ErrEntityNotFound.
func readHeader(ctx context.Context, store ports.BackupRepository) (repo.Header, error) {
	data, err := readRepoObject(ctx, store, repo.HeaderName, repo.MaxHeaderBytes)
	if err != nil {
		return repo.Header{}, err
	}
	return repo.DecodeHeader(data)
}

// openBackupRepository opens the repository a destination is connected to:
// its header read, its deployment slot opened with the data key the KMS
// unwraps, its keys derived and the header's MAC checked. A header of
// another repository or purpose than the destination's is refused as
// corrupt: the place no longer holds what was connected.
func openBackupRepository(ctx context.Context, repos ports.BackupRepositories, kms ports.KMS, d backup.Destination) (*openedRepo, error) {
	if d.RepoID == "" {
		return nil, fmt.Errorf("%w: destination %s has no repository", domain.ErrInvalidBucketState, d.Name)
	}
	store, err := repos.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	h, err := readHeader(ctx, store)
	if err != nil {
		return nil, err
	}
	if h.RepoID != d.RepoID || h.Purpose != d.Purpose {
		return nil, fmt.Errorf("%w: the place holds another repository than the one connected", repo.ErrCorrupt)
	}
	slot, ok := h.Slot(repo.SlotDeployment)
	if !ok {
		return nil, fmt.Errorf("%w: the repository has no slot of this deployment: connect it with the recovery key", repo.ErrWrongKey)
	}
	if slot.KMSKeyID != kms.KeyID() {
		return nil, fmt.Errorf("%w: the repository's slot is of another key of the key service", repo.ErrWrongKey)
	}
	dataKey, err := kms.UnwrapDataKey(ctx, slot.WrappedKey, repo.DeploymentAAD(h.RepoID))
	if err != nil {
		return nil, err
	}
	defer clear(dataKey)
	master, err := slot.OpenDeployment(dataKey, h.RepoID)
	if err != nil {
		return nil, err
	}
	defer clear(master)
	keys, err := repo.DeriveKeys(master, h.RepoID)
	if err != nil {
		return nil, err
	}
	if err := keys.Verify(h); err != nil {
		return nil, err
	}
	return &openedRepo{dest: d, store: store, keys: keys, header: h}, nil
}

// deploymentSlot seals a master key under a new data key of the KMS.
func deploymentSlot(ctx context.Context, kms ports.KMS, entropy io.Reader, master []byte, repoID string) (repo.Slot, error) {
	key, err := kms.GenerateDataKey(ctx, repo.DeploymentAAD(repoID))
	if err != nil {
		return repo.Slot{}, err
	}
	defer clear(key.Plaintext)
	return repo.NewDeploymentSlot(kms.KeyID(), key.Plaintext, key.Wrapped, master, repoID, entropy)
}

// newRepository makes a repository at a destination's place: a random ID
// and master key, a deployment slot and a recovery slot, and its header
// written once. It returns the repository's ID, its recovery key as the
// operator is shown it, once, and the fingerprint of the deployment slot. A place that holds a header already wraps
// domain.ErrEntityExists: it is connected to with its recovery key.
func newRepository(ctx context.Context, store ports.BackupRepository, kms ports.KMS, entropy io.Reader, purpose backup.Purpose, now time.Time) (repoID, recoveryText, slot string, err error) {
	if _, err := store.Stat(ctx, repo.HeaderName); err == nil {
		return "", "", "", fmt.Errorf("%w: the place holds a repository: connect to it with its recovery key", domain.ErrEntityExists)
	} else if !errors.Is(err, domain.ErrEntityNotFound) {
		return "", "", "", err
	}
	repoID, err = repo.NewRepoID(entropy)
	if err != nil {
		return "", "", "", err
	}
	master, err := repo.NewMasterKey(entropy)
	if err != nil {
		return "", "", "", err
	}
	defer clear(master)
	recovery, err := repo.NewRecoveryKey(entropy)
	if err != nil {
		return "", "", "", err
	}
	defer clear(recovery)
	deployment, err := deploymentSlot(ctx, kms, entropy, master, repoID)
	if err != nil {
		return "", "", "", err
	}
	recoverySlot, err := repo.NewRecoverySlot(recovery, master, repoID, entropy)
	if err != nil {
		return "", "", "", err
	}
	keys, err := repo.DeriveKeys(master, repoID)
	if err != nil {
		return "", "", "", err
	}
	h, err := keys.NewHeader(purpose, now, deployment, recoverySlot)
	if err != nil {
		return "", "", "", err
	}
	data, err := repo.EncodeHeader(h)
	if err != nil {
		return "", "", "", err
	}
	text, err := repo.FormatRecoveryKey(recovery)
	if err != nil {
		return "", "", "", err
	}
	created, err := store.Put(ctx, repo.HeaderName, bytes.NewReader(data), int64(len(data)))
	switch {
	case err != nil:
		return "", "", "", err
	case !created:
		// Another writer made one between the look and the write.
		return "", "", "", fmt.Errorf("%w: the place holds a repository: connect to it with its recovery key", domain.ErrEntityExists)
	}
	return repoID, text, deployment.Fingerprint(), nil
}

// connectRepository opens the recovery slot of the repository at a place
// with a recovery key, checks the header and its purpose, and adds - or
// replaces - the deployment slot of this deployment's KMS, so that the
// deployment opens it from then on (ADR-0058 item 5). A key that does not
// open the slot wraps domain.ErrInvalidArgument and says nothing more; a
// place without a repository wraps domain.ErrEntityNotFound. It returns
// the repository's ID and the fingerprint of the deployment slot written.
func connectRepository(ctx context.Context, store ports.BackupRepository, kms ports.KMS, entropy io.Reader, purpose backup.Purpose, recoveryText string) (repoID, fingerprint string, err error) {
	h, _, master, err := openWithRecovery(ctx, store, recoveryText)
	if err != nil {
		return "", "", err
	}
	defer clear(master)
	if h.Purpose != purpose {
		return "", "", fmt.Errorf("%w: the repository holds %s, the destination %s", domain.ErrInvalidArgument, h.Purpose, purpose)
	}
	deployment, err := deploymentSlot(ctx, kms, entropy, master, h.RepoID)
	if err != nil {
		return "", "", err
	}
	data, err := repo.EncodeHeader(h.WithSlot(deployment))
	if err != nil {
		return "", "", err
	}
	if err := store.ReplaceHeader(ctx, data); err != nil {
		return "", "", err
	}
	return h.RepoID, deployment.Fingerprint(), nil
}

// openWithRecovery opens the recovery slot of the repository at a place with
// a recovery key and checks the header's MAC: it returns the header, the
// repository's keys and its master key, which the caller clears. A key
// that does not open the slot wraps domain.ErrInvalidArgument and says
// nothing more; a place without a repository wraps
// domain.ErrEntityNotFound.
func openWithRecovery(ctx context.Context, store ports.BackupRepository, recoveryText string) (repo.Header, repo.Keys, []byte, error) {
	refused := fmt.Errorf("%w: the recovery key does not open the repository", domain.ErrInvalidArgument)
	recovery, err := repo.ParseRecoveryKey(recoveryText)
	if err != nil {
		return repo.Header{}, repo.Keys{}, nil, refused
	}
	defer clear(recovery)
	h, err := readHeader(ctx, store)
	if err != nil {
		return repo.Header{}, repo.Keys{}, nil, err
	}
	slot, ok := h.Slot(repo.SlotRecovery)
	if !ok {
		return repo.Header{}, repo.Keys{}, nil, refused
	}
	master, err := slot.OpenRecovery(recovery, h.RepoID)
	if err != nil {
		return repo.Header{}, repo.Keys{}, nil, refused
	}
	keys, err := repo.DeriveKeys(master, h.RepoID)
	if err == nil {
		err = keys.Verify(h)
	}
	if err != nil {
		clear(master)
		return repo.Header{}, repo.Keys{}, nil, err
	}
	return h, keys, master, nil
}

// putContent seals a content-addressed object (repo.Keys.SealContent,
// which computes its ID) and writes it unless it is there; equal plaintexts
// seal to equal bytes, so the Ref is right either way. It reports whether
// it wrote. An object found there must have the sealed size of the Ref, or
// the write fails corrupt: something else is under the name. A write whose
// retention did not take is written again once, which completes it.
func (o *openedRepo) putContent(ctx context.Context, class repo.Class, plaintext []byte) (repo.Ref, bool, error) {
	sealed, ref, err := o.keys.SealContent(class, plaintext)
	if err != nil {
		return repo.Ref{}, false, err
	}
	name, err := repo.ObjectName(class, ref.ID)
	if err != nil {
		return repo.Ref{}, false, err
	}
	created, err := o.put(ctx, name, sealed)
	if err != nil {
		return repo.Ref{}, false, err
	}
	if !created {
		present, err := o.store.Stat(ctx, name)
		if err != nil {
			return repo.Ref{}, false, err
		}
		if present.Size != int64(ref.SealedSize) {
			return repo.Ref{}, false, fmt.Errorf("%w: an object of the repository is not of its sealed size", repo.ErrCorrupt)
		}
	}
	return ref, created, nil
}

// put writes sealed bytes under a name, once; a write that reports it wrote
// but failed after - a retention put after a stream - is asked again.
func (o *openedRepo) put(ctx context.Context, name string, sealed []byte) (bool, error) {
	created, err := o.store.Put(ctx, name, bytes.NewReader(sealed), int64(len(sealed)))
	if err != nil && created {
		if _, again := o.store.Put(ctx, name, bytes.NewReader(sealed), int64(len(sealed))); again == nil {
			return true, nil
		}
	}
	return created, err
}

// getSealed reads a sealed object a Ref names, checked by size and hash.
func (o *openedRepo) getSealed(ctx context.Context, class repo.Class, ref repo.Ref) ([]byte, error) {
	name, err := repo.ObjectName(class, ref.ID)
	if err != nil {
		return nil, err
	}
	data, err := readRepoObject(ctx, o.store, name, int64(ref.SealedSize))
	if err != nil {
		return nil, err
	}
	if err := ref.Check(data); err != nil {
		return nil, err
	}
	return data, nil
}

// backupClassOf tells what failed as a class (ADR-0058 item 14), never an
// error's text.
func backupClassOf(err error) backup.Class {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return backup.ClassCancelled
	case errors.Is(err, backup.ErrNotWriter):
		return backup.ClassRepository
	case delivery.ClassOf(err) == delivery.ClassTLS:
		return backup.ClassTLS
	case errors.Is(err, domain.ErrAccessDenied):
		return backup.ClassAuth
	case errors.Is(err, domain.ErrKeyUnavailable):
		return backup.ClassKMS
	case errors.Is(err, domain.ErrIntegrity):
		return backup.ClassCorrupt
	case errors.Is(err, domain.ErrObjectLocked):
		return backup.ClassLocked
	case errors.Is(err, domain.ErrQuotaExceeded):
		return backup.ClassQuota
	case errors.Is(err, domain.ErrUnsupportedFormat), errors.Is(err, domain.ErrEntityExists), errors.Is(err, domain.ErrLockNotConfigured):
		return backup.ClassRepository
	case errors.Is(err, domain.ErrUnavailable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, domain.ErrNotSupported):
		return backup.ClassDestinationUnreachable
	}
	return backup.ClassInternal
}

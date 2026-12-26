package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// backupDestinationsResource is what the list of backup destinations is, to
// the authorizer.
const backupDestinationsResource = "backup-destinations"

// MaxBackupSecretLength bounds the secret key of an s3 destination.
const MaxBackupSecretLength = 1024

// BackupTestTimeout bounds a test of a destination.
const BackupTestTimeout = 30 * time.Second

// BackupDestinationService holds the use cases that define where backups go
// (PLAN BQ.13, ADR-0058 items 5 and 7). Every one passes the authorizer
// first; every change carries its audit record in the entry that makes it.
//
// The secret key of an s3 destination is sealed through the KMS here, under
// additional data naming the destination (backup.SecretAAD), before the
// destination is proposed; it is in no answer, log line, audit record or
// error. A destination that is new is given a new repository at its place,
// with a deployment slot and a recovery slot; the recovery key is returned
// once, to the caller that made it, and never stored.
type BackupDestinationService struct {
	store   ports.BackupStore
	authz   ports.Authorizer
	auditor *Auditor
	kms     ports.KMS
	clock   ports.Clock
	repos   ports.BackupRepositories
	cache   ports.ChunkCache
	node    string
	entropy io.Reader
	names   nameLocks
	peers   ports.BackupReach
	// importReads is how many manifests one import reads; zero is
	// MaxImportManifests. A test lowers it.
	importReads int
}

// BackupDestinationServiceConfig lists what a BackupDestinationService
// depends on.
type BackupDestinationServiceConfig struct {
	Store   ports.BackupStore
	Authz   ports.Authorizer
	Auditor *Auditor
	KMS     ports.KMS
	Clock   ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	// Repositories opens the repository at a destination: on this node, or
	// - for a directory this node does not declare - on one that does.
	Repositories ports.BackupRepositories
	// Cache, when not nil, is told to forget a repository whose
	// destination is deleted.
	Cache ports.ChunkCache
	// Node is this node's ID, which a test reports.
	Node string
	// Peers, when not nil, test a destination this node cannot reach - a
	// directory it does not declare - on a node that can.
	Peers ports.BackupReach
}

// NewBackupDestinationService returns a BackupDestinationService.
func NewBackupDestinationService(cfg BackupDestinationServiceConfig) *BackupDestinationService {
	return &BackupDestinationService{
		store: cfg.Store, authz: cfg.Authz, auditor: cfg.Auditor, kms: cfg.KMS, clock: cfg.Clock,
		repos: cfg.Repositories, cache: cfg.Cache, node: cfg.Node, entropy: &lockedEntropy{r: cfg.Entropy}, peers: cfg.Peers,
	}
}

// ShownBackupDestination is a destination as it may be shown: without its
// secret, of which it says whether there is one.
type ShownBackupDestination struct {
	Name        string
	Kind        backup.DestinationKind
	Purpose     backup.Purpose
	Endpoint    string
	Region      string
	Bucket      string
	Prefix      string
	AccessKeyID string
	SecretSet   bool
	Lock        backup.LockMode
	LockDays    int
	// CAPEM is the certificates an s3 destination's endpoint is verified
	// against; empty is the system's roots. Certificates are public.
	CAPEM []byte
	Dir   string
	// Connected says the destination is connected to a repository.
	Connected bool
	// References counts the plans that name it.
	References           int
	CreatedAt, UpdatedAt time.Time
}

// shownDestination returns a destination as it may be shown.
func shownDestination(d backup.Destination, plans []backup.Plan) ShownBackupDestination {
	refs := 0
	for _, p := range plans {
		if p.DataDestination == d.Name || p.ConfigDestination == d.Name {
			refs++
		}
	}
	return ShownBackupDestination{
		Name: d.Name, Kind: d.Kind, Purpose: d.Purpose, Endpoint: d.Endpoint, Region: d.Region, Bucket: d.Bucket,
		Prefix: d.Prefix, AccessKeyID: d.AccessKeyID, SecretSet: len(d.Secret.Ciphertext) > 0, Lock: d.Lock,
		LockDays: d.LockDays, CAPEM: slices.Clone(d.CAPEM), Dir: d.Dir, Connected: d.RepoID != "", References: refs, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
}

// BackupDestinationInput is a destination as it is defined or changed.
type BackupDestinationInput struct {
	Name        string
	Kind        backup.DestinationKind
	Purpose     backup.Purpose
	Endpoint    string
	Region      string
	Bucket      string
	Prefix      string
	AccessKeyID string
	// SecretKey is the secret of an s3 destination. Empty keeps the one a
	// destination that exists has.
	SecretKey string
	Lock      backup.LockMode
	LockDays  int
	// CAPEM, of an s3 destination, is the certificates its endpoint's own
	// must chain to, in PEM (delivery.CheckCA); empty is the system's
	// roots. A change replaces what the destination had.
	CAPEM []byte
	Dir   string
}

// BackupDestinationPutResult is the answer to a definition or a change.
type BackupDestinationPutResult struct {
	Destination ShownBackupDestination
	// RecoveryKey is the recovery key of the repository this call made, in
	// this answer and nowhere else, ever. Empty when none was made.
	RecoveryKey string
}

// BackupDestinationTest is what a test of a destination found.
type BackupDestinationTest = ports.BackupProbe

// allow asks the authorizer and returns the audit record of the action.
func (s *BackupDestinationService) allow(ctx context.Context, p iam.Principal, action iam.Action, resource string) (audit.Record, error) {
	r := iam.Resource{Admin: resource}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: action, Resource: r}); err != nil {
		return audit.Record{}, err
	}
	return s.auditor.Record(p, action, r, audit.Succeeded, nil), nil
}

// List returns every destination in name order, as it may be shown.
func (s *BackupDestinationService) List(ctx context.Context, p iam.Principal) ([]ShownBackupDestination, error) {
	if _, err := s.allow(ctx, p, iam.ActionListBackupDestinations, backupDestinationsResource); err != nil {
		return nil, fmt.Errorf("backupdest.List: %w", err)
	}
	destinations, err := s.store.ListBackupDestinations(ctx)
	if err != nil {
		return nil, fmt.Errorf("backupdest.List: %w", err)
	}
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return nil, fmt.Errorf("backupdest.List: %w", err)
	}
	out := make([]ShownBackupDestination, len(destinations))
	for i, d := range destinations {
		out[i] = shownDestination(d, plans)
	}
	return out, nil
}

// Get returns a destination as it may be shown.
func (s *BackupDestinationService) Get(ctx context.Context, p iam.Principal, name string) (ShownBackupDestination, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetBackupDestination, backup.DestinationResource(name)); err != nil {
		return ShownBackupDestination{}, fmt.Errorf("backupdest.Get: %w", err)
	}
	d, err := s.store.GetBackupDestination(ctx, name)
	if err != nil {
		return ShownBackupDestination{}, fmt.Errorf("backupdest.Get: %w", err)
	}
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return ShownBackupDestination{}, fmt.Errorf("backupdest.Get: %w", err)
	}
	return shownDestination(d, plans), nil
}

// Delete removes a destination no plan names, and no run or restore uses
// (domain.ErrEntityInUse). What it wrote stays where it is.
func (s *BackupDestinationService) Delete(ctx context.Context, p iam.Principal, name string) error {
	record, err := s.allow(ctx, p, iam.ActionDeleteBackupDestination, backup.DestinationResource(name))
	if err != nil {
		return fmt.Errorf("backupdest.Delete: %w", err)
	}
	unlock, err := s.names.lock(ctx, name)
	if err != nil {
		return fmt.Errorf("backupdest.Delete: %w", err)
	}
	defer unlock()
	d, err := s.store.GetBackupDestination(ctx, name)
	if err != nil {
		return fmt.Errorf("backupdest.Delete: %w", err)
	}
	if err := s.store.DeleteBackupDestination(ctx, name, record); err != nil {
		return fmt.Errorf("backupdest.Delete: %w", err)
	}
	if s.cache != nil && d.RepoID != "" {
		// Only a hint: a cache that remembers a repository whose chunks it
		// no longer reaches costs a question to the destination at most.
		_ = s.cache.ForgetRepository(ctx, d.RepoID)
	}
	return nil
}

// samePlace reports whether two destinations name one place.
func samePlace(a, b backup.Destination) bool {
	if a.Kind != b.Kind {
		return false
	}
	if a.Kind == backup.KindFilesystem {
		return a.Dir == b.Dir
	}
	return a.Endpoint == b.Endpoint && a.Bucket == b.Bucket && a.Prefix == b.Prefix
}

// Put defines a destination, or changes one, and returns it as it may be
// shown - with the recovery key of the repository it made, once.
//
// The destination is judged (backup.AdmitDestination) before anything is
// sealed or written at its place: a request that is refused costs the KMS
// and the destination nothing. Its kind, purpose and place cannot be
// changed (domain.ErrConflict): delete it and define it again. A
// destination without a repository is given one; when its place holds a
// repository already the destination is kept unconnected and the error
// wraps domain.ErrEntityExists: connect it with the repository's recovery
// key (Connect). A repository made for a destination the store then
// refuses is removed again, when the refusal is definite.
func (s *BackupDestinationService) Put(ctx context.Context, p iam.Principal, in BackupDestinationInput) (BackupDestinationPutResult, error) {
	record, err := s.allow(ctx, p, iam.ActionPutBackupDestination, backup.DestinationResource(in.Name))
	if err != nil {
		return BackupDestinationPutResult{}, fmt.Errorf("backupdest.Put: %w", err)
	}
	unlock, err := s.names.lock(ctx, in.Name)
	if err != nil {
		return BackupDestinationPutResult{}, fmt.Errorf("backupdest.Put: %w", err)
	}
	defer unlock()
	out, err := s.put(ctx, in, record)
	if err != nil {
		return BackupDestinationPutResult{}, fmt.Errorf("backupdest.Put: %w", err)
	}
	return out, nil
}

func (s *BackupDestinationService) put(ctx context.Context, in BackupDestinationInput, record audit.Record) (BackupDestinationPutResult, error) {
	if !backup.ValidName(in.Name) {
		return BackupDestinationPutResult{}, fmt.Errorf("%w: a destination's name is 1 to 63 lowercase letters, digits and hyphens", backup.ErrInvalid)
	}
	if len(in.SecretKey) > MaxBackupSecretLength {
		return BackupDestinationPutResult{}, fmt.Errorf("%w: a secret key is at most %d bytes", backup.ErrInvalid, MaxBackupSecretLength)
	}
	existing, err := s.store.GetBackupDestination(ctx, in.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, domain.ErrEntityNotFound) {
		return BackupDestinationPutResult{}, err
	}
	d := backup.Destination{
		Name: in.Name, Kind: in.Kind, Purpose: in.Purpose, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix,
		AccessKeyID: in.AccessKeyID, Lock: in.Lock, LockDays: in.LockDays, Dir: in.Dir, CAPEM: slices.Clone(in.CAPEM),
	}
	// Parsed here, as a target's are: the entry checks their framing only.
	if err := delivery.CheckCA(in.CAPEM); err != nil {
		return BackupDestinationPutResult{}, fmt.Errorf("%w: the certificates are PEM blocks of certificates, and nothing else", backup.ErrInvalid)
	}
	if in.Kind == backup.KindS3 {
		if d.Endpoint, err = backup.CheckEndpoint(in.Endpoint); err != nil {
			return BackupDestinationPutResult{}, err
		}
	} else if in.Endpoint != "" {
		return BackupDestinationPutResult{}, fmt.Errorf("%w: a filesystem destination has no endpoint", backup.ErrInvalid)
	}
	details := map[string]string{"kind": string(in.Kind), "purpose": string(in.Purpose), "created": strconv.FormatBool(!exists)}
	if exists {
		if existing.Kind != d.Kind || existing.Purpose != d.Purpose || !samePlace(existing, d) {
			return BackupDestinationPutResult{}, fmt.Errorf("%w: the kind, the purpose and the place of a destination stay; delete it and define it again", domain.ErrConflict)
		}
		d.RepoID, d.Slot, d.CreatedAt = existing.RepoID, existing.Slot, existing.CreatedAt
	}
	switch {
	case d.Kind != backup.KindS3 && in.SecretKey != "":
		return BackupDestinationPutResult{}, fmt.Errorf("%w: only an s3 destination has a secret key", backup.ErrInvalid)
	case d.Kind != backup.KindS3:
	case in.SecretKey != "":
		details["secret"] = "set"
	case exists && len(existing.Secret.Ciphertext) > 0:
		d.Secret = existing.Secret
		details["secret"] = "kept"
	default:
		return BackupDestinationPutResult{}, fmt.Errorf("%w: an s3 destination needs a secret key, and there is none to keep", backup.ErrInvalid)
	}
	// Judged with the secret standing in by its presence, before the KMS
	// or the destination is asked anything.
	stored, err := s.store.ListBackupDestinations(ctx)
	if err != nil {
		return BackupDestinationPutResult{}, err
	}
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return BackupDestinationPutResult{}, err
	}
	draft := d
	if in.SecretKey != "" {
		draft.Secret = sealedStandIn()
	}
	if err := backup.AdmitDestination(stored, plans, draft); err != nil {
		return BackupDestinationPutResult{}, err
	}
	if in.SecretKey != "" {
		if d.Secret, err = sealWith(ctx, s.kms, s.entropy, []byte(in.SecretKey), backup.SecretAAD(d.Name)); err != nil {
			return BackupDestinationPutResult{}, err
		}
	}
	var recoveryKey string
	if d.RepoID == "" {
		repoStore, err := s.repos.Open(ctx, d)
		if errors.Is(err, domain.ErrNotSupported) {
			// The repository is made where the directory is: a node that
			// does not declare it cannot, and says which node can.
			return BackupDestinationPutResult{}, fmt.Errorf("%w: this node declares no backup directory named %q; define the destination at a node that does", backup.ErrInvalid, d.Dir)
		}
		if err != nil {
			return BackupDestinationPutResult{}, err
		}
		repoID, text, slot, err := newRepository(ctx, repoStore, s.kms, s.entropy, d.Purpose, s.clock.Now().UTC())
		if errors.Is(err, domain.ErrEntityExists) {
			details["repository"] = "found"
			record.Details = boundAll(details)
			if _, putErr := s.store.PutBackupDestination(ctx, d, record); putErr != nil {
				return BackupDestinationPutResult{}, putErr
			}
			return BackupDestinationPutResult{}, err
		}
		if err != nil {
			return BackupDestinationPutResult{}, err
		}
		d.RepoID, d.Slot, recoveryKey = repoID, slot, text
		details["repository"] = "made"
		details["recovery_key"] = "issued"
		committed, err := s.store.PutBackupDestination(ctx, d, withDetails(record, details))
		if err != nil {
			if !errors.Is(err, domain.ErrOutcomeUnknown) {
				// The repository nobody was told the key of goes.
				_ = repoStore.Delete(ctx, repo.HeaderName)
			}
			return BackupDestinationPutResult{}, err
		}
		return BackupDestinationPutResult{Destination: shownDestination(committed, plans), RecoveryKey: recoveryKey}, nil
	}
	details["repository"] = "kept"
	committed, err := s.store.PutBackupDestination(ctx, d, withDetails(record, details))
	if err != nil {
		return BackupDestinationPutResult{}, err
	}
	return BackupDestinationPutResult{Destination: shownDestination(committed, plans)}, nil
}

// withDetails returns a record with its details bounded.
func withDetails(record audit.Record, details map[string]string) audit.Record {
	record.Details = boundAll(details)
	return record
}

// sealedStandIn stands, in a draft judged before anything is sealed, for a
// sealed secret of every part, so that the draft passes as the sealed one
// will. It holds nothing and is never stored.
func sealedStandIn() iam.SealedSecret {
	return iam.SealedSecret{KMSKeyID: "-", WrappedKey: []byte{0}, Nonce: []byte{0}, Ciphertext: []byte{0}}
}

// sealWith encrypts a secret under a data key of its own, wrapped by the
// KMS key and bound by aad to its owner, as the secrets of targets are.
func sealWith(ctx context.Context, kms ports.KMS, entropy io.Reader, value, aad []byte) (iam.SealedSecret, error) {
	key, err := kms.GenerateDataKey(ctx, aad)
	if err != nil {
		return iam.SealedSecret{}, err
	}
	defer clear(key.Plaintext)
	sealed, err := iam.Seal(key.Plaintext, entropy, value, aad)
	if err != nil {
		return iam.SealedSecret{}, err
	}
	sealed.KMSKeyID, sealed.WrappedKey = kms.KeyID(), key.Wrapped
	return sealed, nil
}

// Connect connects a destination to the repository at its place with the
// repository's recovery key, and seals the repository's key again through
// this deployment's KMS (ADR-0058 item 5). The recovery key is in no log
// line, audit record or error, and is not kept. A key that does not open
// the repository wraps domain.ErrInvalidArgument; a place without one
// domain.ErrEntityNotFound.
func (s *BackupDestinationService) Connect(ctx context.Context, p iam.Principal, name, recoveryKey string) (ShownBackupDestination, error) {
	record, err := s.allow(ctx, p, iam.ActionConnectBackupRepository, backup.DestinationResource(name))
	if err != nil {
		return ShownBackupDestination{}, fmt.Errorf("backupdest.Connect: %w", err)
	}
	unlock, err := s.names.lock(ctx, name)
	if err != nil {
		return ShownBackupDestination{}, fmt.Errorf("backupdest.Connect: %w", err)
	}
	defer unlock()
	out, err := s.connect(ctx, name, recoveryKey, record)
	if err != nil {
		return ShownBackupDestination{}, fmt.Errorf("backupdest.Connect: %w", err)
	}
	return out, nil
}

func (s *BackupDestinationService) connect(ctx context.Context, name, recoveryKey string, record audit.Record) (ShownBackupDestination, error) {
	d, err := s.store.GetBackupDestination(ctx, name)
	if err != nil {
		return ShownBackupDestination{}, err
	}
	repoStore, err := s.repos.Open(ctx, d)
	if err != nil {
		return ShownBackupDestination{}, err
	}
	repoID, slot, err := connectRepository(ctx, repoStore, s.kms, s.entropy, d.Purpose, recoveryKey)
	if err != nil {
		return ShownBackupDestination{}, err
	}
	details := map[string]string{"change": "connect", "repository": "connected"}
	if d.RepoID != "" && d.RepoID != repoID {
		details["repository"] = "replaced"
	}
	// The slot written is this deployment's from now on: it holds the
	// repository, and a deployment that held it before only restores.
	d.RepoID, d.Slot = repoID, slot
	committed, err := s.store.PutBackupDestination(ctx, d, withDetails(record, details))
	if err != nil {
		return ShownBackupDestination{}, err
	}
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return ShownBackupDestination{}, err
	}
	return shownDestination(committed, plans), nil
}

// Test writes, reads, lists and deletes a probe at a destination and
// reports what it can do, within BackupTestTimeout. The answer says whether
// every step succeeded and, when one did not, the class of the failure -
// never an address or the words of an error. Every test is audited. Under
// Object Lock the probe cannot be deleted yet: that is no failure, and the
// sweep of the repository removes it once its retention passes.
func (s *BackupDestinationService) Test(ctx context.Context, p iam.Principal, name string) (BackupDestinationTest, error) {
	record, err := s.allow(ctx, p, iam.ActionTestBackupDestination, backup.DestinationResource(name))
	if err != nil {
		return BackupDestinationTest{}, fmt.Errorf("backupdest.Test: %w", err)
	}
	result, err := s.TestHere(ctx, name)
	if errors.Is(err, domain.ErrNotSupported) {
		// A directory this node does not declare: a node that does tests.
		// When none does, or none is reached, the destination is
		// unreachable - which is what the test found.
		result, err = BackupDestinationTest{Class: backup.ClassDestinationUnreachable, Node: s.node}, nil
		if s.peers != nil {
			elsewhere, peerErr := s.peers.TestBackupDestination(ctx, name, actorOf(p))
			switch {
			case peerErr == nil:
				result = elsewhere
			case !errors.Is(peerErr, domain.ErrNotSupported) && !errors.Is(peerErr, domain.ErrUnavailable):
				err = peerErr
			}
		}
	}
	if err != nil {
		return BackupDestinationTest{}, fmt.Errorf("backupdest.Test: %w", err)
	}
	details := map[string]string{"change": "test", "ok": strconv.FormatBool(result.OK)}
	if result.Class != "" {
		details["class"] = string(result.Class)
	}
	if result.Node != "" {
		details["node"] = result.Node
	}
	s.auditor.Succeeded(ctx, withDetails(record, details))
	return result, nil
}

// TestHere tests a destination from this node, authorizing nothing: it is
// Test's own step, and what node RPC asks of a node that declares the
// directory of a destination on behalf of one that does not, which has
// authorized its caller and audits the test. It wraps
// domain.ErrNotSupported when this node cannot reach the destination.
func (s *BackupDestinationService) TestHere(ctx context.Context, name string) (BackupDestinationTest, error) {
	d, err := s.store.GetBackupDestination(ctx, name)
	if err != nil {
		return BackupDestinationTest{}, fmt.Errorf("backupdest.TestHere: %w", err)
	}
	testCtx, cancel := context.WithTimeout(ctx, BackupTestTimeout)
	defer cancel()
	result := BackupDestinationTest{OK: true, Node: s.node}
	if result.Capabilities, err = s.probe(testCtx, d); err != nil {
		if errors.Is(err, domain.ErrNotSupported) {
			return BackupDestinationTest{}, fmt.Errorf("backupdest.TestHere: %w", err)
		}
		result.OK, result.Class = false, backupClassOf(err)
		if result.Class == backup.ClassCancelled && ctx.Err() == nil {
			result.Class = backup.ClassDestinationUnreachable
		}
	}
	return result, nil
}

// probe makes the steps of a test.
func (s *BackupDestinationService) probe(ctx context.Context, d backup.Destination) (ports.BackupCapabilities, error) {
	store, err := s.repos.Open(ctx, d)
	if err != nil {
		return ports.BackupCapabilities{}, err
	}
	caps, err := store.Probe(ctx)
	if err != nil {
		return caps, err
	}
	random := make([]byte, 64)
	if _, err := io.ReadFull(s.entropy, random); err != nil {
		return caps, err
	}
	// A probe has a name of its own, never a chunk's: a sweep removes one
	// a lock kept.
	name, err := repo.ObjectName(repo.ClassProbe, repo.ID(sha256.Sum256(random)))
	if err != nil {
		return caps, err
	}
	if _, err := store.Put(ctx, name, bytes.NewReader(random), int64(len(random))); err != nil {
		return caps, err
	}
	got, err := readRepoObject(ctx, store, name, int64(len(random)))
	if err != nil {
		return caps, err
	}
	if !bytes.Equal(got, random) {
		return caps, fmt.Errorf("%w: the probe read back is not the one written", domain.ErrIntegrity)
	}
	page, _, err := store.List(ctx, name[:len(name)-1], "", 10)
	if err != nil {
		return caps, err
	}
	found := false
	for _, o := range page {
		found = found || o.Name == name
	}
	if !found {
		return caps, fmt.Errorf("%w: the probe is not listed", domain.ErrUnavailable)
	}
	// Under Object Lock the probe stays until its retention ends.
	if err := store.Delete(ctx, name); err != nil && (!caps.ObjectLock || !errors.Is(err, domain.ErrObjectLocked)) {
		return caps, err
	}
	return caps, nil
}

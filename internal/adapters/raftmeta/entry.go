package raftmeta

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// Raft entry schema. Version 1 is docs/adr/0003-metadata.md; version 2 is
// docs/adr/0008-object-versions.md; version 3 is
// docs/adr/0016-object-access-and-schema-3.md; version 4 is
// docs/adr/0019-bucket-activity-and-schema-4.md; version 5 is
// docs/adr/0023-schema-5-usage-outbox-targets.md; version 6 is
// docs/adr/0030-node-revocation-and-schema-6.md. Any change that an older
// binary could not apply needs a new version, an ADR, a migration and an
// upgrade test.
//
// An entry is one version byte followed by a JSON document:
//
//	{"type": "<command>", "<command field>": {...}}
//
// Everything the state machine needs is in the entry: timestamps, identifiers
// and wrapped keys are produced by the proposer, never while applying, so
// that every replica computes the same state.
//
// Version 2 adds "at": the time the metadata leader gave the entry when it
// logged it. The state machine never reads a clock; what must be decided on
// time - whether a retention period has passed - is decided on this.
//
// Version 3 adds who made a version, tags on an upload, the tag rules of a
// bucket, and the commands of object access, sub-buckets and the catalogue of
// tags. An entry is of version 3 only when it carries one of them: everything
// else is written as before.
//
// Version 4 adds who created a bucket, and no command. It is also the
// schema in which a put, the completion of an upload and a batch of reads are
// written once every member knows it, though none of the three says anything
// new: an entry of version 4 tells every member that applies it to keep the
// record of the bucket's latest uploads and downloads (bucketactivity.go).
// What is derived from the log must follow from the log alone, and the
// version byte is in the log.
//
// Version 5 adds the commands of bucket usage and quotas, of targets and the
// outbox, and of replication between sites (schema5.go); that a version, a
// delete marker or an upload is the copy of one of another deployment; and
// who deleted. An entry is of version 5 only when it carries one of them -
// and a bucket.create is written as version 5 once every member knows it,
// though it says nothing new: that is what gives a new bucket its usage
// record from the start (bucketusage.go).
//
// Version 6 adds one command, node.revoke: the record that a node was taken
// out of the cluster and may not speak for it again (revoked.go). An entry is
// of version 6 only when it is that command.
const (
	// entrySchemaVersion is the oldest entry schema, which every binary
	// applies.
	entrySchemaVersion = 1
	// entrySchemaTimed is the schema whose entries carry the leader's time
	// and the commands of milestone 6.
	entrySchemaTimed = 2
	// entrySchema3 is the schema of ADR-0016, ADR-0017 and ADR-0018
	// together: one rise for all three, so that no binary knows a part of
	// it.
	entrySchema3 = 3
	// entrySchema4 is the schema of ADR-0019.
	entrySchema4 = 4
	// entrySchema5 is the schema of ADR-0023 to ADR-0026 together: one rise
	// for quotas, notifications and replication, so that no binary knows a
	// part of it.
	entrySchema5 = 5
	// entrySchema6 is the schema of ADR-0030.
	entrySchema6 = 6
	// entrySchema7 is the schema of ADR-0036: the settings of email, a
	// user's email address and the tokens that reset a password, together.
	entrySchema7 = 7
	// entrySchema8 is the schema of ADR-0038 and PLAN 8.0.13a: changes made
	// only from what was read - a sub-bucket created only if absent, removed
	// only if it has no policy, a target put only as it was read.
	entrySchema8 = 8
	// entrySchema9 is reserved for PLAN Goal AC, which was not finished:
	// no release writes it, and every binary refuses an entry of it
	// (Albie, 2026-12-14: Goal AC moves to schema 11).
	entrySchema9 = 9
	// entrySchema10 is the schema of ADR-0041: bulk deletions that survive
	// their node.
	entrySchema10 = 10
	// entrySchema11 is the schema of ADR-0043 and ADR-0044 together:
	// sub-buckets without a limit, the transformations of a bucket and the
	// rows and cursors of the outbox they are applied from, and a put made
	// only if its key holds no live object (schema11.go).
	entrySchema11 = 11
	// entrySchema12 is the schema of ADR-0039 and ADR-0045 together:
	// sub-buckets that nest, the deployment's settings of sub-buckets, and
	// transformations that copy into a sub-bucket of their target - a
	// document of version 2 (schema12.go).
	entrySchema12 = 12
	// entrySchema13 is the schema of ADR-0046: the deployment's settings
	// of uploads, and a user with an upload limit of their own
	// (schema13.go).
	entrySchema13 = 13
	// entrySchema14 is the schema of ADR-0047: the last sign-in of a
	// user, recorded by the session.put of the sign-in, and sub-buckets
	// without a limit of depth (schema14.go).
	entrySchema14 = 14
	// entrySchema15 is the schema of ADR-0049: transformations with name
	// builders, target templates and numbered copies - a document of
	// version 4 - and the claims and sweeps of their numbers (schema15.go).
	entrySchema15 = 15
	// entrySchema16 is the schema of ADR-0051: files sent by email - the
	// settings of sharing, the security codes of senders and the shares
	// (schema16.go).
	entrySchema16 = 16
	// entrySchema17 is the schema of ADR-0053: a user's own sharing
	// limits, and the settings of sharing kept only while none are stored
	// (schema17.go).
	entrySchema17 = 17
	// entrySchema18 is the schema of ADR-0056 and ADR-0057 together:
	// targets scoped to sub-buckets, and the delivery report an
	// acknowledgement of the outbox carries, from which the audit records
	// of notifications are made (schema18.go).
	entrySchema18 = 18
	// entrySchema19 is the schema of ADR-0058: backups and their restores -
	// destinations, plans, runs and their data holds, restores and the
	// versions a faithful restore commits (schema19.go).
	entrySchema19 = 19
	// entrySchema20 is the schema of ADR-0059: the deployment's request
	// throttling settings (schema20.go).
	entrySchema20 = 20
)

// MetadataVersion is the newest entry schema this binary can apply. A node
// announces it when it registers; see Store.entryVersion.
//
// It is 6 (ADR-0030): every member that registers it applies everything of
// schema 6, and once all have, the cluster writes it. The bytes of an entry
// and of a stored record of schema 5 are fixed
// (testdata/schema5-entries.golden.txt, testdata/schema5-records.golden.txt),
// and so are those of schema 6 (testdata/schema6.golden.txt), of schema 7
// (testdata/schema7.golden.txt) and of schema 8 (testdata/schema8.golden.txt):
// a change of any of them needs a new schema. It is 8 (ADR-0038), then 10
// (ADR-0041; 9 is reserved, see entrySchema9), then 11 (ADR-0043; its entries
// are pinned by testdata/schema11.golden.txt), then 12 (ADR-0039, ADR-0045;
// pinned by testdata/schema12.golden.txt), then 13 (ADR-0046; pinned by
// testdata/schema13.golden.txt), then 14 (ADR-0047; pinned by
// testdata/schema14.golden.txt), then 15 (ADR-0049; pinned by
// testdata/schema15.golden.txt), then 16 (ADR-0051; pinned by
// testdata/schema16.golden.txt), then 17 (ADR-0053; pinned by
// testdata/schema17.golden.txt), then 18 (ADR-0056, ADR-0057; pinned by
// testdata/schema18.golden.txt), then 19 (ADR-0058; pinned by
// testdata/schema19.golden.txt), then 20 (ADR-0059; pinned by
// testdata/schema20.golden.txt).
const MetadataVersion = entrySchema20

// Command types.
const (
	cmdCreateBucket = "bucket.create"
	cmdDeleteBucket = "bucket.delete"
	cmdPutObject    = "object.put"
	cmdDeleteObject = "object.delete"
	cmdSetRoot      = "root.set"
	// Schema 2.
	cmdSetVersioning = "bucket.versioning.put"
	cmdDeleteVersion = "object.version.delete"
	cmdSetBucketLock = "bucket.lock.put"
	cmdSetRetention  = "object.retention.put"
	cmdSetLegalHold  = "object.legalhold.put"
	cmdSetTopology   = "topology.set"
	cmdSetNode       = "node.set"
	cmdRemoveNode    = "node.remove"
	// Schema 6.
	cmdRevokeNode = "node.revoke"
)

// entry is the decoded form of a Raft log entry. Exactly one of the command
// fields is set, the one that Type names.
type entry struct {
	Type string `json:"type"`
	// At is the time the metadata leader gave the entry (schema 2).
	At           time.Time        `json:"at,omitzero"`
	CreateBucket *bucketRecord    `json:"create_bucket,omitempty"`
	DeleteBucket *deleteBucketCmd `json:"delete_bucket,omitempty"`
	PutObject    *versionRecord   `json:"put_object,omitempty"`
	DeleteObject *deleteObjectCmd `json:"delete_object,omitempty"`
	SetRoot      *rootRecord      `json:"set_root,omitempty"`
	SetTopology  *topologyRecord  `json:"set_topology,omitempty"`
	SetNode      *nodeRecord      `json:"set_node,omitempty"`
	RemoveNode   *removeNodeCmd   `json:"remove_node,omitempty"`
	// IAM is the payload of every identity, session and audit command.
	IAM *iamCmd `json:"iam,omitempty"`
	// Schema 2.
	SetVersioning *versioningCmd    `json:"set_versioning,omitempty"`
	DeleteVersion *deleteVersionCmd `json:"delete_version,omitempty"`
	SetBucketLock *bucketLockCmd    `json:"set_bucket_lock,omitempty"`
	SetRetention  *retentionCmd     `json:"set_retention,omitempty"`
	SetLegalHold  *legalHoldCmd     `json:"set_legal_hold,omitempty"`
	// Multipart uploads (schema 2).
	CreateUpload   *uploadRecord      `json:"create_upload,omitempty"`
	PutPart        *putPartCmd        `json:"put_part,omitempty"`
	CompleteUpload *completeUploadCmd `json:"complete_upload,omitempty"`
	AbortUpload    *uploadRefCmd      `json:"abort_upload,omitempty"`
	// Bucket configuration and tags (schema 2).
	SetBucketConfig *bucketConfigCmd `json:"set_bucket_config,omitempty"`
	SetTags         *tagsCmd         `json:"set_tags,omitempty"`
	// Object access, sub-buckets and the catalogue of tags (schema 3).
	AddReads            *addReadsCmd         `json:"add_reads,omitempty"`
	PutSubBucket        *subBucketCmd        `json:"put_sub_bucket,omitempty"`
	DeleteSubBucket     *subBucketRefCmd     `json:"delete_sub_bucket,omitempty"`
	PutTagDefinition    *tagDefinitionCmd    `json:"put_tag_definition,omitempty"`
	DeleteTagDefinition *tagDefinitionRefCmd `json:"delete_tag_definition,omitempty"`
	// Bucket usage and quotas, targets and the outbox, replication between
	// sites (schema 5; schema5.go).
	SetBucketQuota   *bucketQuotaCmd   `json:"set_bucket_quota,omitempty"`
	WalkBucketUsage  *usageWalkCmd     `json:"walk_bucket_usage,omitempty"`
	PutTarget        *targetCmd        `json:"put_target,omitempty"`
	DeleteTarget     *targetRefCmd     `json:"delete_target,omitempty"`
	AckOutbox        *ackOutboxCmd     `json:"ack_outbox,omitempty"`
	SetBucketReplica *bucketReplicaCmd `json:"set_bucket_replica,omitempty"`
	PutResync        *resyncCmd        `json:"put_resync,omitempty"`
	// The record of a node taken out of the cluster (schema 6; revoked.go).
	RevokeNode *revokeNodeCmd `json:"revoke_node,omitempty"`
	// Schema 10 (ADR-0041): the commands of a stored deletion.
	Activity *activityCmd `json:"activity,omitempty"`
	// Schema 12 (ADR-0039): the deployment's settings of sub-buckets.
	PutSubBucketSettings *subBucketSettingsCmd `json:"put_sub_bucket_settings,omitempty"`
	// Schema 13 (ADR-0046): the deployment's settings of uploads.
	PutUploadSettings *uploadSettingsCmd `json:"put_upload_settings,omitempty"`
	// Schema 15 (ADR-0049): the claims and sweeps of the numbers of
	// numbered copies.
	ClaimTransformNumbers *transformClaimsCmd `json:"claim_transform_numbers,omitempty"`
	SweepTransformNumbers *transformSweepCmd  `json:"sweep_transform_numbers,omitempty"`
	// Schema 16 (ADR-0051): every command of files sent by email.
	EmailShare *shareCmd `json:"email_share,omitempty"`
	// Schema 19 (ADR-0058): every command of backups and restores.
	Backup *backupCmd `json:"backup,omitempty"`
	// Schema 20 (ADR-0059): the deployment's throttling settings.
	PutThrottleSettings *throttleSettingsCmd `json:"put_throttle_settings,omitempty"`
}

// bucketConfigCmd replaces one configuration document of a bucket; without
// a document it removes it. The kind "tagrules" is of schema 3; the kinds
// "notification" and "replication" are of schema 5.
type bucketConfigCmd struct {
	Bucket   string `json:"bucket"`
	Kind     string `json:"kind"`
	Document []byte `json:"document,omitempty"`
}

// tagsCmd replaces the tags of a version.
type tagsCmd struct {
	Bucket     string            `json:"bucket"`
	Key        string            `json:"key"`
	VersionRef string            `json:"version_ref"`
	Tags       map[string]string `json:"tags,omitempty"`
}

// versioningCmd changes the versioning state of a bucket.
type versioningCmd struct {
	Bucket string `json:"bucket"`
	Status string `json:"status"`
}

// retentionRule is the default retention of a bucket.
type retentionRule struct {
	Mode  string `json:"mode"`
	Days  int    `json:"days,omitempty"`
	Years int    `json:"years,omitempty"`
}

// lockRecord is what keeps a version from being removed.
type lockRecord struct {
	Mode        string    `json:"mode,omitempty"`
	RetainUntil time.Time `json:"retain_until,omitzero"`
	LegalHold   bool      `json:"legal_hold,omitempty"`
}

func lockToRecord(l object.Lock) *lockRecord {
	if l.IsZero() {
		return nil
	}
	record := &lockRecord{LegalHold: l.LegalHold}
	if l.Retention != nil {
		record.Mode, record.RetainUntil = string(l.Retention.Mode), l.Retention.Until.UTC()
	}
	return record
}

func (r *lockRecord) toDomain() object.Lock {
	if r == nil {
		return object.Lock{}
	}
	lock := object.Lock{LegalHold: r.LegalHold}
	if r.Mode != "" {
		lock.Retention = &object.Retention{Mode: object.RetentionMode(r.Mode), Until: r.RetainUntil}
	}
	return lock
}

// bucketLockCmd sets or removes the default retention of a bucket.
type bucketLockCmd struct {
	Bucket  string         `json:"bucket"`
	Default *retentionRule `json:"default,omitempty"`
}

// retentionCmd sets or removes the retention of one version. Whether it may
// is decided when it is applied, on the time of the entry.
type retentionCmd struct {
	Bucket     string `json:"bucket"`
	Key        string `json:"key"`
	VersionRef string `json:"version"`
	// Mode empty removes the retention.
	Mode        string    `json:"mode,omitempty"`
	RetainUntil time.Time `json:"retain_until,omitzero"`
	// Bypass says that the proposer authorized the caller to lift a
	// governance retention. It lifts nothing else.
	Bypass bool `json:"bypass_governance,omitempty"`
}

// legalHoldCmd puts one version under legal hold, or takes it off.
type legalHoldCmd struct {
	Bucket     string `json:"bucket"`
	Key        string `json:"key"`
	VersionRef string `json:"version"`
	On         bool   `json:"on"`
}

// deleteVersionCmd deletes an object, or one of its versions. What a delete
// without a version does is decided when it is applied.
type deleteVersionCmd struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	// VersionRef names the version to remove for good: "null" or an ID.
	// Empty deletes the object as its bucket's versioning state says.
	VersionRef string `json:"version,omitempty"`
	// MarkerID and At are the ID and time of the delete marker, should one
	// be made.
	MarkerID string    `json:"marker_id"`
	At       time.Time `json:"at"`
	// Bypass says that the proposer authorized the caller to lift a
	// governance retention. It lifts nothing else.
	Bypass bool `json:"bypass_governance,omitempty"`
	// Expect, when set, is the version ID the version this delete is
	// about must have; otherwise the delete is refused.
	Expect string `json:"expect,omitempty"`
	// Replica says that the delete marker this delete makes is the copy
	// of one of another deployment (schema 5).
	Replica *replicaRecord `json:"replica,omitempty"`
	// By is who deleted, in the words the audit trail uses for actors
	// (schema 5). A delete without it was written before that was said.
	By string `json:"by,omitempty"`
}

type removeNodeCmd struct {
	ID string `json:"id"`
}

// nodeRecord is a node of the cluster as it is stored and replicated.
type nodeRecord struct {
	ID              string   `json:"id"`
	RPCAddr         string   `json:"rpc_addr"`
	RaftAddr        string   `json:"raft_addr"`
	Roles           []string `json:"roles"`
	Region          string   `json:"region,omitempty"`
	Zone            string   `json:"zone,omitempty"`
	Rack            string   `json:"rack,omitempty"`
	Host            string   `json:"host,omitempty"`
	MetadataVersion int      `json:"metadata_version"`
}

func nodeToRecord(n cluster.Node) *nodeRecord {
	roles := make([]string, len(n.Roles))
	for i, role := range n.Roles {
		roles[i] = string(role)
	}
	return &nodeRecord{
		ID: n.ID, RPCAddr: n.RPCAddr, RaftAddr: n.RaftAddr, Roles: roles,
		Region: n.Labels.Region, Zone: n.Labels.Zone, Rack: n.Labels.Rack, Host: n.Labels.Host,
		MetadataVersion: n.MetadataVersion,
	}
}

func (r nodeRecord) toDomain() cluster.Node {
	roles := make(cluster.Roles, len(r.Roles))
	for i, role := range r.Roles {
		roles[i] = cluster.Role(role)
	}
	return cluster.Node{
		ID: r.ID, RPCAddr: r.RPCAddr, RaftAddr: r.RaftAddr, Roles: roles,
		Labels:          cluster.Labels{Region: r.Region, Zone: r.Zone, Rack: r.Rack, Host: r.Host},
		MetadataVersion: r.MetadataVersion,
	}
}

type deleteBucketCmd struct {
	Name string `json:"name"`
}

type deleteObjectCmd struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
}

// bucketRecord is a bucket as it is stored and replicated.
type bucketRecord struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Versioning is "", "Enabled" or "Suspended" (schema 2).
	Versioning string `json:"versioning,omitempty"`
	ObjectLock bool   `json:"object_lock,omitempty"`
	// DefaultRetention is given to versions put without a retention.
	DefaultRetention *retentionRule `json:"default_retention,omitempty"`
	// Config holds the configuration documents of the bucket by kind:
	// policy, CORS rules, tags (schema 2), tag rules (schema 3).
	Config map[string][]byte `json:"config,omitempty"`
	// CreatedBy is who created the bucket (schema 4). A record without it
	// was written before that was recorded.
	CreatedBy string `json:"created_by,omitempty"`
	// QuotaBytes is the quota of the bucket, and ReplicaFrom the deployment
	// it is a replica of (schema 5). Neither is said when a bucket is
	// created: each is given by a command of its own, and a record that has
	// neither is the record of schema 4.
	QuotaBytes  int64  `json:"quota_bytes,omitempty"`
	ReplicaFrom string `json:"replica_from,omitempty"`
}

// versionRecord is an object version as it is stored and replicated.
type versionRecord struct {
	Bucket     string    `json:"bucket"`
	Key        string    `json:"key"`
	VersionID  string    `json:"version_id"`
	DataID     string    `json:"data_id"`
	Size       int64     `json:"size"`
	ETag       string    `json:"etag"`
	ModifiedAt time.Time `json:"modified_at"`
	// Versioned, Seq and DeleteMarker are schema 2. A record without them
	// is the null version of its key, the oldest there can be.
	Versioned    bool   `json:"versioned,omitempty"`
	Seq          uint64 `json:"seq,omitempty"`
	DeleteMarker bool   `json:"delete_marker,omitempty"`
	// Lock is what keeps the version from being removed (schema 2).
	Lock *lockRecord `json:"lock,omitempty"`
	// Parts is the number of parts of a version a multipart upload made;
	// its data is then in "extents" under DataID (schema 2).
	Parts int `json:"parts,omitempty"`
	// Tags are the tags of the version (schema 2).
	Tags map[string]string `json:"tags,omitempty"`
	// CreatedBy is who committed the version (schema 3). A record without
	// it was written before that was recorded.
	CreatedBy string `json:"created_by,omitempty"`
	// Replication is where the version stands in replication between
	// sites (schema 5): PENDING, COMPLETED, FAILED or REPLICA. It is the
	// state's to say and is never taken from an entry.
	Replication string `json:"replication,omitempty"`
	// Replica is set only in an entry that puts the copy of a version of
	// another deployment (schema 5), never in the state: what is kept of
	// it is Seq and Replication.
	Replica *replicaRecord `json:"replica,omitempty"`
	// Dropped is set only in the answer to an entry that removed this
	// version, never in the state: the parts that went with it, whose
	// data the proposer may now remove.
	Dropped []partRecord `json:"dropped,omitempty"`
	// IfAbsent is set only in an entry that puts a version (schema 11,
	// ADR-0044), never in the state: the put is made only if its key holds
	// no live object when the entry is applied.
	IfAbsent bool `json:"if_absent,omitempty"`
	// Fence is set only in an entry that puts a version (schema 19,
	// ADR-0058), never in the state: the put is made only while the
	// restore it names is held by its node at its epoch.
	Fence *fenceRecord `json:"restore_fence,omitempty"`

	ContentType        string            `json:"content_type,omitempty"`
	ContentEncoding    string            `json:"content_encoding,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	ContentLanguage    string            `json:"content_language,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	UserMetadata       map[string]string `json:"user_metadata,omitempty"`

	Encryption encryptionRecord `json:"encryption"`
	Layout     layoutRecord     `json:"layout"`
}

type encryptionRecord struct {
	Scheme      string `json:"scheme"`
	KMSKeyID    string `json:"kms_key_id"`
	WrappedKey  []byte `json:"wrapped_key"`
	NoncePrefix []byte `json:"nonce_prefix"`
	SegmentSize int    `json:"segment_size"`
	// KeyMode says how the data key is used; empty for the key of one
	// stream (schema 2).
	KeyMode string `json:"key_mode,omitempty"`
	// Mode, Context and KeyCheck say whose key it takes to read: SSE-KMS
	// and SSE-C (schema 2). Empty for the default.
	Mode     string `json:"mode,omitempty"`
	Context  []byte `json:"context,omitempty"`
	KeyCheck []byte `json:"key_check,omitempty"`
}

func encryptionToRecord(e object.Encryption) encryptionRecord {
	return encryptionRecord{
		Scheme: e.Scheme, KMSKeyID: e.KMSKeyID, WrappedKey: e.WrappedKey, NoncePrefix: e.NoncePrefix, SegmentSize: e.SegmentSize,
		KeyMode: e.KeyMode, Mode: e.Mode, Context: e.Context, KeyCheck: e.KeyCheck,
	}
}

func (r encryptionRecord) toDomain() object.Encryption {
	return object.Encryption{
		Scheme: r.Scheme, KMSKeyID: r.KMSKeyID, WrappedKey: r.WrappedKey, NoncePrefix: r.NoncePrefix, SegmentSize: r.SegmentSize,
		KeyMode: r.KeyMode, Mode: r.Mode, Context: r.Context, KeyCheck: r.KeyCheck,
	}
}

type layoutRecord struct {
	DataShards   int           `json:"data_shards"`
	ParityShards int           `json:"parity_shards"`
	StripeSize   int           `json:"stripe_size"`
	StoredSize   int64         `json:"stored_size"`
	Shards       []shardRecord `json:"shards"`
}

type shardRecord struct {
	DriveID string `json:"drive_id"`
	Size    int64  `json:"size"`
}

// rootRecord is the root credential as it is stored and replicated. The
// secret is sealed; the plaintext never enters the log.
type rootRecord struct {
	AccessKeyID string    `json:"access_key_id"`
	KMSKeyID    string    `json:"kms_key_id"`
	WrappedKey  []byte    `json:"wrapped_key"`
	Nonce       []byte    `json:"nonce"`
	Ciphertext  []byte    `json:"ciphertext"`
	CreatedAt   time.Time `json:"created_at"`
}

// topologyRecord is the drive topology as it is stored and replicated. In a
// topology.set command, Version is the version the change is based on; in
// the state it is the version of what is stored.
type topologyRecord struct {
	DeploymentID string         `json:"deployment_id"`
	Version      uint64         `json:"version"`
	Sets         [][]slotRecord `json:"sets"`
}

type slotRecord struct {
	DriveID string   `json:"drive_id"`
	NodeID  string   `json:"node_id,omitempty"`
	Retired []string `json:"retired,omitempty"`
}

func topologyToRecord(t cluster.Topology) *topologyRecord {
	record := &topologyRecord{DeploymentID: t.DeploymentID, Version: t.Version, Sets: make([][]slotRecord, len(t.Sets))}
	for s, set := range t.Sets {
		record.Sets[s] = make([]slotRecord, len(set))
		for i, slot := range set {
			record.Sets[s][i] = slotRecord{DriveID: slot.DriveID, NodeID: slot.NodeID, Retired: slot.Retired}
		}
	}
	return record
}

func (r topologyRecord) toDomain() cluster.Topology {
	t := cluster.Topology{DeploymentID: r.DeploymentID, Version: r.Version, Sets: make([][]cluster.Slot, len(r.Sets))}
	for s, set := range r.Sets {
		t.Sets[s] = make([]cluster.Slot, len(set))
		for i, slot := range set {
			t.Sets[s][i] = cluster.Slot{DriveID: slot.DriveID, NodeID: slot.NodeID, Retired: slot.Retired}
		}
	}
	return t
}

// encodeEntry serialises an entry for the Raft log, in the given schema
// version.
func encodeEntry(e entry, version byte) ([]byte, error) {
	body, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("raftmeta: encode entry: %w", err)
	}
	return append([]byte{version}, body...), nil
}

// versionOf returns the oldest schema version that can express an entry.
func versionOf(e entry) byte {
	// What only the twentieth schema says (ADR-0059): a binary of the
	// nineteenth would stop at the command.
	if ofSchema20(e) {
		return entrySchema20
	}
	// What only the nineteenth schema says (ADR-0058): a binary of the
	// eighteenth would stop at the commands.
	if ofSchema19(e) {
		return entrySchema19
	}
	// What only the eighteenth schema says (ADR-0056, ADR-0057): a binary
	// of the seventeenth would refuse a target scoped to sub-buckets, and
	// drop the delivery report of an acknowledgement.
	if ofSchema18(e) {
		return entrySchema18
	}
	// What only the seventeenth schema says (ADR-0053): a binary of the
	// sixteenth would drop a user's sharing limits, and replace settings
	// it should have kept.
	if ofSchema17(e) {
		return entrySchema17
	}
	// What only the sixteenth schema says (ADR-0051): a binary of the
	// fifteenth would stop at the commands.
	if ofSchema16(e) {
		return entrySchema16
	}
	// What only the fifteenth schema says (ADR-0049): a binary of the
	// fourteenth would stop at the commands and refuse a transformations
	// document of version 4.
	if ofSchema15(e) {
		return entrySchema15
	}
	// What only the fourteenth schema says (ADR-0047): a binary of the
	// thirteenth would drop the time of a sign-in, and refuse the depth
	// and a transformations document of version 3 (PLAN Goal AQ).
	if ofSchema14(e) {
		return entrySchema14
	}
	// What only the thirteenth schema says (ADR-0046): a binary of the
	// twelfth would stop at the command and drop a user's limit.
	if ofSchema13(e) {
		return entrySchema13
	}
	// What only the twelfth schema says (ADR-0039, ADR-0045): a binary of
	// the eleventh would refuse the path, the command and the document.
	if ofSchema12(e) {
		return entrySchema12
	}
	// What only the eleventh schema says (ADR-0043): a binary of the tenth
	// would refuse the kind and the consumer, and put without the
	// condition.
	if ofSchema11(e) {
		return entrySchema11
	}
	switch e.Type {
	case cmdCreateActivity, cmdClaimActivity, cmdProgressActivity, cmdCancelActivity, cmdEndActivity:
		return entrySchema10
	}
	// What only the eighth schema says: a binary of the seventh would apply
	// the change without its condition.
	switch {
	case e.PutTarget != nil && e.PutTarget.Read != nil,
		e.PutSubBucket != nil && e.PutSubBucket.Create,
		e.DeleteSubBucket != nil && e.DeleteSubBucket.NoPolicy:
		return entrySchema8
	}
	// The commands of the seventh schema, and a user who has an email
	// address: a binary of the sixth would stop at the one and drop the
	// other.
	switch e.Type {
	case cmdPutMailSettings, cmdDeleteMailSettings, cmdIssueReset, cmdRedeemReset:
		return entrySchema7
	}
	if e.IAM != nil && (e.IAM.IfMatch != "" || e.IAM.KeepPassword || (e.IAM.User != nil && (e.IAM.User.Email != "" || len(e.IAM.User.Policies) > 0))) {
		return entrySchema7
	}
	if e.Type == cmdRevokeNode {
		return entrySchema6
	}
	// The commands of the fifth schema, and a command of an older schema
	// that carries what only the fifth knows: a binary of the fourth would
	// stop at the one and drop the other.
	switch e.Type {
	case cmdSetBucketQuota, cmdWalkBucketUsage, cmdPutTarget, cmdDeleteTarget, cmdAckOutbox, cmdSetBucketReplica, cmdPutResync:
		return entrySchema5
	}
	switch {
	case e.PutObject != nil && e.PutObject.Replica != nil,
		e.CompleteUpload != nil && e.CompleteUpload.Replica != nil,
		e.CreateUpload != nil && e.CreateUpload.ReplicaFrom != "",
		e.DeleteVersion != nil && (e.DeleteVersion.Replica != nil || e.DeleteVersion.By != ""),
		e.SetBucketConfig != nil && (e.SetBucketConfig.Kind == bucket.ConfigNotification || e.SetBucketConfig.Kind == bucket.ConfigReplication):
		return entrySchema5
	}
	// A bucket created with what only the fourth schema knows: a binary of
	// the third would drop the field, and store another bucket record than
	// the others.
	if e.CreateBucket != nil && e.CreateBucket.CreatedBy != "" {
		return entrySchema4
	}
	switch e.Type {
	case cmdAddReads, cmdPutSubBucket, cmdDeleteSubBucket, cmdPutTagDefinition, cmdDeleteTagDefinition:
		return entrySchema3
	}
	// A command of an older schema that carries what only the third knows:
	// a binary of the second would drop the field, or refuse the kind, and
	// its replica would part from the others.
	switch {
	case e.PutObject != nil && e.PutObject.CreatedBy != "",
		e.CompleteUpload != nil && e.CompleteUpload.CreatedBy != "",
		e.CreateUpload != nil && len(e.CreateUpload.Tags) != 0,
		e.SetBucketConfig != nil && e.SetBucketConfig.Kind == bucket.ConfigTagRules:
		return entrySchema3
	}
	switch e.Type {
	case cmdSetVersioning, cmdDeleteVersion, cmdSetBucketLock, cmdSetRetention, cmdSetLegalHold,
		cmdCreateUpload, cmdPutPart, cmdCompleteUpload, cmdAbortUpload, cmdSetBucketConfig, cmdSetTags:
		return entrySchemaTimed
	}
	if !e.At.IsZero() || (e.PutObject != nil && (e.PutObject.Lock != nil || e.PutObject.Encryption.Mode != "" || len(e.PutObject.Tags) != 0)) {
		return entrySchemaTimed
	}
	// A bucket created with what only this schema knows: a binary of the
	// first would create it without, and not notice.
	if e.CreateBucket != nil && (e.CreateBucket.Versioning != "" || e.CreateBucket.ObjectLock) {
		return entrySchemaTimed
	}
	return entrySchemaVersion
}

// writtenAt returns the schema an entry is written in while the cluster is
// at level, given the oldest schema that can express it (versionOf). The two
// differ for the three entries the record of a bucket's latest uploads and
// downloads is kept from - a put, the completion of an upload, a batch of
// reads: once every member knows schema 4 they are written as schema 4,
// though they carry nothing a member of schema 3 could not read. The schema
// byte is what tells every member, alike, to keep the record (ADR-0019); and
// below level 4 the same entries are written as they always were, so that no
// member of the release before meets one it would stop at.
//
// And so for a bucket.create and schema 5 (ADR-0023): once every member
// knows schema 5 it is written as schema 5, with the fields it always had,
// and that byte is what makes every member give the new bucket a usage
// record, exact and empty. Below level 5 it is written as before, and no
// record is made.
//
// And for a put, the completion of an upload and a subbucket.put and schema
// 11 (ADR-0043): once every member knows schema 11 they are written as
// schema 11, and the first of them makes the state schema 11. What they do
// then - a put or a completion given to the transformations of its bucket, a
// sub-bucket created without counting the others - follows the state's
// schema, not their own byte (schema11.go). Below level 11 they are written
// as before, the state stays below 11, no row of the transformations is
// appended, and an eleventh sub-bucket is refused.
//
// And so for the same three and schema 12 (ADR-0039): once every member
// knows schema 12 they are written as 12, and the first of them makes the
// state schema 12, which the release of schema 11 does not open. Nothing
// they do changes with it - a first-level sub-bucket is decided as in
// schema 11 - but the state says this release's schema from the first
// ordinary write on, as it did at 11.
//
// And so for schema 13 (ADR-0046): once every member knows it, the same
// three are written as 13, and the first of them makes the state schema 13,
// which the release of schema 12 does not open. And for 14 (ADR-0047) and
// the release of 13, for 15 (ADR-0049) and the release of 14, for 16
// (ADR-0051) and the release of 15, for 17 (ADR-0053) and the release of
// 16, for 18 (ADR-0056, ADR-0057) and the release of 17, for 19
// (ADR-0058) and the release of 18, and for 20 (ADR-0059) and the release
// of 19.
func writtenAt(e entry, needs, level byte) byte {
	if level < entrySchema4 {
		return needs
	}
	if level >= entrySchema11 {
		switch e.Type {
		case cmdPutObject, cmdCompleteUpload, cmdPutSubBucket:
			return max(needs, min(level, entrySchema20))
		}
	}
	switch e.Type {
	case cmdPutObject, cmdCompleteUpload, cmdAddReads:
		return max(needs, entrySchema4)
	case cmdCreateBucket:
		if level >= entrySchema5 {
			return max(needs, entrySchema5)
		}
	}
	return needs
}

// decodeEntry parses a Raft log entry. An entry of another schema version, or
// one this binary cannot interpret, wraps domain.ErrUnsupportedFormat: it must
// stop the state machine, never be skipped.
func decodeEntry(data []byte, supported byte) (entry, error) {
	if len(data) == 0 {
		return entry{}, fmt.Errorf("%w: empty metadata entry", domain.ErrUnsupportedFormat)
	}
	if data[0] < entrySchemaVersion || data[0] > supported {
		return entry{}, fmt.Errorf("%w: metadata entry schema version %d", domain.ErrUnsupportedFormat, data[0])
	}
	if data[0] == entrySchema9 {
		return entry{}, fmt.Errorf("%w: metadata entry schema version 9 is reserved, and no release writes it", domain.ErrUnsupportedFormat)
	}
	var e entry
	if err := json.Unmarshal(data[1:], &e); err != nil {
		return entry{}, fmt.Errorf("%w: malformed metadata entry: %w", domain.ErrUnsupportedFormat, err)
	}
	if data[0] < entrySchema3 {
		// A binary of an older schema does not see these payloads at all:
		// in an entry of its schema they say nothing here either.
		e.AddReads, e.PutSubBucket, e.DeleteSubBucket, e.PutTagDefinition, e.DeleteTagDefinition = nil, nil, nil, nil, nil
	}
	if data[0] < entrySchema5 {
		// Nor does a binary of the fourth schema see these.
		e.SetBucketQuota, e.WalkBucketUsage, e.PutTarget, e.DeleteTarget = nil, nil, nil, nil
		e.AckOutbox, e.SetBucketReplica, e.PutResync = nil, nil, nil
	}
	if data[0] < entrySchema6 {
		// Nor does a binary of the fifth schema see this one.
		e.RevokeNode = nil
	}
	if data[0] < entrySchema10 {
		// Nor does a binary of the eighth see the commands of activities.
		e.Activity = nil
	}
	if data[0] < entrySchema12 {
		// Nor does a binary of the eleventh see the settings of
		// sub-buckets.
		e.PutSubBucketSettings = nil
	}
	if data[0] < entrySchema13 {
		// Nor does a binary of the twelfth see the settings of uploads.
		e.PutUploadSettings = nil
	}
	if data[0] < entrySchema15 {
		// Nor does a binary of the fourteenth see the numbers of
		// transformations.
		e.ClaimTransformNumbers, e.SweepTransformNumbers = nil, nil
	}
	if data[0] < entrySchema16 {
		// Nor does a binary of the fifteenth see the commands of files
		// sent by email.
		e.EmailShare = nil
	}
	if data[0] < entrySchema19 {
		// Nor does a binary of the eighteenth see the commands of
		// backups.
		e.Backup = nil
	}
	if data[0] < entrySchema20 {
		// Nor does a binary of the nineteenth see the throttling
		// settings.
		e.PutThrottleSettings = nil
	}
	set := 0
	for _, present := range []bool{
		e.CreateBucket != nil, e.DeleteBucket != nil, e.PutObject != nil, e.DeleteObject != nil, e.SetRoot != nil, e.SetTopology != nil,
		e.SetNode != nil, e.RemoveNode != nil, e.IAM != nil, e.SetVersioning != nil, e.DeleteVersion != nil,
		e.SetBucketLock != nil, e.SetRetention != nil, e.SetLegalHold != nil,
		e.CreateUpload != nil, e.PutPart != nil, e.CompleteUpload != nil, e.AbortUpload != nil,
		e.SetBucketConfig != nil, e.SetTags != nil,
		e.AddReads != nil, e.PutSubBucket != nil, e.DeleteSubBucket != nil, e.PutTagDefinition != nil, e.DeleteTagDefinition != nil,
		e.SetBucketQuota != nil, e.WalkBucketUsage != nil, e.PutTarget != nil, e.DeleteTarget != nil,
		e.AckOutbox != nil, e.SetBucketReplica != nil, e.PutResync != nil,
		e.RevokeNode != nil, e.Activity != nil, e.PutSubBucketSettings != nil, e.PutUploadSettings != nil,
		e.ClaimTransformNumbers != nil, e.SweepTransformNumbers != nil, e.EmailShare != nil, e.Backup != nil,
		e.PutThrottleSettings != nil,
	} {
		if present {
			set++
		}
	}
	ok := set == 1
	switch e.Type {
	case cmdCreateBucket:
		ok = ok && e.CreateBucket != nil
	case cmdDeleteBucket:
		ok = ok && e.DeleteBucket != nil
	case cmdPutObject:
		// The condition of a put is of schema 11 (ADR-0043): a binary of
		// the tenth would put without it. (The kind of configuration and
		// the cursor of schema 11 are refused where they are applied, as
		// that binary refuses a kind and a target it does not know.)
		ok = ok && e.PutObject != nil && (!e.PutObject.IfAbsent || data[0] >= entrySchema11) &&
			(e.PutObject.Fence == nil || data[0] >= entrySchema19)
	case cmdDeleteObject:
		ok = ok && e.DeleteObject != nil
	case cmdSetRoot:
		ok = ok && e.SetRoot != nil
	case cmdSetTopology:
		ok = ok && e.SetTopology != nil
	case cmdSetNode:
		ok = ok && e.SetNode != nil
	case cmdRemoveNode:
		ok = ok && e.RemoveNode != nil
	case cmdSetVersioning:
		ok = ok && e.SetVersioning != nil && data[0] >= entrySchemaTimed
	case cmdDeleteVersion:
		ok = ok && e.DeleteVersion != nil && data[0] >= entrySchemaTimed
	case cmdSetBucketLock:
		ok = ok && e.SetBucketLock != nil && data[0] >= entrySchemaTimed
	case cmdSetRetention:
		ok = ok && e.SetRetention != nil && data[0] >= entrySchemaTimed
	case cmdSetLegalHold:
		ok = ok && e.SetLegalHold != nil && data[0] >= entrySchemaTimed
	case cmdCreateUpload:
		ok = ok && e.CreateUpload != nil && data[0] >= entrySchemaTimed
	case cmdPutPart:
		ok = ok && e.PutPart != nil && data[0] >= entrySchemaTimed
	case cmdCompleteUpload:
		ok = ok && e.CompleteUpload != nil && data[0] >= entrySchemaTimed
	case cmdAbortUpload:
		ok = ok && e.AbortUpload != nil && data[0] >= entrySchemaTimed
	case cmdSetBucketConfig:
		ok = ok && e.SetBucketConfig != nil && data[0] >= entrySchemaTimed
	case cmdSetTags:
		ok = ok && e.SetTags != nil && data[0] >= entrySchemaTimed
	case cmdAddReads:
		ok = ok && e.AddReads != nil && data[0] >= entrySchema3
	case cmdPutSubBucket:
		ok = ok && e.PutSubBucket != nil && data[0] >= entrySchema3 && (!e.PutSubBucket.Create || data[0] >= entrySchema8)
	case cmdDeleteSubBucket:
		ok = ok && e.DeleteSubBucket != nil && data[0] >= entrySchema3 && (!e.DeleteSubBucket.NoPolicy || data[0] >= entrySchema8)
	case cmdPutTagDefinition:
		ok = ok && e.PutTagDefinition != nil && data[0] >= entrySchema3
	case cmdDeleteTagDefinition:
		ok = ok && e.DeleteTagDefinition != nil && data[0] >= entrySchema3
	case cmdSetBucketQuota:
		ok = ok && e.SetBucketQuota != nil && data[0] >= entrySchema5
	case cmdWalkBucketUsage:
		ok = ok && e.WalkBucketUsage != nil && data[0] >= entrySchema5
	case cmdPutTarget:
		// What a change was made from is of schema 8 (PLAN 8.0.13a).
		ok = ok && e.PutTarget != nil && data[0] >= entrySchema5 && (e.PutTarget.Read == nil || data[0] >= entrySchema8)
	case cmdDeleteTarget:
		ok = ok && e.DeleteTarget != nil && data[0] >= entrySchema5
	case cmdAckOutbox:
		// A delivery report is of schema 18 (ADR-0057): a binary of the
		// seventeenth would drop it, and its trail would part from the
		// others.
		ok = ok && e.AckOutbox != nil && data[0] >= entrySchema5 && (e.AckOutbox.Report == nil || data[0] >= entrySchema18)
	case cmdSetBucketReplica:
		ok = ok && e.SetBucketReplica != nil && data[0] >= entrySchema5
	case cmdPutResync:
		ok = ok && e.PutResync != nil && data[0] >= entrySchema5
	case cmdRevokeNode:
		ok = ok && e.RevokeNode != nil && data[0] >= entrySchema6
	case cmdCreateActivity, cmdClaimActivity, cmdProgressActivity, cmdCancelActivity, cmdEndActivity:
		ok = ok && e.Activity != nil && data[0] >= entrySchema10
	case cmdPutSubBucketSettings:
		ok = ok && e.PutSubBucketSettings != nil && data[0] >= entrySchema12
	case cmdPutUploadSettings:
		ok = ok && e.PutUploadSettings != nil && data[0] >= entrySchema13
	case cmdClaimTransformNumbers:
		ok = ok && e.ClaimTransformNumbers != nil && data[0] >= entrySchema15
	case cmdSweepTransformNumbers:
		ok = ok && e.SweepTransformNumbers != nil && data[0] >= entrySchema15
	case cmdPutSharingSettings, cmdIssueShareCode, cmdFailShareCode, cmdCreateShare, cmdPackShare, cmdShareSent, cmdShareFailed,
		cmdFailShareOTP, cmdClaimShare, cmdRenewShareClaim, cmdCompleteShare, cmdRevokeShare, cmdVoidShare, cmdExpireShares, cmdPurgeShares:
		// Settings kept only while none are stored are of schema 17
		// (ADR-0053): a binary of the sixteenth would replace them.
		ok = ok && e.EmailShare != nil && data[0] >= entrySchema16 && shareCmdFits(e.Type, *e.EmailShare) &&
			(!e.EmailShare.IfNone || e.Type == cmdPutSharingSettings && data[0] >= entrySchema17)
	case cmdPutBackupDest, cmdDeleteBackupDest, cmdSweepBackupDest, cmdUnsweepBackupDest, cmdPutBackupPlan, cmdDeleteBackupPlan, cmdStartBackup, cmdClaimBackup,
		cmdProgressBackup, cmdCompleteBackup, cmdFailBackup, cmdCancelBackup, cmdVerifiedBackup, cmdPrunedBackup, cmdClearedTombstones,
		cmdStartRestore, cmdClaimRestore, cmdProgressRestore, cmdEndRestore, cmdCancelRestore, cmdRestoreVersion, cmdImportedBackup:
		ok = ok && e.Backup != nil && data[0] >= entrySchema19 && backupCmdFits(e.Type, *e.Backup)
	case cmdPutThrottleSettings:
		ok = ok && e.PutThrottleSettings != nil && data[0] >= entrySchema20
	default:
		if !isIAMCommand(e.Type) {
			return entry{}, fmt.Errorf("%w: metadata command %q", domain.ErrUnsupportedFormat, e.Type)
		}
		// A user's upload limit is of schema 13 (ADR-0046): a binary of
		// the twelfth would drop it, and its replica would part from the
		// others.
		// The time of a sign-in is of schema 14 (ADR-0047), and only a
		// session.put carries one: a binary of the thirteenth would drop
		// it.
		// A user's sharing limits are of schema 17 (ADR-0053), for the
		// same reason.
		ok = ok && e.IAM != nil && iamPayloadFits(e.Type, *e.IAM) && (data[0] >= entrySchema7 || !ofSchema7(e)) &&
			(data[0] >= entrySchema13 || !ofSchema13(e)) && (data[0] >= entrySchema17 || !ofSchema17(e)) &&
			(e.IAM.SignedInAt.IsZero() || e.Type == cmdPutSession && data[0] >= entrySchema14)
	}
	if !ok {
		return entry{}, fmt.Errorf("%w: metadata command %q does not match its payload", domain.ErrUnsupportedFormat, e.Type)
	}
	return e, nil
}

func bucketToRecord(b bucket.Bucket) *bucketRecord {
	record := &bucketRecord{
		Name: b.Name, CreatedAt: b.CreatedAt.UTC(), Versioning: string(b.Versioning), ObjectLock: b.ObjectLock, CreatedBy: b.CreatedBy,
	}
	if d := b.DefaultRetention; d != nil {
		record.DefaultRetention = &retentionRule{Mode: string(d.Mode), Days: d.Days, Years: d.Years}
	}
	return record
}

func (r bucketRecord) toDomain() bucket.Bucket {
	b := bucket.Bucket{
		Name: r.Name, CreatedAt: r.CreatedAt, Versioning: bucket.Versioning(r.Versioning), ObjectLock: r.ObjectLock, CreatedBy: r.CreatedBy,
		QuotaBytes: r.QuotaBytes, ReplicaFrom: r.ReplicaFrom,
	}
	if d := r.DefaultRetention; d != nil {
		b.DefaultRetention = &bucket.DefaultRetention{Mode: object.RetentionMode(d.Mode), Days: d.Days, Years: d.Years}
	}
	return b
}

func versionToRecord(v object.Version) *versionRecord {
	shards := make([]shardRecord, len(v.Layout.Shards))
	for i, s := range v.Layout.Shards {
		shards[i] = shardRecord{DriveID: s.DriveID, Size: s.Size}
	}
	return &versionRecord{
		Bucket:             v.Bucket,
		Key:                v.Key,
		VersionID:          v.VersionID.String(),
		DataID:             v.DataID.String(),
		Size:               v.Size,
		ETag:               v.ETag,
		ModifiedAt:         v.ModifiedAt.UTC(),
		Versioned:          v.Versioned,
		Seq:                v.Seq,
		DeleteMarker:       v.DeleteMarker,
		Lock:               lockToRecord(v.Lock),
		Parts:              v.Parts,
		Tags:               v.Tags,
		CreatedBy:          v.CreatedBy,
		Replica:            replicaToRecord(v.Replica),
		IfAbsent:           v.IfAbsent,
		Fence:              fenceToRecord(v.Fence),
		ContentType:        v.ContentType,
		ContentEncoding:    v.ContentEncoding,
		ContentDisposition: v.ContentDisposition,
		ContentLanguage:    v.ContentLanguage,
		CacheControl:       v.CacheControl,
		UserMetadata:       v.UserMetadata,
		Encryption:         encryptionToRecord(v.Encryption),
		Layout: layoutRecord{
			DataShards:   v.Layout.DataShards,
			ParityShards: v.Layout.ParityShards,
			StripeSize:   v.Layout.StripeSize,
			StoredSize:   v.Layout.StoredSize,
			Shards:       shards,
		},
	}
}

func (r versionRecord) toDomain() (object.Version, error) {
	versionID, err := object.ParseID(r.VersionID)
	if err != nil {
		return object.Version{}, fmt.Errorf("version ID: %w", err)
	}
	dataID, err := object.ParseID(r.DataID)
	if err != nil {
		return object.Version{}, fmt.Errorf("data ID: %w", err)
	}
	shards := make([]object.ShardLocation, len(r.Layout.Shards))
	for i, s := range r.Layout.Shards {
		shards[i] = object.ShardLocation{DriveID: s.DriveID, Size: s.Size}
	}
	return object.Version{
		Bucket:             r.Bucket,
		Key:                r.Key,
		VersionID:          versionID,
		Versioned:          r.Versioned,
		Seq:                r.Seq,
		DeleteMarker:       r.DeleteMarker,
		Lock:               r.Lock.toDomain(),
		Parts:              r.Parts,
		Tags:               r.Tags,
		CreatedBy:          r.CreatedBy,
		Replication:        object.ReplicationStatus(r.Replication),
		DataID:             dataID,
		Size:               r.Size,
		ETag:               r.ETag,
		ModifiedAt:         r.ModifiedAt,
		ContentType:        r.ContentType,
		ContentEncoding:    r.ContentEncoding,
		ContentDisposition: r.ContentDisposition,
		ContentLanguage:    r.ContentLanguage,
		CacheControl:       r.CacheControl,
		UserMetadata:       r.UserMetadata,
		Encryption:         r.Encryption.toDomain(),
		Layout: object.Layout{
			DataShards:   r.Layout.DataShards,
			ParityShards: r.Layout.ParityShards,
			StripeSize:   r.Layout.StripeSize,
			StoredSize:   r.Layout.StoredSize,
			Shards:       shards,
		},
	}, nil
}

func rootToRecord(c iam.RootCredential) *rootRecord {
	return &rootRecord{
		AccessKeyID: c.AccessKeyID,
		KMSKeyID:    c.Secret.KMSKeyID,
		WrappedKey:  c.Secret.WrappedKey,
		Nonce:       c.Secret.Nonce,
		Ciphertext:  c.Secret.Ciphertext,
		CreatedAt:   c.CreatedAt.UTC(),
	}
}

func (r rootRecord) toDomain() iam.RootCredential {
	return iam.RootCredential{
		AccessKeyID: r.AccessKeyID,
		Secret: iam.SealedSecret{
			KMSKeyID: r.KMSKeyID, WrappedKey: r.WrappedKey, Nonce: r.Nonce, Ciphertext: r.Ciphertext,
		},
		CreatedAt: r.CreatedAt,
	}
}

// wireResult is the state machine's answer to an entry as it travels from the
// leader back to the node that proposed it.
type wireResult struct {
	// Codes and Message describe a refusal: the entry was applied and
	// changed nothing. Both are empty when it took effect.
	Codes    []string       `json:"codes,omitempty"`
	Message  string         `json:"message,omitempty"`
	Previous *versionRecord `json:"previous,omitempty"`
	// Stored is the version a put committed, and Marker the delete marker
	// a delete made (schema 2).
	Stored *versionRecord `json:"stored,omitempty"`
	Marker *versionRecord `json:"marker,omitempty"`
	// Parts are parts of an upload that the entry removed.
	Parts []partRecord `json:"parts,omitempty"`
	// Usage is the usage record of a bucket after an entry of the walk
	// through it, as it is stored, and Drift that the entry ended a
	// recount which found other totals than were kept (schema 5).
	Usage []byte `json:"usage,omitempty"`
	Drift bool   `json:"drift,omitempty"`
	// Activity is the record a command of schema 10 left (ADR-0041).
	Activity json.RawMessage `json:"activity,omitempty"`
	// Unrelated counts the results of an acknowledgement that were not its
	// target's to give and changed nothing (schema 5); left out when none.
	Unrelated int `json:"unrelated,omitempty"`
	// Numbers are the numbers a claim gave, in the order of its claims,
	// and More that a sweep left rows of numbers to sweep (schema 15).
	Numbers []uint64 `json:"numbers,omitempty"`
	More    bool     `json:"more,omitempty"`
	// EmailShare is what a command of schema 16 answered: the code or the
	// share it left, the shares an expiry ended, the records a purge
	// removed.
	EmailShare *shareAnswer `json:"email_share,omitempty"`
	// Backup is the record a command of schema 19 left: a destination, a
	// plan, a run or a restore.
	Backup *backupAnswer `json:"backup,omitempty"`
}

func encodeResult(r applyResult) ([]byte, error) {
	w := wireResult{
		Previous: r.previous, Stored: r.stored, Marker: r.marker, Parts: r.parts, Usage: r.usage, Drift: r.drift, Unrelated: r.unrelated,
		Activity: r.activity, Numbers: r.numbers, More: r.more, EmailShare: r.emailShare, Backup: r.backup,
	}
	if r.err != nil {
		w.Codes, w.Message = domain.Codes(r.err), r.err.Error()
		if len(w.Codes) == 0 {
			// A refusal must stay a refusal on the other side.
			w.Codes = []string{"invalid_argument"}
		}
	}
	return json.Marshal(w)
}

func decodeResult(data []byte) (applyResult, error) {
	var w wireResult
	if err := json.Unmarshal(data, &w); err != nil {
		return applyResult{}, fmt.Errorf("malformed answer from the metadata leader: %w", err)
	}
	r := applyResult{
		previous: w.Previous, stored: w.Stored, marker: w.Marker, parts: w.Parts, usage: w.Usage, drift: w.Drift, unrelated: w.Unrelated,
		activity: w.Activity, numbers: w.Numbers, more: w.More, emailShare: w.EmailShare, backup: w.Backup,
	}
	if len(w.Codes) > 0 {
		r.err = domain.FromCodes(w.Codes, w.Message)
	}
	return r, nil
}

// iamPayloadFits reports whether an IAM command carries what its type needs.
// ofSchema7 reports whether an IAM entry says what only schema 7 can: one of
// its commands, or a user with an email address. In an entry that claims an
// older schema it is refused: a binary of that schema would have dropped it.
func ofSchema7(e entry) bool {
	switch e.Type {
	case cmdPutMailSettings, cmdDeleteMailSettings, cmdIssueReset, cmdRedeemReset:
		return true
	}
	c := e.IAM
	return c != nil && (c.Mail != nil || c.Reset != nil || c.Redeem != nil || c.IfMatch != "" || c.KeepPassword ||
		(c.User != nil && (c.User.Email != "" || len(c.User.Policies) > 0)))
}

func iamPayloadFits(kind string, c iamCmd) bool {
	switch kind {
	case cmdPutMailSettings:
		return c.Mail != nil
	case cmdIssueReset:
		return c.Reset != nil
	case cmdRedeemReset:
		return c.Redeem != nil && c.Session != nil
	case cmdPutUser:
		return c.User != nil
	case cmdPutGroup:
		return c.Group != nil
	case cmdPutRole:
		return c.Role != nil
	case cmdPutPolicy:
		return c.Policy != nil
	case cmdCreateKey:
		return c.Key != nil
	case cmdPutSession:
		return c.Session != nil
	case cmdAppendAudit:
		return c.Audit != nil
	case cmdBeginIdem, cmdCompleteIdem:
		return c.Idem != nil && c.Idem.ID != ""
	case cmdDeleteUser, cmdDeleteGroup, cmdDeleteRole, cmdDeletePolicy, cmdDeleteKey, cmdTouchKey, cmdDeleteSession, cmdDeleteIdem:
		return c.Name != ""
	default:
		return true
	}
}

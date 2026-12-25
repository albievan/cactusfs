package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// What a backup's catalogue and its configuration documents hold, as the
// app encodes them (ADR-0058 items 1 and 2). The encodings are of schema
// version 1; a restore reads that version only, and a change is version 2.

// backupDocSchema is the schema version of the bodies of configuration
// documents and of the configuration of a bucket's catalogue entry.
const backupDocSchema = 1

// bucketConfigKinds are the kinds of a bucket's configuration documents a
// backup copies, in the order they are written.
func bucketConfigKinds() []string {
	return []string{
		bucket.ConfigPolicy, bucket.ConfigCORS, bucket.ConfigTagging, bucket.ConfigTagRules, bucket.ConfigLifecycle,
		bucket.ConfigTransformations, bucket.ConfigNotification, bucket.ConfigReplication,
	}
}

// backedUpBucket is the configuration of a bucket as a backup keeps it: the
// bucket's record and its configuration documents by kind.
type backedUpBucket struct {
	Schema           int                      `json:"schema"`
	Name             string                   `json:"name"`
	CreatedAt        time.Time                `json:"created_at"`
	CreatedBy        string                   `json:"created_by,omitempty"`
	Versioning       bucket.Versioning        `json:"versioning"`
	ObjectLock       bool                     `json:"object_lock"`
	DefaultRetention *bucket.DefaultRetention `json:"default_retention,omitempty"`
	QuotaBytes       int64                    `json:"quota_bytes,omitempty"`
	ReplicaFrom      string                   `json:"replica_from,omitempty"`
	Configs          map[string][]byte        `json:"configs,omitempty"`
}

// encodeBucket returns the configuration of a bucket at a cut, encoded.
func encodeBucket(ctx context.Context, cut ports.BackupCut, b bucket.Bucket) ([]byte, error) {
	doc := backedUpBucket{
		Schema: backupDocSchema, Name: b.Name, CreatedAt: b.CreatedAt, CreatedBy: b.CreatedBy, Versioning: b.Versioning,
		ObjectLock: b.ObjectLock, DefaultRetention: b.DefaultRetention, QuotaBytes: b.QuotaBytes, ReplicaFrom: b.ReplicaFrom,
		Configs: map[string][]byte{},
	}
	for _, kind := range bucketConfigKinds() {
		document, err := cut.BucketConfig(ctx, b.Name, kind)
		if err != nil {
			return nil, fmt.Errorf("the configuration of a bucket: %w", err)
		}
		if len(document) > 0 {
			doc.Configs[kind] = document
		}
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if len(data) > repo.MaxBucketConfigBytes {
		return nil, fmt.Errorf("%w: the configuration of a bucket is over %d bytes", repo.ErrInvalid, repo.MaxBucketConfigBytes)
	}
	return data, nil
}

// decodeBucket reads the configuration of a bucket a backup kept.
func decodeBucket(data []byte) (backedUpBucket, error) {
	var doc backedUpBucket
	if err := json.Unmarshal(data, &doc); err != nil {
		return backedUpBucket{}, fmt.Errorf("%w: the configuration of a bucket does not read", repo.ErrCorrupt)
	}
	if doc.Schema != backupDocSchema {
		return backedUpBucket{}, fmt.Errorf("%w: the configuration of a bucket of schema %d", repo.ErrFormat, doc.Schema)
	}
	return doc, nil
}

// Metadata of a version that is not the user's, as a catalogue entry keeps
// it: the headers S3 shows, and who committed it.
const (
	metaContentEncoding    = "content-encoding"
	metaContentDisposition = "content-disposition"
	metaContentLanguage    = "content-language"
	metaCacheControl       = "cache-control"
	metaCreatedBy          = "x-cactusfs-created-by"
	metaUserPrefix         = "x-amz-meta-"
)

// versionEntry returns the catalogue entry of a version at a cut, without
// its chunks. latest says it was the key's current version.
func versionEntry(v object.Version, latest bool) repo.Entry {
	e := repo.Entry{
		Kind: repo.EntryVersion, Bucket: v.Bucket, Key: v.Key, VersionID: v.Ref().String(), DeleteMarker: v.DeleteMarker,
		Latest: latest, ModifiedAt: v.ModifiedAt.UTC(), LegalHold: v.Lock.LegalHold,
	}
	if r := v.Lock.Retention; r != nil {
		e.LockMode, e.RetainUntil = strings.ToUpper(string(r.Mode)), r.Until.UTC()
	}
	if len(v.Tags) > 0 {
		e.Tags = maps.Clone(v.Tags)
	}
	meta := map[string]string{}
	for name, value := range map[string]string{
		metaContentEncoding: v.ContentEncoding, metaContentDisposition: v.ContentDisposition,
		metaContentLanguage: v.ContentLanguage, metaCacheControl: v.CacheControl, metaCreatedBy: v.CreatedBy,
	} {
		if value != "" {
			meta[name] = value
		}
	}
	for name, value := range v.UserMetadata {
		meta[metaUserPrefix+name] = value
	}
	if len(meta) > 0 {
		e.Metadata = meta
	}
	if !v.DeleteMarker {
		e.Size, e.ETag, e.ContentType, e.DataID = v.Size, v.ETag, v.ContentType, v.DataID.String()
	}
	return e
}

// versionOf returns the version a catalogue entry describes, as it was,
// without its data: its ID, time, ETag, metadata, tags and lock. seq is
// the sequence it is restored at.
func versionOf(e repo.Entry, seq uint64) (object.Version, error) {
	v := object.Version{
		Bucket: e.Bucket, Key: e.Key, DeleteMarker: e.DeleteMarker, ModifiedAt: e.ModifiedAt.UTC(), Seq: seq,
		Size: e.Size, ETag: e.ETag, ContentType: e.ContentType, Lock: object.Lock{LegalHold: e.LegalHold},
	}
	ref, err := object.ParseVersionRef(e.VersionID)
	if err != nil {
		return object.Version{}, fmt.Errorf("%w: a version ID of the catalogue", repo.ErrCorrupt)
	}
	v.Versioned, v.VersionID = !ref.Null, ref.ID
	if e.LockMode != "" {
		v.Lock.Retention = &object.Retention{Mode: object.RetentionMode(strings.ToUpper(e.LockMode)), Until: e.RetainUntil.UTC()}
	}
	if len(e.Tags) > 0 {
		v.Tags = maps.Clone(e.Tags)
	}
	for name, value := range e.Metadata {
		switch name {
		case metaContentEncoding:
			v.ContentEncoding = value
		case metaContentDisposition:
			v.ContentDisposition = value
		case metaContentLanguage:
			v.ContentLanguage = value
		case metaCacheControl:
			v.CacheControl = value
		case metaCreatedBy:
			v.CreatedBy = value
		default:
			if user, ok := strings.CutPrefix(name, metaUserPrefix); ok {
				if v.UserMetadata == nil {
					v.UserMetadata = map[string]string{}
				}
				v.UserMetadata[user] = value
			}
		}
	}
	return v, nil
}

// configDocuments returns the configuration documents of a backup, all
// read from the copy of the state at the cut: the buckets' configuration,
// then users, API keys, groups, roles, policies and targets (ADR-0058
// item 2). API keys are kept without their secrets and targets without
// theirs (question 149b); users with their password hashes, which the
// configuration repository's keys seal. Each body is a document of schema
// backupDocSchema with explicit JSON names, so that a change of a domain
// type does not change what a backup holds.
func configDocuments(ctx context.Context, cut ports.BackupCut) ([]repo.ConfigDocument, ports.CutConfig, error) {
	var docs []repo.ConfigDocument
	add := func(section backup.ConfigSection, name string, v any) error {
		body, err := json.Marshal(v)
		if err != nil {
			return err
		}
		docs = append(docs, repo.ConfigDocument{Section: section, Name: name, Schema: backupDocSchema, Body: body})
		return nil
	}
	buckets, err := cut.Buckets(ctx)
	if err != nil {
		return nil, ports.CutConfig{}, err
	}
	for _, b := range buckets {
		body, err := encodeBucket(ctx, cut, b)
		if err != nil {
			return nil, ports.CutConfig{}, err
		}
		docs = append(docs, repo.ConfigDocument{Section: backup.SectionBuckets, Name: "bucket/" + b.Name, Schema: backupDocSchema, Body: body})
	}
	conf, err := cut.Config(ctx)
	if err != nil {
		return nil, ports.CutConfig{}, err
	}
	var errs []error
	for _, u := range conf.Users {
		errs = append(errs, add(backup.SectionIAM, "user/"+u.Name, backedUpUser{
			Schema: backupDocSchema, Name: u.Name, Groups: u.Groups, Roles: u.Roles, Policies: u.Policies, Disabled: u.Disabled,
			PasswordHash: u.PasswordHash, Email: u.Email, MaxUploadBytes: u.MaxUploadBytes, MaxShareBytes: u.MaxShareBytes,
			MaxSharesPerDay: u.MaxSharesPerDay, CreatedAt: u.CreatedAt,
		}))
	}
	for _, k := range conf.Keys {
		errs = append(errs, add(backup.SectionIAM, "key/"+k.AccessKeyID, backedUpKey{
			Schema: backupDocSchema, AccessKeyID: k.AccessKeyID, Owner: k.Owner, Description: k.Description,
			InlinePolicy: k.InlinePolicy, ExpiresAt: k.ExpiresAt, CreatedAt: k.CreatedAt,
		}))
	}
	for _, g := range conf.Groups {
		errs = append(errs, add(backup.SectionIAM, "group/"+g.Name, backedUpGroup{Schema: backupDocSchema, Name: g.Name, Roles: g.Roles, CreatedAt: g.CreatedAt}))
	}
	for _, r := range conf.Roles {
		errs = append(errs, add(backup.SectionIAM, "role/"+r.Name, backedUpRole{Schema: backupDocSchema, Name: r.Name, Policies: r.Policies, CreatedAt: r.CreatedAt}))
	}
	for _, p := range conf.Policies {
		errs = append(errs, add(backup.SectionIAM, "policy/"+p.Name, backedUpPolicy{Schema: backupDocSchema, Name: p.Name, Document: p.Document, CreatedAt: p.CreatedAt}))
	}
	for _, t := range conf.Targets {
		errs = append(errs, add(backup.SectionTargets, "target/"+t.Name, backedUpTarget{
			Schema: backupDocSchema, Name: t.Name, Kind: string(t.Kind), Endpoint: t.Endpoint, Region: t.Region, Subject: t.Subject,
			CAPEM: t.CAPEM, Buckets: t.Buckets, Audit: t.Audit, AuthMode: string(t.Auth.Mode), AuthID: t.Auth.ID, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
			NeedsSecret: len(t.Secret.Ciphertext) > 0 || len(t.SignKey.Ciphertext) > 0 || t.PathSet(),
		}))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, ports.CutConfig{}, err
	}
	return docs, conf, nil
}

// The documents of a configuration backup, schema backupDocSchema. None
// holds a secret but a user's password hash.
type (
	backedUpUser struct {
		Schema          int       `json:"schema"`
		Name            string    `json:"name"`
		Groups          []string  `json:"groups,omitempty"`
		Roles           []string  `json:"roles,omitempty"`
		Policies        []string  `json:"policies,omitempty"`
		Disabled        bool      `json:"disabled,omitempty"`
		PasswordHash    string    `json:"password_hash,omitempty"`
		Email           string    `json:"email,omitempty"`
		MaxUploadBytes  int64     `json:"max_upload_bytes,omitempty"`
		MaxShareBytes   int64     `json:"max_share_bytes,omitempty"`
		MaxSharesPerDay int       `json:"max_shares_per_day,omitempty"`
		CreatedAt       time.Time `json:"created_at"`
	}
	backedUpKey struct {
		Schema       int           `json:"schema"`
		AccessKeyID  string        `json:"access_key_id"`
		Owner        string        `json:"owner"`
		Description  string        `json:"description,omitempty"`
		InlinePolicy *iam.Document `json:"inline_policy,omitempty"`
		ExpiresAt    time.Time     `json:"expires_at,omitzero"`
		CreatedAt    time.Time     `json:"created_at"`
	}
	backedUpGroup struct {
		Schema    int       `json:"schema"`
		Name      string    `json:"name"`
		Roles     []string  `json:"roles,omitempty"`
		CreatedAt time.Time `json:"created_at"`
	}
	backedUpRole struct {
		Schema    int       `json:"schema"`
		Name      string    `json:"name"`
		Policies  []string  `json:"policies,omitempty"`
		CreatedAt time.Time `json:"created_at"`
	}
	backedUpPolicy struct {
		Schema    int          `json:"schema"`
		Name      string       `json:"name"`
		Document  iam.Document `json:"document"`
		CreatedAt time.Time    `json:"created_at"`
	}
	backedUpTarget struct {
		Schema    int       `json:"schema"`
		Name      string    `json:"name"`
		Kind      string    `json:"kind"`
		Endpoint  string    `json:"endpoint,omitempty"`
		Region    string    `json:"region,omitempty"`
		Subject   string    `json:"subject,omitempty"`
		CAPEM     []byte    `json:"ca_pem,omitempty"`
		Buckets   []string  `json:"buckets,omitempty"`
		Audit     bool      `json:"audit,omitempty"`
		AuthMode  string    `json:"auth_mode,omitempty"`
		AuthID    string    `json:"auth_id,omitempty"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		// NeedsSecret says the target had a secret, a signing key or a
		// sealed path, none of which a backup keeps: a restore leaves it
		// to be defined again.
		NeedsSecret bool `json:"needs_secret,omitempty"`
	}
)

// auditHeadOf returns the audit head of a cut as a manifest records it:
// a hash of another form than a SHA-256 in hex leaves it zero, and the
// sequence alone says how far the trail reached.
func auditHeadOf(conf ports.CutConfig) (uint64, repo.ID) {
	head, err := repo.ParseID(conf.AuditHash)
	if err != nil {
		head = repo.ID{}
	}
	return conf.AuditSequence, head
}

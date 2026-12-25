package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// ConfigRestoreStores are what a configuration restore reads and writes:
// the deployment's IAM, targets, buckets and their quotas. One that is nil
// leaves its section unrestored: what it holds is held back. Hasher tells
// a password hash that verifies as the default password of ADR-0014; nil
// restores no password hash at all.
type ConfigRestoreStores struct {
	IAM     ports.IAMStore
	Targets ports.TargetStore
	Buckets ports.BucketStore
	Quotas  ports.BucketUsageStore
	Hasher  ports.PasswordHasher
}

// RestoreAction is what a configuration restore does with one entity.
type RestoreAction string

// The actions of a configuration restore (ADR-0058 item 12). A restore
// only ever creates: an entity the deployment has is left as it is, so it
// never takes away anyone's access - the caller's included - and never
// puts the default admin back over an existing one.
const (
	// RestoreCreate creates the entity as the backup holds it.
	RestoreCreate RestoreAction = "create"
	// RestoreExists leaves an entity the deployment has.
	RestoreExists RestoreAction = "exists"
	// RestoreHeldBack leaves out an entity the backup cannot bring back
	// whole: Reason says why.
	RestoreHeldBack RestoreAction = "held_back"
)

// Why a configuration restore holds an entity back, or what it changed of
// one it creates.
const (
	// ReasonSecretNotKept: an API key's secret, or a target's secret,
	// signing key or path, is never in a backup (question 149b). The key
	// is issued again; the target defined again.
	ReasonSecretNotKept = "secret_not_kept"
	// ReasonNoStore: this deployment was given nothing to restore it into.
	ReasonNoStore = "no_store"
	// ReasonDisabled: the lifecycle, transformation and replication
	// rules of a bucket come back disabled, and its notification rules
	// are held back - they have no switch, and name targets whose secrets
	// are not kept (question 161).
	ReasonDisabled = "rules_disabled_notifications_held_back"
	// ReasonUnknownSection: a document of a section this release does not
	// restore.
	ReasonUnknownSection = "unknown_section"
	// ReasonDefaultAdmin: the default console user of ADR-0014 is never
	// made again once it is gone - not by a restore either.
	ReasonDefaultAdmin = "default_admin"
	// ReasonDefaultPassword: a user whose password hash verifies as the
	// default password of ADR-0014 is created without a password.
	ReasonDefaultPassword = "default_password"
	// ReasonBoundedSignIn: a principal narrowed by a policy of its own
	// restores no password hash and no email address, as it sets none.
	ReasonBoundedSignIn = "bounded_sign_in"
	// ReasonInvalid: the use case that makes such an entity would refuse
	// it as the backup holds it.
	ReasonInvalid = "invalid"
	// ReasonSubBucketScope: a target scoped to a sub-bucket, which a
	// restore does not make.
	ReasonSubBucketScope = "sub_bucket_scope"
	// ReasonReplicationHeldBack: as ReasonDisabled, and the bucket's
	// replication document is held back too - its target is neither in
	// the deployment nor made by the restore.
	ReasonReplicationHeldBack = "rules_disabled_replication_held_back"
	// ReasonResumed: a bucket an earlier holder of the restore made, and
	// stopped before its settings, is given them. Only its audit records
	// say it: a plan is made before a restore runs.
	ReasonResumed = "resumed"
)

// RestoreChange is one entity of a configuration restore and what the
// restore does, or would do, with it.
type RestoreChange struct {
	Section backup.ConfigSection
	// Name is the document's: "user/alice", "bucket/photos".
	Name   string
	Action RestoreAction
	// Reason says why an entity is held back, or what was changed of one
	// that is created.
	Reason string
}

// configAudit is how an entity a configuration restore creates is audited:
// record makes the record of one change of the initiator's, with what the
// use case that makes the change records and what the restore adds - the
// restore, the backup, the entity, what was changed of it - and succeeded
// writes one that no entry of the store carries.
type configAudit struct {
	record    func(action iam.Action, resource iam.Resource, details map[string]string) audit.Record
	succeeded func(ctx context.Context, record audit.Record)
	// now is when the entity is made: its time of creation.
	now time.Time
	// owner is the initiator as rules they set name their owner.
	owner func() (activity.Initiator, error)
	// mark records how far the making of a bucket has come, in the
	// restore's cursor (bucketCreated, a bucketStepKey, bucketSettled).
	mark func(ctx context.Context, step string) error
}

// How far a restore came with the bucket of its cursor, as the cursor's
// Key says: "" while it is about to be made - by the restore or, as far
// as the restore knows, by anyone - bucketCreated once the restore made
// it, "created/NN-<setting>" once each of its settings was set
// (bucketStepKey), bucketSettled once all were or the attempt ended. Only
// a bucket of bucketCreated or one of its steps is taken up again, from
// the step after (resumeBucket): one the restore did not make is never
// touched, and a finished one never again.
const (
	bucketCreated = "created"
	bucketSettled = "settled"
)

// configItem is a change with what it creates.
type configItem struct {
	RestoreChange
	apply func(ctx context.Context, a configAudit) error
	// asks are the requests the initiator must be allowed for it.
	asks []iam.Request
	// denied, when not nil, is a request the restore refuses the initiator
	// for this entity, held back: audited as a denial when it runs.
	denied *iam.Request
	// bucket is how a bucket is made, for a bucket document.
	bucket *bucketPlan
}

// configOrder is the order entities are created in: what is named before
// what names it.
func configOrder(name string) int {
	for i, prefix := range []string{"policy/", "role/", "group/", "user/", "key/", "target/", "bucket/"} {
		if strings.HasPrefix(name, prefix) {
			return i
		}
	}
	return 7
}

// planConfig reads the documents of a configuration backup a request
// selects and returns, in the order they are created, what restoring each
// would do in the deployment now.
func planConfig(ctx context.Context, stores ConfigRestoreStores, o *openedRepo, m repo.Manifest, q backup.RestoreRequest, p iam.Principal) ([]configItem, error) {
	sections := map[backup.ConfigSection]bool{}
	for _, s := range q.Sections {
		sections[s] = true
	}
	buckets := map[string]bool{}
	for _, s := range q.Selections {
		buckets[s.Bucket] = true
	}
	var items []configItem
	for _, ref := range m.Configs {
		if !sections[ref.Section] {
			continue
		}
		if ref.Section == backup.SectionBuckets && len(buckets) > 0 && !buckets[bucketOfDocument(ref.Name)] {
			continue
		}
		sealed, err := o.getSealed(ctx, repo.ClassConfig, ref.Ref)
		if err != nil {
			return nil, err
		}
		doc, err := o.keys.OpenConfig(ref, sealed)
		if err != nil {
			return nil, err
		}
		item, err := planDocument(ctx, stores, doc, p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref.Name, err)
		}
		items = append(items, item)
	}
	sortConfigItems(items)
	made := map[string]bool{}
	for _, it := range items {
		if it.Section == backup.SectionTargets && it.Action == RestoreCreate {
			made[strings.TrimPrefix(it.Name, "target/")] = true
		}
	}
	for i := range items {
		if err := settleReplication(ctx, stores, &items[i], made, p); err != nil {
			return nil, fmt.Errorf("%s: %w", items[i].Name, err)
		}
	}
	return items, nil
}

// sortConfigItems orders items as they are created: by configOrder, then
// by name - so the buckets are made in the order of their names, which the
// cursor of a restore that is taken up again relies on.
func sortConfigItems(items []configItem) {
	slices.SortStableFunc(items, func(a, b configItem) int {
		if c := configOrder(a.Name) - configOrder(b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// decodeDoc reads a document of schema backupDocSchema into v.
func decodeDoc(body []byte, v any, schema func() int) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%w: a configuration document does not read", repo.ErrCorrupt)
	}
	if schema() != backupDocSchema {
		return fmt.Errorf("%w: a configuration document of schema %d", repo.ErrFormat, schema())
	}
	return nil
}

// present reports whether a read found the entity: not found is no error.
func present(err error) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, domain.ErrEntityNotFound), errors.Is(err, domain.ErrBucketNotFound):
		return false, nil
	}
	return false, err
}

func adminAsk(p iam.Principal, action iam.Action, resource string) iam.Request {
	return iam.Request{Principal: p, Action: action, Resource: iam.Resource{Admin: resource}}
}

// planDocument decides what restoring one document does. Every entity is
// judged by the checks of the use case that makes one - IAMService,
// TargetService, BucketService - before it is planned: one they would
// refuse is held back (ReasonInvalid), never written past them.
func planDocument(ctx context.Context, stores ConfigRestoreStores, doc repo.ConfigDocument, p iam.Principal) (configItem, error) {
	item := configItem{RestoreChange: RestoreChange{Section: doc.Section, Name: doc.Name, Action: RestoreCreate}}
	kind, _, _ := strings.Cut(doc.Name, "/")
	if (doc.Section == backup.SectionIAM && stores.IAM == nil) || (doc.Section == backup.SectionTargets && stores.Targets == nil) ||
		(doc.Section == backup.SectionBuckets && stores.Buckets == nil) {
		return heldBack(item, ReasonNoStore), nil
	}
	switch {
	case doc.Section == backup.SectionIAM && kind == "key":
		// No secret, so no key: it is issued again by its owner.
		return heldBack(item, ReasonSecretNotKept), nil
	case doc.Section == backup.SectionIAM && kind == "policy":
		return planPolicy(ctx, stores, item, doc, p)
	case doc.Section == backup.SectionIAM && kind == "role":
		var d backedUpRole
		if err := decodeDoc(doc.Body, &d, func() int { return d.Schema }); err != nil {
			return item, err
		}
		_, err := stores.IAM.GetRole(ctx, d.Name)
		details := withBackedUpTime(map[string]string{"change": change(true), "policies": strings.Join(d.Policies, ",")}, d.CreatedAt)
		return iamItem(item, err, adminAsk(p, iam.ActionPutRole, "role/"+d.Name), details, func(ctx context.Context, record audit.Record, now time.Time) error {
			return stores.IAM.PutRole(ctx, iam.Role{Name: d.Name, Policies: d.Policies, CreatedAt: now}, true, record)
		})
	case doc.Section == backup.SectionIAM && kind == "group":
		var d backedUpGroup
		if err := decodeDoc(doc.Body, &d, func() int { return d.Schema }); err != nil {
			return item, err
		}
		_, err := stores.IAM.GetGroup(ctx, d.Name)
		details := withBackedUpTime(map[string]string{"change": change(true), "roles": strings.Join(d.Roles, ",")}, d.CreatedAt)
		return iamItem(item, err, adminAsk(p, iam.ActionPutGroup, "group/"+d.Name), details, func(ctx context.Context, record audit.Record, now time.Time) error {
			return stores.IAM.PutGroup(ctx, iam.Group{Name: d.Name, Roles: d.Roles, CreatedAt: now}, true, record)
		})
	case doc.Section == backup.SectionIAM && kind == "user":
		return planUser(ctx, stores, item, doc, p)
	case doc.Section == backup.SectionTargets && kind == "target":
		return planTarget(ctx, stores, item, doc, p)
	case doc.Section == backup.SectionBuckets && kind == "bucket":
		return planBucket(ctx, stores, item, doc, p)
	}
	return heldBack(item, ReasonUnknownSection), nil
}

// withBackedUpTime adds to the details of a record when the entity was made
// in the deployment that was backed up. The entity itself is made now: a
// user made again is not the user who was removed (iam.Principal's
// UserCreatedAt), so nothing that user started comes back to life.
func withBackedUpTime(details map[string]string, at time.Time) map[string]string {
	if !at.IsZero() {
		details["backed_up_created_at"] = at.UTC().Format(time.RFC3339)
	}
	return details
}

// heldBack is an item left out, and why.
func heldBack(item configItem, reason string) configItem {
	item.Action, item.Reason = RestoreHeldBack, reason
	return item
}

// createFunc makes one entity of IAM, at now, with its record.
type createFunc func(ctx context.Context, record audit.Record, now time.Time) error

// iamItem completes an item of IAM: one that exists is left, one that
// does not is created under one request, its record saying what the use
// case that makes one says.
func iamItem(item configItem, readErr error, ask iam.Request, details map[string]string, create createFunc) (configItem, error) {
	there, err := present(readErr)
	if err != nil {
		return item, err
	}
	if there {
		item.Action = RestoreExists
		return item, nil
	}
	return createItem(item, ask, details, create), nil
}

// createItem is an item of IAM the deployment lacks, created under one
// request.
func createItem(item configItem, ask iam.Request, details map[string]string, create createFunc) configItem {
	item.asks = []iam.Request{ask}
	item.apply = func(ctx context.Context, a configAudit) error {
		return create(ctx, a.record(ask.Action, ask.Resource, details), a.now)
	}
	return item
}

// planPolicy plans a policy: its document is parsed strictly, as
// IAMService.PutPolicy parses one, and recorded by its hash.
func planPolicy(ctx context.Context, stores ConfigRestoreStores, item configItem, doc repo.ConfigDocument, p iam.Principal) (configItem, error) {
	var d backedUpPolicy
	if err := decodeDoc(doc.Body, &d, func() int { return d.Schema }); err != nil {
		return item, err
	}
	_, readErr := stores.IAM.GetPolicy(ctx, d.Name)
	there, err := present(readErr)
	switch {
	case err != nil:
		return item, err
	case there:
		item.Action = RestoreExists
		return item, nil
	}
	document, err := json.Marshal(d.Document)
	if err != nil {
		return item, fmt.Errorf("%w: a policy document does not read", repo.ErrCorrupt)
	}
	parsed, err := iam.ParsePolicy(document)
	if err != nil {
		return heldBack(item, ReasonInvalid), nil
	}
	digest := sha256.Sum256(document)
	details := withBackedUpTime(map[string]string{"change": change(true), "document_sha256": hex.EncodeToString(digest[:])}, d.CreatedAt)
	return createItem(item, adminAsk(p, iam.ActionPutPolicy, "policy/"+d.Name), details, func(ctx context.Context, record audit.Record, now time.Time) error {
		return stores.IAM.PutPolicy(ctx, iam.Policy{Name: d.Name, Document: parsed, CreatedAt: now}, true, record)
	}), nil
}

// planUser plans a user, judged as IAMService.CreateUser judges a new one
// (checkNewUser), with three exceptions to bringing it back as it was:
//
//   - the default console user of ADR-0014 is never made again once it is
//     gone: absent, it is held back (ReasonDefaultAdmin);
//   - a password hash that verifies as the default password is not
//     restored (ReasonDefaultPassword): the user is created without one;
//   - a principal narrowed by a policy of its own restores no password
//     hash and no email address, as it sets none (narrowsSignIn): such a
//     user is held back (ReasonBoundedSignIn) and the refusal audited.
//
// The user is made now, not when the user backed up was: it is another
// user than one of that name who was removed (withBackedUpTime).
func planUser(ctx context.Context, stores ConfigRestoreStores, item configItem, doc repo.ConfigDocument, p iam.Principal) (configItem, error) {
	var d backedUpUser
	if err := decodeDoc(doc.Body, &d, func() int { return d.Schema }); err != nil {
		return item, err
	}
	_, readErr := stores.IAM.GetUser(ctx, d.Name)
	there, err := present(readErr)
	switch {
	case err != nil:
		return item, err
	case there:
		item.Action = RestoreExists
		return item, nil
	case d.Name == DefaultAdminName:
		return heldBack(item, ReasonDefaultAdmin), nil
	}
	in := UserInput{Name: d.Name, Groups: d.Groups, Roles: d.Roles, Disabled: d.Disabled}
	if d.Policies != nil {
		in.Policies = &d.Policies
	}
	if d.Email != "" {
		in.Email = &d.Email
	}
	if d.MaxUploadBytes != 0 {
		in.MaxUploadBytes = &d.MaxUploadBytes
	}
	if d.MaxShareBytes != 0 {
		in.MaxShareBytes = &d.MaxShareBytes
	}
	if d.MaxSharesPerDay != 0 {
		in.MaxSharesPerDay = &d.MaxSharesPerDay
	}
	if err := checkNewUser(in); err != nil {
		return heldBack(item, ReasonInvalid), nil
	}
	ask := adminAsk(p, iam.ActionPutUser, "user/"+d.Name)
	if narrowsSignIn(p, d.PasswordHash != "", d.Email != "") {
		item.denied = &ask
		return heldBack(item, ReasonBoundedSignIn), nil
	}
	hash := d.PasswordHash
	if hash != "" && holdsDefaultPassword(stores.Hasher, hash) {
		hash, item.Reason = "", ReasonDefaultPassword
	}
	details := withBackedUpTime(userDetails(change(true), in), d.CreatedAt)
	if hash != "" {
		details["password"] = "restored"
	}
	u := iam.User{
		Name: d.Name, Groups: d.Groups, Roles: d.Roles, Policies: d.Policies, Disabled: d.Disabled, PasswordHash: hash,
		Email: d.Email, MaxUploadBytes: d.MaxUploadBytes, MaxShareBytes: d.MaxShareBytes, MaxSharesPerDay: d.MaxSharesPerDay,
	}
	return createItem(item, ask, details, func(ctx context.Context, record audit.Record, now time.Time) error {
		u.CreatedAt = now
		return stores.IAM.PutUser(ctx, u, true, record)
	}), nil
}

// holdsDefaultPassword reports whether a password hash verifies as the
// default password of ADR-0014. One that cannot be verified - no hasher,
// or a hash the hasher cannot read - is taken as if it did: it is not
// restored.
func holdsDefaultPassword(hasher ports.PasswordHasher, hash string) bool {
	if hasher == nil {
		return true
	}
	ok, err := hasher.Verify(hash, DefaultAdminPassword)
	return err != nil || ok
}

// planTarget plans a target, judged as TargetService.Put judges a new one:
// its name and kind, its certificates, its endpoint and the whole target,
// and - for one sent the audit trail - admin:GetAuditLog as well as
// admin:PutTarget. What a restore cannot bring back whole is held back: a
// target that needs a secret, a signing key or a path (every webhook has a
// signing key), and one scoped to a sub-bucket, which a restore does not
// make.
func planTarget(ctx context.Context, stores ConfigRestoreStores, item configItem, doc repo.ConfigDocument, p iam.Principal) (configItem, error) {
	var d backedUpTarget
	if err := decodeDoc(doc.Body, &d, func() int { return d.Schema }); err != nil {
		return item, err
	}
	_, readErr := stores.Targets.GetTarget(ctx, d.Name)
	there, err := present(readErr)
	kind := delivery.Kind(d.Kind)
	mode := delivery.AuthMode(d.AuthMode)
	if mode == "" {
		mode = delivery.AuthNone
	}
	switch {
	case err != nil:
		return item, err
	case there:
		item.Action = RestoreExists
		return item, nil
	case d.NeedsSecret || kind == delivery.KindWebhook || mode != delivery.AuthNone:
		// What it needs to reach its endpoint was never backed up: it is
		// defined again, not restored half.
		return heldBack(item, ReasonSecretNotKept), nil
	}
	if checkTargetName(d.Name, kind) != nil || delivery.CheckCA(d.CAPEM) != nil || d.Endpoint == "" {
		return heldBack(item, ReasonInvalid), nil
	}
	if _, err := delivery.CheckEndpoint(kind, d.Endpoint); err != nil {
		return heldBack(item, ReasonInvalid), nil
	}
	endpoint, path := delivery.SplitEndpoint(d.Endpoint)
	if path != "" && path != "/" {
		return heldBack(item, ReasonSecretNotKept), nil
	}
	for _, entry := range d.Buckets {
		e, err := delivery.ParseScopeEntry(entry)
		if err != nil {
			return heldBack(item, ReasonInvalid), nil
		}
		if e.Sub {
			return heldBack(item, ReasonSubBucketScope), nil
		}
	}
	t := delivery.Target{
		Name: d.Name, Kind: kind, Endpoint: endpoint, Region: d.Region, Subject: d.Subject, CAPEM: d.CAPEM,
		Buckets: d.Buckets, Audit: d.Audit, Auth: delivery.Auth{Mode: mode, ID: d.AuthID},
	}
	if t.Buckets == nil {
		t.Buckets = []string{}
	}
	if t.Validate() != nil {
		return heldBack(item, ReasonInvalid), nil
	}
	ask := adminAsk(p, iam.ActionPutTarget, "target/"+d.Name)
	item.asks = []iam.Request{ask}
	if d.Audit {
		item.asks = append(item.asks, adminAsk(p, iam.ActionGetAuditLog, auditResource))
	}
	details := withBackedUpTime(map[string]string{"kind": string(kind), "created": "true", "endpoint": "set", "origin": t.Origin(), "secret": "none"}, d.CreatedAt)
	item.apply = func(ctx context.Context, a configAudit) error {
		t.CreatedAt, t.UpdatedAt = a.now, a.now
		return stores.Targets.PutTargetIf(ctx, t, ports.TargetRead{Absent: true}, a.record(ask.Action, ask.Resource, boundAll(details)))
	}
	return item, nil
}

// bucketConfigActions are the actions that put each kind of bucket
// configuration.
func bucketConfigActions() map[string]iam.Action {
	return map[string]iam.Action{
		bucket.ConfigPolicy: iam.ActionPutBucketPolicy, bucket.ConfigCORS: iam.ActionPutBucketCORS,
		bucket.ConfigTagging: iam.ActionPutBucketTagging, bucket.ConfigTagRules: iam.ActionPutBucketTagRules,
		bucket.ConfigLifecycle: iam.ActionPutLifecycle, bucket.ConfigTransformations: iam.ActionPutBucketTransformation,
		bucket.ConfigReplication: iam.ActionPutReplication,
	}
}

// restoredConfigKinds is the order a restore sets the documents of a
// bucket in: the tag rules before the tags they keep.
func restoredConfigKinds() []string {
	return []string{
		bucket.ConfigPolicy, bucket.ConfigCORS, bucket.ConfigTagRules, bucket.ConfigTagging, bucket.ConfigLifecycle,
		bucket.ConfigTransformations, bucket.ConfigReplication,
	}
}

// judgeBucketConfig judges one configuration document of a bucket as the
// use case that sets it does, and returns the document to set - the tags as
// the bucket's rules keep them - and what that use case's audit record
// says of it.
func judgeBucketConfig(name, kind string, document []byte, rules bucket.TagRules) ([]byte, map[string]string, error) {
	count := func(n int) map[string]string { return map[string]string{"rules": strconv.Itoa(n)} }
	switch kind {
	case bucket.ConfigPolicy:
		details, err := bucketPolicyDetails(document, name)
		return document, details, err
	case bucket.ConfigCORS:
		c, err := decodeCORS(document)
		if err != nil {
			return nil, nil, err
		}
		if err := c.Validate(); err != nil {
			return nil, nil, err
		}
		return document, count(len(c.Rules)), nil
	case bucket.ConfigTagging:
		var tags map[string]string
		if err := json.Unmarshal(document, &tags); err != nil {
			return nil, nil, fmt.Errorf("%w: bucket tags do not read", domain.ErrInvalidArgument)
		}
		// As BucketService.SetTags keeps them: the rules validate them.
		kept, err := rules.Keep(tags, object.MaxBucketTags)
		if err != nil {
			return nil, nil, err
		}
		document, err := json.Marshal(kept)
		if err != nil {
			return nil, nil, err
		}
		return document, map[string]string{"tags": strconv.Itoa(len(kept))}, nil
	case bucket.ConfigTagRules:
		r, err := bucket.ParseTagRules(document)
		if err != nil {
			return nil, nil, err
		}
		return document, tagRulesDetails(r), nil
	case bucket.ConfigLifecycle:
		l, err := decodeLifecycle(document)
		if err != nil {
			return nil, nil, err
		}
		if err := l.Validate(); err != nil {
			return nil, nil, err
		}
		return document, count(len(l.Rules)), nil
	case bucket.ConfigTransformations:
		t, err := bucket.ParseTransformations(document)
		if err != nil {
			return nil, nil, err
		}
		return document, count(len(t.Rules)), nil
	case bucket.ConfigReplication:
		c, err := bucket.ParseReplicationConfig(document)
		if err != nil {
			return nil, nil, err
		}
		// What ReplicationService records of a configuration it sets.
		return document, map[string]string{"target": c.Target, "destination": c.Bucket, "rules": strconv.Itoa(len(c.Rules))}, nil
	}
	return nil, nil, fmt.Errorf("%w: a bucket configuration of kind %q", domain.ErrInvalidArgument, kind)
}

// bucketPlan is how a restore makes one bucket: the bucket, then its
// versioning, default retention and quota, then its documents - each a
// change of its own, audited as its use case audits it. A restore that
// stops between them is taken up again: the bucket it was making
// (backup.Cursor.Bucket) is given what it lacks (resume).
type bucketPlan struct {
	d         backedUpBucket
	versioned bool
	retention map[string]string
	// quota is the record's details of the quota; nil sets none.
	quota   map[string]string
	configs map[string][]byte
	details map[string]map[string]string
	// replicationTarget is the target the replication document names.
	replicationTarget string
}

// asks are the requests the initiator must be allowed for the bucket:
// s3:CreateBucket when it is to be made, and the action of each setting.
func (b *bucketPlan) asks(p iam.Principal, create bool) []iam.Request {
	var asks []iam.Request
	if create {
		asks = append(asks, bucketRequest(p, iam.ActionCreateBucket, b.d.Name))
	}
	if b.versioned {
		asks = append(asks, bucketRequest(p, iam.ActionPutBucketVersioning, b.d.Name))
	}
	if b.retention != nil {
		asks = append(asks, bucketRequest(p, iam.ActionPutBucketObjectLock, b.d.Name))
	}
	if b.quota != nil {
		asks = append(asks, bucketRequest(p, iam.ActionPutBucketQuota, b.d.Name))
	}
	for _, kind := range restoredConfigKinds() {
		if _, ok := b.configs[kind]; ok {
			asks = append(asks, bucketRequest(p, bucketConfigActions()[kind], b.d.Name))
		}
	}
	return asks
}

// create makes the bucket, audited at once, then its settings.
func (b *bucketPlan) create(ctx context.Context, stores ConfigRestoreStores, p iam.Principal, a configAudit) error {
	// A replica's source is not restored: a bucket comes back writable,
	// its replication disabled.
	made := bucket.Bucket{Name: b.d.Name, CreatedAt: a.now, CreatedBy: actorOf(p), ObjectLock: b.d.ObjectLock}
	if err := stores.Buckets.CreateBucket(ctx, made); err != nil {
		return err
	}
	created := withBackedUpTime(map[string]string{}, b.d.CreatedAt)
	if b.d.ObjectLock {
		created["object_lock"] = "true"
	}
	a.succeeded(ctx, a.record(iam.ActionCreateBucket, iam.Resource{Bucket: b.d.Name}, created))
	if err := a.mark(ctx, bucketCreated); err != nil {
		return err
	}
	return b.settings(ctx, stores, a, false, bucketCreated)
}

// bucketStep is one setting of a bucket a restore sets after it made it,
// named in the cursor once set: "created/NN-<what>", NN the place of the
// setting among all a bucket may have (bucketStepKey), so that the names
// sort in the order the steps are taken whatever a plan leaves out.
type bucketStep struct {
	key string
	// lacks reports whether the bucket, as it is now, lacks the setting.
	lacks func(now bucket.Bucket) (bool, error)
	set   func() error
}

// bucketStepKey names a setting of a bucket in the cursor: versioning,
// retention, quota, then each document in the order of
// restoredConfigKinds.
func bucketStepKey(what string) string {
	order := append([]string{"versioning", "retention", "quota"}, restoredConfigKinds()...)
	return fmt.Sprintf("%s/%02d-%s", bucketCreated, slices.Index(order, what)+1, what)
}

// steps returns the settings of the plan in the order they are set:
// versioning, default retention, quota, then each document.
func (b *bucketPlan) steps(ctx context.Context, stores ConfigRestoreStores, a configAudit) []bucketStep {
	name, resource := b.d.Name, iam.Resource{Bucket: b.d.Name}
	var out []bucketStep
	add := func(what string, lacks func(bucket.Bucket) (bool, error), set func() error) {
		out = append(out, bucketStep{key: bucketStepKey(what), lacks: lacks, set: set})
	}
	if b.versioned {
		add("versioning", func(now bucket.Bucket) (bool, error) {
			return now.Versioning == "" || now.Versioning == bucket.Unversioned, nil
		}, func() error {
			if err := stores.Buckets.SetBucketVersioning(ctx, name, b.d.Versioning); err != nil {
				return err
			}
			a.succeeded(ctx, a.record(iam.ActionPutBucketVersioning, resource, map[string]string{"status": string(b.d.Versioning)}))
			return nil
		})
	}
	if b.retention != nil {
		add("retention", func(now bucket.Bucket) (bool, error) { return now.DefaultRetention == nil, nil }, func() error {
			if err := stores.Buckets.SetBucketDefaultRetention(ctx, name, b.d.DefaultRetention); err != nil {
				return err
			}
			a.succeeded(ctx, a.record(iam.ActionPutBucketObjectLock, resource, b.retention))
			return nil
		})
	}
	if b.quota != nil {
		add("quota", func(now bucket.Bucket) (bool, error) { return now.QuotaBytes == 0, nil }, func() error {
			return stores.Quotas.SetBucketQuota(ctx, name, b.d.QuotaBytes, a.record(iam.ActionPutBucketQuota, resource, b.quota))
		})
	}
	for _, kind := range restoredConfigKinds() {
		document, ok := b.configs[kind]
		if !ok {
			continue
		}
		add(kind, func(bucket.Bucket) (bool, error) {
			there, err := stores.Buckets.GetBucketConfig(ctx, name, kind)
			return len(there) == 0, err
		}, func() error {
			document := document
			if kind == bucket.ConfigTransformations {
				var err error
				if document, err = ownedBy(document, a); err != nil {
					return fmt.Errorf("its %s: %w", kind, err)
				}
			}
			if err := stores.Buckets.SetBucketConfig(ctx, name, kind, document); err != nil {
				return fmt.Errorf("its %s: %w", kind, err)
			}
			a.succeeded(ctx, a.record(bucketConfigActions()[kind], resource, b.details[kind]))
			return nil
		})
	}
	return out
}

// settings sets what the bucket keeps - versioning, default retention,
// quota - and then its documents, each audited as it is set and named in
// the cursor once set (bucketStep). Taken up again (resume), it takes only
// the steps after the last one the cursor names as done, and of those only
// what the bucket still lacks, read just before: a setting set before the
// stop and changed or removed since stays as it is now, and one set just
// before the stop, its step not yet recorded, is not set twice. Between
// that read and the set lies a window in which someone else's change of
// the same setting would be overwritten (residual, ADR-0058 item 12).
func (b *bucketPlan) settings(ctx context.Context, stores ConfigRestoreStores, a configAudit, resume bool, done string) error {
	for _, step := range b.steps(ctx, stores, a) {
		if resume && step.key <= done {
			continue
		}
		if resume {
			now, err := stores.Buckets.GetBucket(ctx, b.d.Name)
			if err != nil {
				return err
			}
			lacks, err := step.lacks(now)
			if err != nil {
				return err
			}
			if !lacks {
				if err := a.mark(ctx, step.key); err != nil {
					return err
				}
				continue
			}
		}
		if err := step.set(); err != nil {
			return err
		}
		if err := a.mark(ctx, step.key); err != nil {
			return err
		}
	}
	return nil
}

// lacking returns the part of the plan a restore taken up again may still
// set: the steps after done, and of those only what the bucket lacks now.
// Its asks are what the initiator must be allowed.
func (b *bucketPlan) lacking(ctx context.Context, stores ConfigRestoreStores, done string) (*bucketPlan, error) {
	now, err := stores.Buckets.GetBucket(ctx, b.d.Name)
	if err != nil {
		return nil, err
	}
	out := &bucketPlan{d: b.d, configs: map[string][]byte{}, details: map[string]map[string]string{}}
	for _, step := range b.steps(ctx, stores, configAudit{}) {
		if step.key <= done {
			continue
		}
		lacks, err := step.lacks(now)
		if err != nil {
			return nil, err
		}
		if !lacks {
			continue
		}
		what := step.key[strings.Index(step.key, "-")+1:]
		switch what {
		case "versioning":
			out.versioned = true
		case "retention":
			out.retention = b.retention
		case "quota":
			out.quota = b.quota
		default:
			out.configs[what], out.details[what] = b.configs[what], b.details[what]
		}
	}
	return out, nil
}

// ownedBy gives restored transformation rules to the initiator of the
// restore, set now: their copies are made as whoever set them
// (ADR-0044), and whoever that was in the deployment backed up is not
// the initiator here.
func ownedBy(document []byte, a configAudit) ([]byte, error) {
	t, err := bucket.ParseTransformations(document)
	if err != nil {
		return nil, err
	}
	owner, err := a.owner()
	if err != nil {
		return nil, err
	}
	t.Owner, t.SetAt = owner, a.now
	return t.Document()
}

// planBucket plans a bucket, judged as BucketService judges each part of
// one: its name, its default retention and quota, and every configuration
// document, each audited as the use case that sets it audits it, one
// record each. A bucket that exists keeps its plan, for a restore that
// made it and stopped before its settings (resume). Whether its
// replication document can be kept is decided once every target is planned
// (settleReplication).
func planBucket(ctx context.Context, stores ConfigRestoreStores, item configItem, doc repo.ConfigDocument, p iam.Principal) (configItem, error) {
	d, err := decodeBucket(doc.Body)
	if err != nil {
		return item, err
	}
	_, readErr := stores.Buckets.GetBucket(ctx, d.Name)
	there, err := present(readErr)
	if err != nil {
		return item, err
	}
	// A bucket that is there stays as it is, whatever its document says.
	refuse := func(reason string) (configItem, error) {
		if there {
			item.Action = RestoreExists
			return item, nil
		}
		return heldBack(item, reason), nil
	}
	if there {
		item.Action = RestoreExists
	}
	if bucket.ValidateName(d.Name) != nil {
		return refuse(ReasonInvalid)
	}
	b := &bucketPlan{
		d: d, versioned: d.Versioning != "" && d.Versioning != bucket.Unversioned && !d.ObjectLock,
		configs: map[string][]byte{}, details: map[string]map[string]string{},
	}
	if d.DefaultRetention != nil {
		if b.retention, err = retentionDetails(d.DefaultRetention); err != nil {
			return refuse(ReasonInvalid)
		}
	}
	if d.QuotaBytes > 0 && stores.Quotas != nil {
		if bucket.ValidateQuota(d.QuotaBytes) != nil {
			return refuse(ReasonInvalid)
		}
		b.quota = map[string]string{"quota_bytes": strconv.FormatInt(d.QuotaBytes, 10)}
	}
	disabled := false
	if _, ok := d.Configs[bucket.ConfigNotification]; ok {
		disabled = true
	}
	var rules bucket.TagRules
	for _, kind := range restoredConfigKinds() {
		document, ok := d.Configs[kind]
		if !ok {
			continue
		}
		switch kind {
		case bucket.ConfigLifecycle, bucket.ConfigTransformations, bucket.ConfigReplication:
			off, err := withRulesDisabled(kind, document)
			if err != nil {
				return refuse(ReasonInvalid)
			}
			document, disabled = off, true
		}
		document, judged, err := judgeBucketConfig(d.Name, kind, document, rules)
		if err != nil {
			return refuse(ReasonInvalid)
		}
		switch kind {
		case bucket.ConfigTagRules:
			rules, _ = bucket.ParseTagRules(document)
		case bucket.ConfigReplication:
			b.replicationTarget = judged["target"]
		}
		b.configs[kind], b.details[kind] = document, judged
	}
	if disabled && item.Action == RestoreCreate {
		item.Reason = ReasonDisabled
	}
	item.bucket = b
	if item.Action == RestoreCreate {
		item.asks = b.asks(p, true)
		item.apply = func(ctx context.Context, a configAudit) error { return b.create(ctx, stores, p, a) }
	}
	return item, nil
}

// settleReplication holds back the replication document of a bucket whose
// target neither is in the deployment nor is made by this restore: the
// store would refuse it after the bucket was made (ADR-0026), and every
// target that needs a secret - an s3 target, which another deployment is
// - is held back. made are the targets this restore creates.
func settleReplication(ctx context.Context, stores ConfigRestoreStores, item *configItem, made map[string]bool, p iam.Principal) error {
	b := item.bucket
	if b == nil || b.replicationTarget == "" || made[b.replicationTarget] {
		return nil
	}
	if stores.Targets != nil {
		_, err := stores.Targets.GetTarget(ctx, b.replicationTarget)
		there, err := present(err)
		if err != nil {
			return err
		}
		if there {
			return nil
		}
	}
	delete(b.configs, bucket.ConfigReplication)
	delete(b.details, bucket.ConfigReplication)
	b.replicationTarget = ""
	if item.Action == RestoreCreate {
		item.Reason = ReasonReplicationHeldBack
		item.asks = b.asks(p, true)
	}
	return nil
}

// withRulesDisabled returns a lifecycle, transformation or replication
// document with every rule disabled.
func withRulesDisabled(kind string, document []byte) ([]byte, error) {
	switch kind {
	case bucket.ConfigLifecycle:
		rules, err := decodeLifecycle(document)
		if err != nil {
			return nil, err
		}
		for i := range rules.Rules {
			rules.Rules[i].Enabled = false
		}
		return json.Marshal(rules)
	case bucket.ConfigTransformations:
		t, err := bucket.ParseTransformations(document)
		if err != nil {
			return nil, err
		}
		for i := range t.Rules {
			t.Rules[i].Enabled = false
		}
		return t.Document()
	case bucket.ConfigReplication:
		c, err := bucket.ParseReplicationConfig(document)
		if err != nil {
			return nil, err
		}
		for i := range c.Rules {
			c.Rules[i].Enabled = false
		}
		return c.Document()
	}
	return document, nil
}

// changesOf returns the changes of items, for a report.
func changesOf(items []configItem) []RestoreChange {
	out := make([]RestoreChange, 0, len(items))
	for _, it := range items {
		out = append(out, it.RestoreChange)
	}
	return out
}

// config runs a configuration restore: every entity the deployment lacks
// is created, as the initiator, each change an audit record of theirs. The
// initiator must be allowed every creation before any is made; one they
// are not allowed ends the restore forbidden with nothing written. After
// each entity the restore checkpoints - renewing its claim, and stopping
// when it was asked to. It resumes by planning again: what an earlier
// holder created now exists, and the bucket it was making when it stopped
// (the cursor's) is given the settings it lacks.
func (h *restoreHandle) config(ctx context.Context) error {
	run, err := h.x.store.GetBackup(ctx, h.r.Backup)
	if err != nil {
		return err
	}
	o, m, err := openRunManifest(ctx, h.x.store, h.x.repos, h.x.kms, run, backup.RestoreConfig)
	if err != nil {
		return err
	}
	p, err := h.x.initiator(ctx, h.r)
	if err != nil {
		return err
	}
	items, err := planConfig(ctx, h.x.config, o, m, h.r.Request, p)
	if err != nil {
		return err
	}
	if err := h.resumeBucket(ctx, p, items); err != nil {
		return err
	}
	for _, it := range items {
		for _, ask := range it.asks {
			if err := h.x.authz.Authorize(ctx, ask); err != nil {
				return err
			}
		}
	}
	h.stats = backup.RestoreStats{}
	for _, it := range items {
		making := it.bucket != nil && it.apply != nil
		if making {
			// The bucket under way is recorded before it is made.
			if err := h.markBucket(ctx, it.bucket.d.Name, ""); err != nil {
				return err
			}
		}
		if err := h.configEntity(ctx, p, it); err != nil {
			return err
		}
		if making {
			// Whatever came of it, it is never taken up again.
			h.advanceCursor(backup.Cursor{Bucket: it.bucket.d.Name, Key: bucketSettled})
		}
		if err := h.checkpoint(ctx, true); err != nil {
			return err
		}
	}
	return h.checkpoint(ctx, true)
}

// advanceCursor moves the restore's cursor to c when c is past it, and
// reports whether it moved.
func (h *restoreHandle) advanceCursor(c backup.Cursor) bool {
	if compareCursors(c, h.r.Cursor) <= 0 {
		return false
	}
	h.r.Cursor = c
	return true
}

// markBucket records, through a checkpoint, how far the making of a bucket
// has come (bucketCreated, bucketSettled; "" before it is made).
func (h *restoreHandle) markBucket(ctx context.Context, name, step string) error {
	if !h.advanceCursor(backup.Cursor{Bucket: name, Key: step}) {
		return nil
	}
	return h.checkpoint(ctx, true)
}

// resumeBucket finds the bucket an earlier holder of the restore made and
// stopped before it had set all its settings - the cursor's, at
// bucketCreated, there and made by the initiator - and plans the settings
// it still lacks (bucketPlan.lacking): none that is there is set again.
// A bucket the cursor names that the restore did not make, or finished,
// is left alone.
func (h *restoreHandle) resumeBucket(ctx context.Context, p iam.Principal, items []configItem) error {
	name, done := h.r.Cursor.Bucket, h.r.Cursor.Key
	if name == "" || (done != bucketCreated && !strings.HasPrefix(done, bucketCreated+"/")) || h.x.config.Buckets == nil {
		return nil
	}
	for i := range items {
		it := &items[i]
		if it.bucket == nil || it.Action != RestoreExists || it.bucket.d.Name != name {
			continue
		}
		b, err := h.x.config.Buckets.GetBucket(ctx, name)
		if err != nil {
			return err
		}
		// Made by the initiator since the restore began: a bucket removed
		// and made again by hand is not taken for the restore's. A clock
		// of the node that made it behind the leader's can leave a bucket
		// the restore made unfinished (residual, ADR-0058 item 12).
		if b.CreatedBy != actorOf(p) || b.CreatedAt.Before(h.r.CreatedAt) {
			return nil
		}
		lacking, err := it.bucket.lacking(ctx, h.x.config, done)
		if err != nil {
			return err
		}
		// What it sets is what it was allowed: the lacking part, each step
		// read again just before it is set.
		plan := lacking
		it.Action, it.Reason = RestoreCreate, ReasonResumed
		it.asks = lacking.asks(p, false)
		it.apply = func(ctx context.Context, a configAudit) error { return plan.settings(ctx, h.x.config, a, true, done) }
		return nil
	}
	return nil
}

// configEntity creates one entity of a configuration restore, or counts
// why it is not.
func (h *restoreHandle) configEntity(ctx context.Context, p iam.Principal, it configItem) error {
	switch it.Action {
	case RestoreExists:
		h.stats.Conflicts++
		h.stats.Skipped++
		return nil
	case RestoreHeldBack:
		if it.denied != nil {
			h.x.auditor.Denied(ctx, *it.denied, reasonBoundedSignIn)
		}
		h.stats.Skipped++
		return nil
	}
	a := configAudit{
		record: func(action iam.Action, resource iam.Resource, details map[string]string) audit.Record {
			all := maps.Clone(details)
			if all == nil {
				all = map[string]string{}
			}
			all["restore"], all["backup"], all["entity"] = h.r.ID, h.r.Backup, it.Name
			if it.Reason != "" {
				all["changed"] = it.Reason
			}
			return h.x.auditor.Record(p, action, resource, audit.Succeeded, all)
		},
		succeeded: h.x.auditor.Succeeded,
		now:       h.x.clock.Now().UTC(),
		mark: func(ctx context.Context, step string) error {
			if it.bucket == nil {
				return nil
			}
			return h.markBucket(ctx, it.bucket.d.Name, step)
		},
		owner: func() (activity.Initiator, error) {
			if h.x.identities == nil && !p.Root {
				return activity.Initiator{}, fmt.Errorf("%w: the initiator cannot be found", domain.ErrUnavailable)
			}
			return initiatorFor(ctx, h.x.identities, p)
		},
	}
	err := it.apply(ctx, a)
	switch {
	case err == nil:
		h.stats.Entities++
	case errors.Is(err, domain.ErrEntityExists), errors.Is(err, domain.ErrBucketAlreadyExists), errors.Is(err, domain.ErrConflict):
		// Made since it was planned, by someone else: left as it is.
		h.stats.Conflicts++
		h.stats.Skipped++
	case errors.Is(err, domain.ErrInvalidArgument), errors.Is(err, domain.ErrEntityNotFound), errors.Is(err, domain.ErrUnsupportedFormat):
		h.stats.Failed++
		h.x.logger.Warn("an entity of a configuration restore was refused", "restore", h.r.ID, "entity", it.Name, "error", errorWords(err))
	default:
		return fmt.Errorf("%s: %w", it.Name, err)
	}
	return nil
}

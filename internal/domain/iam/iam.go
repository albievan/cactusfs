// Package iam holds the domain model for identity and access: principals,
// actions, resources, credentials and the authorization decision.
package iam

import (
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
)

// Action names an operation a principal may be allowed to perform, in the
// IAM style "s3:GetObject".
type Action string

// The S3 actions implemented so far.
const (
	ActionListAllMyBuckets  Action = "s3:ListAllMyBuckets"
	ActionCreateBucket      Action = "s3:CreateBucket"
	ActionDeleteBucket      Action = "s3:DeleteBucket"
	ActionListBucket        Action = "s3:ListBucket"
	ActionGetBucketLocation Action = "s3:GetBucketLocation"
	ActionGetObject         Action = "s3:GetObject"
	ActionPutObject         Action = "s3:PutObject"
	ActionDeleteObject      Action = "s3:DeleteObject"
	// Versions.
	ActionGetObjectVersion    Action = "s3:GetObjectVersion"
	ActionDeleteObjectVersion Action = "s3:DeleteObjectVersion"
	ActionListBucketVersions  Action = "s3:ListBucketVersions"
	ActionGetBucketVersioning Action = "s3:GetBucketVersioning"
	ActionPutBucketVersioning Action = "s3:PutBucketVersioning"
	// Object Lock.
	ActionPutObjectRetention  Action = "s3:PutObjectRetention"
	ActionGetObjectRetention  Action = "s3:GetObjectRetention"
	ActionPutObjectLegalHold  Action = "s3:PutObjectLegalHold"
	ActionGetObjectLegalHold  Action = "s3:GetObjectLegalHold"
	ActionGetBucketObjectLock Action = "s3:GetBucketObjectLockConfiguration"
	ActionPutBucketObjectLock Action = "s3:PutBucketObjectLockConfiguration"
	// Bucket policy, CORS and tags.
	ActionGetBucketPolicy     Action = "s3:GetBucketPolicy"
	ActionPutBucketPolicy     Action = "s3:PutBucketPolicy"
	ActionDeleteBucketPolicy  Action = "s3:DeleteBucketPolicy"
	ActionGetBucketCORS       Action = "s3:GetBucketCORS"
	ActionPutBucketCORS       Action = "s3:PutBucketCORS"
	ActionGetBucketTagging    Action = "s3:GetBucketTagging"
	ActionPutBucketTagging    Action = "s3:PutBucketTagging"
	ActionGetObjectTagging    Action = "s3:GetObjectTagging"
	ActionPutObjectTagging    Action = "s3:PutObjectTagging"
	ActionDeleteObjectTagging Action = "s3:DeleteObjectTagging"
	// Sub-buckets (ADR-0017), asked on the bucket. They are S3 actions, so
	// that whoever holds "s3:*" on a bucket - the built-in bucket-admin -
	// holds them, as it holds the bucket's policy; no other built-in role
	// does, as none holds s3:GetBucketPolicy.
	//
	// ActionListSubBuckets allows listing every sub-bucket of a bucket.
	// Without it a caller is shown those whose keys they may list.
	ActionListSubBuckets Action = "s3:ListSubBuckets"
	// ActionPutSubBucket allows registering a sub-bucket and setting its
	// policy: it is worth what s3:PutBucketPolicy is, for the sub-bucket's
	// keys.
	ActionPutSubBucket Action = "s3:PutSubBucket"
	// ActionDeleteSubBucket allows removing an empty sub-bucket and its
	// policy.
	ActionDeleteSubBucket Action = "s3:DeleteSubBucket"
	// ActionGetSubBucketPolicy allows reading a sub-bucket and its policy.
	ActionGetSubBucketPolicy Action = "s3:GetSubBucketPolicy"
	// Tag rules of a bucket (ADR-0018): whether its tags are kept in lower
	// case, whether its objects may carry only tags of the catalogue, and
	// which tags they must carry. They are S3 actions, granted as the
	// bucket's other configurations are: whoever holds "s3:*" on the bucket
	// - the built-in bucket-admin - holds them, and a bucket policy may
	// grant them to a user, never to a caller who has not authenticated.
	//
	// ActionGetBucketTagRules allows reading the tag rules of a bucket.
	ActionGetBucketTagRules Action = "s3:GetBucketTagRules"
	// ActionPutBucketTagRules allows setting and removing the tag rules of
	// a bucket: as for CORS and lifecycle rules, removing has no action of
	// its own.
	ActionPutBucketTagRules Action = "s3:PutBucketTagRules"
	// Lifecycle rules.
	ActionGetLifecycle Action = "s3:GetLifecycleConfiguration"
	ActionPutLifecycle Action = "s3:PutLifecycleConfiguration"
	// ActionGetBucketTransformation reads the name transformations of a
	// bucket (ADR-0044).
	ActionGetBucketTransformation Action = "s3:GetBucketTransformation"
	// ActionPutBucketTransformation sets or removes the name
	// transformations of a bucket; whoever sets them also needs
	// s3:PutObject on each target bucket, and the copies are made as them
	// (ADR-0044).
	ActionPutBucketTransformation Action = "s3:PutBucketTransformation"
	// Multipart uploads. Beginning one, uploading its parts and completing
	// it are s3:PutObject.
	ActionAbortMultipartUpload       Action = "s3:AbortMultipartUpload"
	ActionListMultipartUploadParts   Action = "s3:ListMultipartUploadParts"
	ActionListBucketMultipartUploads Action = "s3:ListBucketMultipartUploads"
	// ActionGetBucketNotification allows reading the notification rules of
	// a bucket (ADR-0025).
	ActionGetBucketNotification Action = "s3:GetBucketNotification"
	// ActionPutBucketNotification allows setting and removing the
	// notification rules of a bucket. A rule names a target; which targets
	// there are is not for this action to say.
	ActionPutBucketNotification Action = "s3:PutBucketNotification"
	// ActionGetReplication allows reading the replication configuration of
	// a bucket (ADR-0026).
	ActionGetReplication Action = "s3:GetReplicationConfiguration"
	// ActionPutReplication allows setting and removing the replication
	// configuration of a bucket: as in S3, removing has no action of its
	// own.
	ActionPutReplication Action = "s3:PutReplicationConfiguration"
	// ActionOverrideGovernance (s3:BypassGovernanceRetention) lifts a
	// governance retention. It is granted
	// only by a statement that names it: no wildcard includes it, so that
	// no role holds it by having "everything".
	ActionOverrideGovernance Action = "s3:BypassGovernanceRetention"
	// ActionReplicateObject allows committing a version as the copy of a
	// version of another deployment: with an ID, a time and a sequence of
	// the caller's choosing (ADR-0026). It also covers the questions the
	// source asks of the replica - whether the bucket is its replica,
	// whether a version is there - and the multipart uploads it makes. Like
	// ActionOverrideGovernance it is granted only by a statement that names
	// it, and by no bucket policy.
	ActionReplicateObject Action = "s3:ReplicateObject"
	// ActionReplicateDelete allows committing a delete marker as the copy
	// of one of another deployment. It is granted as ActionReplicateObject
	// is.
	ActionReplicateDelete Action = "s3:ReplicateDelete"
	// ActionShareByEmail allows sending an object version by email, as a
	// package under a one-time password, to any address (PLAN Goal AT,
	// ADR-0051). It is asked on the object, together with s3:GetObject (or
	// s3:GetObjectVersion). Its name begins with neither Get nor Put and
	// holds no "Object", so that no grant of "s3:Get*", "s3:Put*" or
	// "s3:*Object*" names it. Whoever may read the version may send it
	// when no policy speaks of sending (Albie, 2026-12-21, open question
	// 107): every built-in role that reads objects, and every custom
	// policy that allows s3:GetObjectVersion. A Deny of s3:ShareByEmail
	// refuses it, so sending a file out of the organisation can still be
	// taken from whom it should not be.
	ActionShareByEmail Action = "s3:ShareByEmail"
)

// ActionReceiveShare is what the recipient of a file sent by email does with
// the link's token and the one-time password (ADR-0051 item 6, accepted by
// Albie as open question 105): download the package of one share, asked on
// the resource Resource{Share: <id>}. It is no action of the catalogue and
// no policy can name it - a policy names "s3:" and "admin:" actions only -
// and only a share principal (Principal.Share) of that same share is
// allowed it, by a rule of Decide.
const ActionReceiveShare Action = "share:Receive"

// byNameOnly reports whether the action is one that no wildcard grants: an
// Allow covers it only by naming it, so that no role holds it by having
// "everything", and no bucket policy can allow it at all - whoever may
// write a bucket's policy must not be able to give it to themselves. A Deny
// may still cover it with a wildcard: denying more is never wrong.
//
// These are the actions that undo what the store otherwise guarantees:
// lifting a retention, and making a version with an identity and a time the
// caller chose.
func (a Action) byNameOnly() bool {
	for _, named := range []Action{ActionOverrideGovernance, ActionReplicateObject, ActionReplicateDelete} {
		if strings.EqualFold(string(a), string(named)) {
			return true
		}
	}
	return false
}

// The admin actions implemented so far. Reading actions begin with Get or
// List, so that a policy can grant "admin:Get*" and "admin:List*".
const (
	// ActionGetObjectAccess allows reading who uploaded an object version
	// and who read it, how often and when. Reading the object does not
	// imply it.
	ActionGetObjectAccess Action = "admin:GetObjectAccess"
	// ActionGetMetrics allows reading the node's metrics.
	ActionGetMetrics Action = "admin:GetMetrics"

	ActionGetUser      Action = "admin:GetUser"
	ActionListUsers    Action = "admin:ListUsers"
	ActionPutUser      Action = "admin:PutUser"
	ActionDeleteUser   Action = "admin:DeleteUser"
	ActionGetGroup     Action = "admin:GetGroup"
	ActionListGroups   Action = "admin:ListGroups"
	ActionPutGroup     Action = "admin:PutGroup"
	ActionDeleteGroup  Action = "admin:DeleteGroup"
	ActionGetRole      Action = "admin:GetRole"
	ActionListRoles    Action = "admin:ListRoles"
	ActionPutRole      Action = "admin:PutRole"
	ActionDeleteRole   Action = "admin:DeleteRole"
	ActionGetPolicy    Action = "admin:GetPolicy"
	ActionListPolicies Action = "admin:ListPolicies"
	ActionPutPolicy    Action = "admin:PutPolicy"
	ActionDeletePolicy Action = "admin:DeletePolicy"
	ActionListKeys     Action = "admin:ListAPIKeys"
	ActionCreateKey    Action = "admin:CreateAPIKey"
	ActionDeleteKey    Action = "admin:DeleteAPIKey"
	ActionGetAuditLog  Action = "admin:GetAuditLog"
	// ActionGetClusterStatus allows reading the nodes, drives and
	// background work of the deployment.
	ActionGetClusterStatus Action = "admin:GetClusterStatus"
	// ActionGetSettings allows reading how every node of the deployment
	// was configured: its settings as they may be shown, its drives and
	// directories, the certificates it serves. No secret is part of it,
	// but the layout of a deployment is not for everybody either.
	ActionGetSettings Action = "admin:GetSettings"
	// ActionGetMailSettings allows reading the deployment's settings of
	// email, without the relay's password (PLAN Goal W).
	ActionGetMailSettings Action = "admin:GetMailSettings"
	// ActionPutMailSettings allows setting, removing and testing them.
	ActionPutMailSettings Action = "admin:PutMailSettings"
	// ActionGetSubBucketSettings allows reading the deployment's settings
	// of sub-buckets: how deep they may nest (ADR-0039).
	ActionGetSubBucketSettings Action = "admin:GetSubBucketSettings"
	// ActionPutSubBucketSettings allows changing them. Lowering the depth
	// refuses new sub-buckets deeper than it and leaves those there.
	ActionPutSubBucketSettings Action = "admin:PutSubBucketSettings"
	// ActionGetUploadSettings allows reading the deployment's settings of
	// uploads: the default maximum size of an upload (ADR-0046).
	ActionGetUploadSettings Action = "admin:GetUploadSettings"
	// ActionPutUploadSettings allows changing them. A user's own limit is
	// set with the user, under ActionPutUser.
	ActionPutUploadSettings Action = "admin:PutUploadSettings"
	// ActionGetThrottleSettings allows reading the deployment's request
	// throttling settings and explaining which limits apply to a request,
	// asked on "throttling" (ADR-0059). It begins with Get, so the built-in
	// auditor holds it.
	ActionGetThrottleSettings Action = "admin:GetThrottleSettings"
	// ActionPutThrottleSettings allows replacing them: every limit of
	// every user, access key, address, bucket and sub-bucket.
	ActionPutThrottleSettings Action = "admin:PutThrottleSettings"
	// ActionGetThrottleStatus allows reading how throttling stands on
	// every node, its busiest keys included - users and addresses, which
	// may be personal data (ADR-0059 item 31). It begins with Get, so the
	// built-in auditor holds it.
	ActionGetThrottleStatus Action = "admin:GetThrottleStatus"
	// ActionGetActivity allows seeing an activity - background work such
	// as a bulk deletion - on "activity/<id>" (PLAN Goal AG). Who started
	// one may see it without it (Request.Initiator).
	ActionGetActivity Action = "admin:GetActivity"
	// ActionCancelActivity allows stopping an activity: the kill switch.
	// Who started one may stop it without it.
	ActionCancelActivity Action = "admin:CancelActivity"
)

// The admin actions of files sent by email (PLAN Goal AT, ADR-0051 items 10
// and 11). A sender reads and revokes their own shares without them; these
// cover every share. The reading ones begin with Get or List, so the
// built-in auditor holds them; none is an S3 action, so "s3:*" - the
// built-in bucket-admin - gives none.
const (
	// ActionListEmailShares allows listing every share - who sent which
	// object to which address, and when it was downloaded from where -
	// asked on "email-shares".
	ActionListEmailShares Action = "admin:ListEmailShares"
	// ActionGetEmailShare allows reading one share, asked on
	// "email-share/<id>".
	ActionGetEmailShare Action = "admin:GetEmailShare"
	// ActionRevokeEmailShare allows ending a share that is not over, asked
	// on "email-share/<id>".
	ActionRevokeEmailShare Action = "admin:RevokeEmailShare"
	// ActionGetSharingSettings allows reading the deployment's settings of
	// sharing by email, asked on "sharing-settings".
	ActionGetSharingSettings Action = "admin:GetSharingSettings"
	// ActionPutSharingSettings allows changing them: on or off, how long a
	// link works, the largest object, shares a day, record retention.
	ActionPutSharingSettings Action = "admin:PutSharingSettings"
)

// The admin actions of quotas, targets and replication (ADR-0023 to
// ADR-0026). None of them is an S3 action, so that "s3:*" on a bucket - the
// built-in bucket-admin - gives none: who administers a bucket does not lift
// its quota, define where the deployment connects to, or decide which
// deployment a bucket takes its versions from.
const (
	// ActionGetBucketQuota allows reading the quota of a bucket.
	ActionGetBucketQuota Action = "admin:GetBucketQuota"
	// ActionPutBucketQuota allows setting the quota of a bucket.
	ActionPutBucketQuota Action = "admin:PutBucketQuota"
	// ActionDeleteBucketQuota allows removing the quota of a bucket.
	ActionDeleteBucketQuota Action = "admin:DeleteBucketQuota"
	// ActionRecountBucketUsage allows having the usage of a bucket counted
	// again. It changes nothing a caller can see unless the count had
	// drifted, and it is work for every member of the metadata group: it
	// does not begin with Get.
	ActionRecountBucketUsage Action = "admin:RecountBucketUsage"
	// ActionListTargets allows listing the targets the deployment sends to.
	ActionListTargets Action = "admin:ListTargets"
	// ActionGetTarget allows reading a target, without its credentials:
	// nothing allows reading those.
	ActionGetTarget Action = "admin:GetTarget"
	// ActionPutTarget allows defining and changing a target: an address
	// outside the deployment that it will connect to, and the credential
	// it shows there.
	ActionPutTarget Action = "admin:PutTarget"
	// ActionDeleteTarget allows deleting a target.
	ActionDeleteTarget Action = "admin:DeleteTarget"
	// ActionGetTargetStatus allows reading whether a target is being
	// delivered to.
	ActionGetTargetStatus Action = "admin:GetTargetStatus"
	// ActionTestTarget allows sending a test message to a target that is
	// defined, from the node that leads (ADR-0056). It makes the deployment
	// connect to the target's endpoint on demand, so it is no reading:
	// neither Get nor List begins it, and the auditor does not hold it.
	ActionTestTarget Action = "admin:TestTarget"
	// ActionListBackupDestinations allows listing the places backups are
	// written to (ADR-0058), without their credentials.
	ActionListBackupDestinations Action = "admin:ListBackupDestinations"
	// ActionGetBackupDestination allows reading a backup destination,
	// without its credentials: nothing allows reading those.
	ActionGetBackupDestination Action = "admin:GetBackupDestination"
	// ActionPutBackupDestination allows defining and changing a backup
	// destination: a place outside the deployment that it will write to,
	// and the credential it shows there.
	ActionPutBackupDestination Action = "admin:PutBackupDestination"
	// ActionDeleteBackupDestination allows deleting a backup destination
	// no plan names. The backups in it stay where they are.
	ActionDeleteBackupDestination Action = "admin:DeleteBackupDestination"
	// ActionTestBackupDestination allows writing, reading, listing and
	// deleting a probe at a backup destination. It makes the deployment
	// connect to the destination on demand, so it is no reading.
	ActionTestBackupDestination Action = "admin:TestBackupDestination"
	// ActionConnectBackupRepository allows connecting a destination to a
	// repository that is there already, with its recovery key.
	ActionConnectBackupRepository Action = "admin:ConnectBackupRepository"
	// ActionImportBackups allows registering the backups found in the
	// repository a destination is connected to: another deployment's, which
	// this one may then restore from (ADR-0058 item 5).
	ActionImportBackups Action = "admin:ImportBackups"
	// ActionListBackupPlans allows listing the backup plans.
	ActionListBackupPlans Action = "admin:ListBackupPlans"
	// ActionGetBackupPlan allows reading a backup plan.
	ActionGetBackupPlan Action = "admin:GetBackupPlan"
	// ActionPutBackupPlan allows defining and changing a backup plan: what
	// is backed up, where to and when.
	ActionPutBackupPlan Action = "admin:PutBackupPlan"
	// ActionDeleteBackupPlan allows deleting a backup plan. Its backups
	// stay.
	ActionDeleteBackupPlan Action = "admin:DeleteBackupPlan"
	// ActionStartBackup allows starting a backup of a plan now.
	ActionStartBackup Action = "admin:StartBackup"
	// ActionCancelBackup allows stopping a backup that is queued or runs.
	ActionCancelBackup Action = "admin:CancelBackup"
	// ActionListBackups allows listing the backups and their runs.
	ActionListBackups Action = "admin:ListBackups"
	// ActionGetBackup allows reading a backup's run: its state, counts and
	// failure class, not what it holds.
	ActionGetBackup Action = "admin:GetBackup"
	// ActionBrowseBackup allows listing what a backup holds: the names of
	// buckets, keys and versions. It reads, but neither Get nor List
	// begins it, so the auditor - which sees plans and runs - does not
	// see the contents of a backup (ADR-0058, question 164).
	ActionBrowseBackup Action = "admin:BrowseBackup"
	// ActionVerifyBackup allows having a backup read back and checked.
	ActionVerifyBackup Action = "admin:VerifyBackup"
	// ActionDeleteBackup allows deleting a backup that is not locked; it
	// needs the password of a console session as well.
	ActionDeleteBackup Action = "admin:DeleteBackup"
	// ActionStartRestore allows starting a restore. The initiator's own s3
	// rights on each target bucket are needed as well.
	ActionStartRestore Action = "admin:StartRestore"
	// ActionCancelRestore allows stopping a restore.
	ActionCancelRestore Action = "admin:CancelRestore"
	// ActionListRestores allows listing the restores.
	ActionListRestores Action = "admin:ListRestores"
	// ActionGetRestore allows reading a restore: its state and counts.
	ActionGetRestore Action = "admin:GetRestore"
	// ActionGetReplicationStatus allows reading how far the replication of
	// a bucket has come.
	ActionGetReplicationStatus Action = "admin:GetReplicationStatus"
	// ActionResyncReplication allows starting the walk that sends another
	// deployment what it lacks of a bucket.
	ActionResyncReplication Action = "admin:ResyncReplication"
	// ActionGetBucketReplicaMode allows reading whether a bucket is the
	// replica of another deployment's.
	ActionGetBucketReplicaMode Action = "admin:GetBucketReplicaMode"
	// ActionPutBucketReplicaMode allows making a bucket a replica and
	// promoting it.
	ActionPutBucketReplicaMode Action = "admin:PutBucketReplicaMode"
)

// The admin actions of the deployment's catalogue of tags (ADR-0018), asked
// on the resource "tag-definitions" (arn:cactusfs:admin:::tag-definitions)
// for the list and "tag-definition/<key>" for one definition. They are admin
// actions, so that "s3:*" - and a bucket policy - gives none of them: the
// catalogue is the deployment's, not a bucket's. Every built-in role may
// read it, to offer its tags when tagging; only the cluster-admin changes
// it.
const (
	// ActionListTagDefinitions allows listing the catalogue.
	ActionListTagDefinitions Action = "admin:ListTagDefinitions"
	// ActionGetTagDefinition allows reading one definition of the
	// catalogue.
	ActionGetTagDefinition Action = "admin:GetTagDefinition"
	// ActionPutTagDefinition allows adding a definition to the catalogue
	// and changing one.
	ActionPutTagDefinition Action = "admin:PutTagDefinition"
	// ActionDeleteTagDefinition allows removing a definition that no tag
	// rule names.
	ActionDeleteTagDefinition Action = "admin:DeleteTagDefinition"
)

// ActionPreviewObject allows having an object shown in the console: its
// bytes, checked and capped by the server, for the console to draw
// (ADR-0028). It is asked on the object, together with s3:GetObject (or
// s3:GetObjectVersion), which the caller must hold as well: a preview is
// never more than a download.
//
// It is an admin action, and not an S3 one, so that "s3:*" - and a bucket
// policy, which names S3 actions only and can open them to anyone - does not
// give it. And it does not begin with Get, although it reads: "admin:Get*"
// is what the built-in auditor holds, to look at how the deployment is run
// without reading any object, and a preview is the content of one.
//
// The user who committed the version shown may preview it without being
// allowed the action, unless a policy denies it to them: Decide says so,
// with Request.ObjectCreator.
const ActionPreviewObject Action = "admin:PreviewObject"

// The admin actions of releases and upgrades (ADR-0029), asked on the
// resource "updates" (arn:cactusfs:admin:::updates).
const (
	// ActionGetUpdates allows reading what this node knows of releases:
	// the running build, whether checks are on, what was found when, which
	// releases may be installed and how far an upgrade has come. It begins
	// with Get, so that the built-in auditor, which holds "admin:Get*",
	// has it.
	ActionGetUpdates Action = "admin:GetUpdates"
	// ActionCheckForUpdates allows having the node ask the update source
	// now. It reads, but it makes the deployment call out: it does not
	// begin with Get, and the auditor does not have it.
	ActionCheckForUpdates Action = "admin:CheckForUpdates"
	// ActionUpgradeCluster allows installing a release on the deployment:
	// replacing the code every node runs. Whoever holds it holds the
	// deployment, as whoever holds "admin:*" does; the request must also
	// carry the password of the console session that makes it, judged by
	// the server, and an API key can never make it.
	ActionUpgradeCluster Action = "admin:UpgradeCluster"
)

// The admin actions of the policy builder (ADR-0032).
const (
	// ActionGetPolicyCatalogue allows reading the catalogue of the policy
	// language - every grantable action, the condition keys, the resource
	// kinds and the limits of a document - asked on the resource
	// "policy-catalogue" (arn:cactusfs:admin:::policy-catalogue). It tells
	// nothing that the contract and the source do not. It begins with Get,
	// so the built-in auditor holds it by "admin:Get*"; the built-in
	// bucket-admin holds it by name, to build the policies of its buckets.
	ActionGetPolicyCatalogue Action = "admin:GetPolicyCatalogue"
	// ActionExplainAccess allows asking what another identity may do and
	// which statements decide it. It is asked on the resource "user/<name>"
	// of the user asked about - for an API key, of the key's owner - on
	// "user" for an access key that does not exist (as DeleteAPIKey asks, so
	// that a refusal tells nothing of the key), or on "anonymous" for a
	// caller without credentials. It discloses the permissions of others: it
	// does not begin with Get, so that of the built-in roles only the
	// cluster-admin holds it.
	ActionExplainAccess Action = "admin:ExplainAccess"
)

// ARN prefixes of the two kinds of resource a policy can name.
const (
	s3ARNPrefix    = "arn:aws:s3:::"
	adminARNPrefix = "arn:cactusfs:admin:::"
)

// The cluster actions: what the nodes of a cluster do to each other over
// node RPC. No user or API key is ever allowed them.
const (
	// ActionNodeRPC covers the calls nodes make in the course of their
	// work: reaching shards, the metadata leader and each other's state.
	ActionNodeRPC Action = "cluster:NodeRPC"
	// ActionRegisterNode records a node: where it is reached and what it
	// does.
	ActionRegisterNode Action = "cluster:RegisterNode"
	// ActionJoinNode adds a node to the metadata group.
	ActionJoinNode Action = "cluster:JoinNode"
	// ActionRemoveNode takes a node out of the cluster.
	ActionRemoveNode Action = "cluster:RemoveNode"
	// ActionReportReads hands in what a node counted of the reading of
	// objects (ADR-0016). A node reports its own counts only.
	ActionReportReads Action = "cluster:ReportReads"
)

// cluster reports whether the action is one of the cluster actions.
func (a Action) cluster() bool {
	return strings.HasPrefix(string(a), "cluster:")
}

// Resource names what an action applies to.
type Resource struct {
	// Node is the node a cluster action applies to, or empty.
	Node string
	// Admin names what an admin action applies to, as "<kind>/<name>":
	// "user/alice", "role/read-only", "audit", "metrics". Empty for
	// anything else.
	Admin string
	// Bucket is the bucket name, or empty for account-level actions.
	Bucket string
	// Key is the object key, or empty for bucket-level actions.
	Key string
	// Share is the ID of a file sent by email (ADR-0051), the resource of
	// ActionReceiveShare; empty for anything else. No policy can name it.
	Share string
}

// String returns the resource in ARN form.
func (r Resource) String() string {
	switch {
	case r.Node != "":
		return "arn:cactusfs:cluster:::node/" + r.Node
	case r.Share != "":
		return "arn:cactusfs:share:::share/" + r.Share
	case r.Admin != "":
		return adminARNPrefix + r.Admin
	case r.Bucket == "":
		return "arn:aws:s3:::*"
	case r.Key == "":
		return "arn:aws:s3:::" + r.Bucket
	default:
		return "arn:aws:s3:::" + r.Bucket + "/" + r.Key
	}
}

// Principal is an authenticated identity. The zero value is the anonymous
// principal, which has authenticated as nobody.
type Principal struct {
	// AccessKeyID is the key the request was signed with.
	AccessKeyID string
	// Root marks the deployment's root identity.
	Root bool
	// NodeID is set, and nothing else is, when the caller is a node of the
	// cluster: it proved possession of the node certificate that names it.
	NodeID string
	// NodeRevoked marks a node that was taken out of the cluster for good
	// (ADR-0030): its certificate is still one of the node CA, and it may
	// do nothing. Only node RPC sets it, from the replicated record of
	// revoked nodes.
	NodeRevoked bool
	// User is the name of the user the key belongs to; empty for root and
	// for nodes.
	User string
	// UserCreatedAt is when User was made, where the use case that
	// authenticated the principal read it: it tells a user apart from one
	// of the same name that was deleted before. It decides nothing about
	// what the principal may do.
	UserCreatedAt time.Time
	// Policies are the documents that say what the user may do: those of
	// every role held directly or through a group, resolved when the
	// request was authenticated.
	Policies []Document
	// PolicyNames are the names of the policies of Policies, in the same
	// order: PolicyNames[i] is the name of Policies[i]. They decide
	// nothing; an explanation cites a statement by them, and only when
	// there is one name for each document. They are held in memory only.
	PolicyNames []string
	// Boundary, when set, is the inline policy of the API key: the request
	// must be allowed by it as well.
	Boundary *Document
	// Session is where and how the request arrived; conditions test it.
	Session Session
	// Service is set, and nothing else is, when the node itself acts by a
	// standing instruction of the deployment and not for a caller: the
	// worker that carries out lifecycle rules is ServiceLifecycle, the
	// replicator ServiceReplication. No request can authenticate as a
	// service.
	Service string
	// LockedSession marks the user of a console session that has reached
	// its timeout and is kept because the user is uploading objects
	// (ADR-0027). Such a principal may store objects where the user may,
	// and nothing else: Decide says so. Only the session use case sets it;
	// no API key, node or service is ever locked.
	LockedSession bool
	// Share is set, and nothing else is, when the caller is the recipient
	// of a file sent by email (ADR-0051 item 6): the link's token and the
	// one-time password of that share authenticated it. Such a principal
	// may do ActionReceiveShare on that share and nothing else: Decide says
	// so. It is a capability, not an anonymous caller.
	Share string
}

// ServiceLifecycle is the service that carries out the lifecycle rules of
// buckets.
const ServiceLifecycle = "lifecycle"

// ServiceReplication is the service that sends the versions of buckets to
// another deployment (ADR-0026): it reads the version it sends, by its ID,
// and nothing else.
const ServiceReplication = "replication"

// serviceMay reports what a service may do. The lifecycle worker removes
// what rules say has expired - and nothing a lock keeps: lifting a retention
// is not among its actions, so no rule ever removes a retained version. The
// replicator reads a version named by its ID (s3:GetObjectVersion): it lists
// nothing, reads no current version by its key, and changes nothing here.
func serviceMay(service string, action Action) bool {
	switch service {
	case ServiceLifecycle:
		switch action {
		case ActionDeleteObject, ActionDeleteObjectVersion, ActionAbortMultipartUpload:
			return true
		}
	case ServiceReplication:
		return action == ActionGetObjectVersion
	}
	return false
}

// Session describes the connection a request arrived on.
type Session struct {
	// SourceIP is the address of the client; invalid when unknown.
	SourceIP netip.Addr
	// SecureTransport reports whether the request arrived over TLS.
	SecureTransport bool
	// RequestID identifies the request in logs and in the audit trail.
	RequestID string
	// Presigned says that the request was authenticated by a signature in
	// its URL: the principal is whoever signed the URL, and the caller is
	// whoever holds it.
	Presigned bool
}

// Name returns what the principal is called in logs.
func (p Principal) Name() string {
	if p.Service != "" {
		return "service/" + p.Service
	}
	if p.Share != "" {
		return "share/" + p.Share
	}
	if p.NodeID != "" {
		return "node/" + p.NodeID
	}
	if p.User != "" {
		return "user/" + p.User
	}
	return p.AccessKeyID
}

// Anonymous reports whether the principal is unauthenticated.
func (p Principal) Anonymous() bool {
	return p.AccessKeyID == "" && p.NodeID == "" && p.User == "" && p.Service == "" && p.Share == ""
}

// Request is one authorization question: may Principal perform Action on
// Resource?
type Request struct {
	Principal Principal
	Action    Action
	Resource  Resource
	// Now is the time of the decision; conditions on time test it.
	Now time.Time
	// BucketPolicy is the policy of the bucket the resource is in, if it
	// has one.
	BucketPolicy *BucketPolicy
	// ObjectCreator is who committed the object version the request is
	// about, as the version records it ("user/alice", "key/…", "root"),
	// or empty when it is not known. Only ActionPreviewObject looks at it:
	// the user it names owns the version, and may preview it unless a
	// policy denies it (ADR-0028). It is set by the use case from the
	// version it has resolved, never from what a caller sent, and is
	// never stored or sent anywhere.
	ObjectCreator string
	// Initiator is who started the activity the request is about, as
	// activity.Initiator.Owner names it ("user/alice"), or empty. Only
	// ActionGetActivity and ActionCancelActivity look at it: the user it
	// names owns the activity, and may see and stop it unless a policy
	// denies it (PLAN Goal AG). It is set by the use case from the activity,
	// only when the user is the one who started it (the same creation
	// time), never from what a caller sent.
	Initiator string
	// ShareSender is who sent the file by email the request is about
	// ("user/alice"), or empty (ADR-0051 item 11). Only
	// ActionListEmailShares, ActionGetEmailShare and ActionRevokeEmailShare
	// look at it: the user it names owns the share - for a list, the shares
	// the list is held to - and may list, read and revoke it unless a
	// policy denies it, an API key's own policy included. It is set by the
	// use case from the share, only when the caller is the user who sent it
	// (the same creation time), never from what a caller sent.
	ShareSender string
	// SubBucketPolicy is the policy of the registered sub-bucket the
	// request is in, if it has one (ADR-0017): the sub-bucket of
	// Resource.Key, or of ListPrefix for a listing. Decide checks that the
	// request is in it - a policy of another bucket or sub-bucket, or a
	// request it does not cover, is not consulted. For a caller who has not
	// authenticated only its Deny counts: it never lets one in.
	SubBucketPolicy *SubBucketPolicy
	// SubBucketPolicies are the policies of the other registered
	// sub-buckets the request is in (ADR-0039): a key of "a/b/c/k" is in
	// "a", "a/b" and "a/b/c", and each that is registered with a policy
	// has its say, outermost first. Each is consulted as SubBucketPolicy
	// is - only when the request is in it, and for a caller who has not
	// authenticated only its Deny - and together with it they are one
	// source: a Deny in any refuses, an Allow in any allows.
	SubBucketPolicies []*SubBucketPolicy
	// ListPrefix is the prefix of a listing (s3:ListBucket,
	// s3:ListBucketVersions, s3:ListBucketMultipartUploads), or empty. Only
	// a prefix that begins with a sub-bucket's name and a slash lets that
	// sub-bucket's policy have a say: "sub/" does, "sub" and "sub-x/" do
	// not.
	ListPrefix string
	// Follows, when set, is the request this one follows (PLAN Goal AB,
	// ADR-0038): a sub-bucket follows its bucket, so a request for one
	// that nothing allows - refused by the default deny, not by a Deny -
	// is decided as Follows is. It is set by the use case, never from
	// what a caller sent, and never nests: a Follows of a Follows is not
	// consulted.
	Follows *Request
}

// Source names where the answer to a Request came from, for the log of the
// decision (ADR-0017: three sources of permission are three places to look).
type Source string

// The sources of a decision.
const (
	// SourceNone is the default deny: nothing allowed the request.
	SourceNone Source = "none"
	// SourceRule is a rule of Decide itself, which no policy has a say in:
	// root, nodes, services, a locked session, an anonymous caller asking
	// what no policy can open to one.
	SourceRule Source = "rule"
	// SourceIdentity is the caller's own policies: those of their roles.
	SourceIdentity Source = "identity-policy"
	// SourceBucket is the policy of the bucket.
	SourceBucket Source = "bucket-policy"
	// SourceSubBucket is the policy of the sub-bucket the request is in.
	SourceSubBucket Source = "sub-bucket-policy"
	// SourceKeyBound is the inline policy of the API key, which did not
	// allow what the key's owner may do.
	SourceKeyBound Source = "api-key-policy"
	// SourceOwner is the ownership of an object version: its creator
	// previews it when no policy speaks of it (ADR-0028).
	SourceOwner Source = "owner"
)

// Decide answers an authorization request. The rule is default deny.
//
//   - Nobody is allowed anything without authenticating.
//   - Nodes of the cluster and the cluster actions belong to each other and
//     to nothing else.
//   - The root identity may do everything a user could be allowed. It exists
//     to set up and to recover a deployment; it has no policy to lose. That
//     includes the actions no wildcard grants (Action.byNameOnly): root
//     lifts a governance retention and commits a replica as it does
//     everything else, without a statement that names the action. What root
//     cannot do is what the state refuses to everybody - remove a version
//     under compliance, write a replica into a bucket that is none.
//   - A user may do what some policy allows and none denies. The policies
//     are three sources (ADR-0017): the user's own, the bucket's and the
//     sub-bucket's, for a key of a registered sub-bucket or a listing whose
//     prefix lies in one. An explicit Deny in any of them wins over every
//     Allow; an Allow in any of them allows.
//   - An API key with an inline policy may do what its owner may do AND the
//     inline policy allows: a key never exceeds its owner.
//   - The user who committed an object version (Request.ObjectCreator is
//     "user/<their name>") may preview it - ActionPreviewObject - when no
//     policy speaks of it: for that action and that user, silence counts
//     as an Allow. A Deny still refuses them, an API key's inline policy
//     must still allow the action, and no other action asks who made what.
//   - A locked session (Principal.LockedSession) may store objects, and
//     nothing else, whatever its user is allowed: every other action is
//     refused before a policy is read. Storing an object is then decided as
//     for the same user with a session that is not locked.
//   - A caller who has not authenticated is let in by the bucket's policy
//     alone, to read: never by a sub-bucket's, whose Deny refuses them all
//     the same.
//
// A refusal wraps domain.ErrAccessDenied - but the refusal of a locked
// session, which wraps domain.ErrSessionLocked and not ErrAccessDenied: it
// says nothing of what the user may do.
func Decide(req Request) error {
	_, _, err := evaluate(req, nil)
	return err
}

// Evaluate answers an authorization request as Decide does, and names the
// source of the answer: of an Allow, the first source that allowed it (the
// caller's own policies before the bucket's, the bucket's before the
// sub-bucket's); of a refusal, the source that denied it, or SourceNone when
// nothing allowed it. It is the projection of Explain: the same evaluation,
// with nothing collected.
func Evaluate(req Request) (Source, error) {
	source, _, err := evaluate(req, nil)
	return source, err
}

// evaluate is the one evaluation of a request: Decide, Evaluate and Explain
// are its views. With a nil collector it collects nothing and does nothing
// the decision does not need: a source stops at its first matching Deny, and
// the key's own policy is read only when the others allowed. With a
// collector every source that has a say is read whole - the bucket's of an
// anonymous caller also when the sub-bucket's has refused them - and the
// key's own policy whatever the others said. The source, the rule and the
// error are the same either way: what is read only for the collector is
// never weighed.
func evaluate(req Request, c *collector) (Source, Rule, error) {
	if req.Principal.LockedSession && req.Action != ActionPutObject {
		// First of all: no policy, no kind of principal and no kind of
		// action has a say in it.
		return SourceRule, RuleLockedSession, fmt.Errorf("%w: %s may not %s on %s until it is unlocked", domain.ErrSessionLocked, req.Principal.Name(), req.Action, req.Resource)
	}
	if req.Principal.Anonymous() {
		// Only the policy of a bucket lets anybody in unauthenticated,
		// and only to read. The policy of a sub-bucket allows nobody
		// anonymous, but its Deny holds for them as for anybody: a
		// private sub-bucket of a public bucket stays private.
		session := Context{SourceIP: req.Principal.Session.SourceIP, SecureTransport: req.Principal.Session.SecureTransport, Now: req.Now}
		subDenied := judgeSubBuckets(req, req.Resource.String(), session, c) == denied
		if subDenied && c == nil {
			return SourceSubBucket, "", fmt.Errorf("%w: anonymous principal may not %s on %s", domain.ErrAccessDenied, req.Action, req.Resource)
		}
		source, rule, bucket := SourceRule, RuleAnonymous, silent
		if req.BucketPolicy != nil && anonymousReadable(req.Action) {
			bucket = req.BucketPolicy.judge(req.Principal, req.Action, req.Resource.String(), session, c, SourceBucket)
			source, rule = SourceBucket, ""
			if bucket == silent {
				source = SourceNone
			}
		}
		switch {
		case subDenied:
			source, rule = SourceSubBucket, ""
		case bucket == allowed:
			return SourceBucket, "", nil
		}
		return source, rule, fmt.Errorf("%w: anonymous principal may not %s on %s", domain.ErrAccessDenied, req.Action, req.Resource)
	}
	refused := fmt.Errorf("%w: %s may not %s on %s", domain.ErrAccessDenied, req.Principal.Name(), req.Action, req.Resource)
	if share := req.Principal.Share; share != "" || req.Action == ActionReceiveShare {
		// The capability of a file sent by email (ADR-0051 item 6): a
		// share principal is that and nothing else, bound by no policy,
		// and may receive its own share and nothing more; nobody else -
		// root included - may receive one. Until the contract names a rule
		// of its own (PLAN AT.1), the answer is told as RuleNoUser's: a
		// principal of no user and no policy.
		p := req.Principal
		if share != "" && p.AccessKeyID == "" && !p.Root && p.NodeID == "" && p.User == "" && p.Service == "" &&
			req.Action == ActionReceiveShare && req.Resource == (Resource{Share: share}) {
			return SourceRule, RuleNoUser, nil
		}
		return SourceRule, RuleNoUser, refused
	}
	if service := req.Principal.Service; service != "" {
		// A service is that and nothing else, and is bound by no policy:
		// what it may do is fixed here.
		p := req.Principal
		if p.AccessKeyID == "" && !p.Root && p.NodeID == "" && p.User == "" && serviceMay(service, req.Action) {
			return SourceRule, RuleService, nil
		}
		return SourceRule, RuleService, refused
	}
	if node := req.Principal.NodeID; node != "" || req.Action.cluster() {
		// A node adds, records and removes itself only, and reports no
		// counts but its own. A node that was taken out of the cluster
		// does none of it, whatever certificate it shows.
		own := req.Action == ActionNodeRPC || req.Resource.Node == node
		if node != "" && !req.Principal.NodeRevoked && req.Principal.AccessKeyID == "" && !req.Principal.Root &&
			req.Principal.User == "" && req.Action.cluster() && own {
			return SourceRule, RuleNode, nil
		}
		return SourceRule, RuleNode, refused
	}
	if req.Principal.Root {
		if req.Principal.User != "" {
			return SourceRule, RuleRoot, refused
		}
		return SourceRule, RuleRoot, nil
	}
	if req.Principal.User == "" {
		return SourceRule, RuleNoUser, refused
	}
	ctx := Context{
		SourceIP: req.Principal.Session.SourceIP, SecureTransport: req.Principal.Session.SecureTransport,
		Now: req.Now, Username: req.Principal.User,
	}
	resource := req.Resource.String()
	if c != nil {
		c.name(req.Principal)
	}
	// The user's own policies, the bucket's and the sub-bucket's: any may
	// allow, and a Deny in any wins over every Allow. The sub-bucket's has
	// a say only in what it covers.
	verdicts := []struct {
		source  Source
		verdict verdict
	}{{SourceIdentity, judge(req.Principal.Policies, req.Action, resource, ctx, c, SourceIdentity)}, {SourceBucket, silent}, {SourceSubBucket, silent}}
	if req.BucketPolicy != nil {
		verdicts[1].verdict = req.BucketPolicy.judge(req.Principal, req.Action, resource, ctx, c, SourceBucket)
	}
	verdicts[2].verdict = judgeSubBuckets(req, resource, ctx, c)
	boundary := req.Principal.Boundary
	if c != nil && boundary != nil {
		// What the key's own policy says is told whatever the others
		// said; it is weighed below exactly as without a collector.
		c.key = &KeyPolicyVerdict{}
		c.key.Allowed = boundaryAllows(*boundary, req.Action, resource, ctx, c)
	}
	for _, v := range verdicts {
		if v.verdict == denied {
			return v.source, "", refused
		}
	}
	source := SourceNone
	for _, v := range verdicts {
		if v.verdict == allowed {
			source = v.source
			break
		}
	}
	if source == SourceNone && owns(req) {
		source = SourceOwner
	}
	if source == SourceNone && req.Action == ActionShareByEmail && !policiesSpeakOf(req, ActionShareByEmail) {
		// Whoever may read a version may send it by email when no policy
		// speaks of sending (Albie, 2026-12-21, open question 107): the
		// answer is that of reading it, and its source the one that lets
		// them read. A Deny of sending has refused above; an Allow of it
		// in any source, whatever its resource or condition, decides alone
		// (ADR-0053), so that a grant fenced by bucket or network stays so.
		read := req
		read.Action = ActionGetObjectVersion
		if readSource, _, err := evaluate(read, nil); err == nil {
			source = readSource
		}
	}
	if source == SourceNone {
		return SourceNone, "", refused
	}
	if boundary != nil {
		keyAllows := c != nil && c.key.Allowed
		if c == nil {
			keyAllows = boundaryAllows(*boundary, req.Action, resource, ctx, nil)
		}
		if !keyAllows {
			return SourceKeyBound, "", fmt.Errorf("%w: the API key's own policy does not allow %s on %s", domain.ErrAccessDenied, req.Action, req.Resource)
		}
	}
	return source, "", nil
}

// boundaryAllows reports whether an API key's own policy allows action on
// resource. Of s3:ShareByEmail, a policy silent about it allows it when it
// allows reading the version (open question 107), as the other sources do.
func boundaryAllows(boundary Document, action Action, resource string, ctx Context, c *collector) bool {
	verdict := judge([]Document{boundary}, action, resource, ctx, c, SourceKeyBound)
	if verdict == silent && action == ActionShareByEmail && !allowsSpeakOf(boundary.Statements, action) {
		verdict = judge([]Document{boundary}, ActionGetObjectVersion, resource, ctx, nil, SourceKeyBound)
	}
	return verdict == allowed
}

// policiesSpeakOf reports whether an Allow statement of any source that
// could apply to the request - the user's own policies, the bucket's
// statements about them, the policies of the sub-buckets that cover it -
// names action by an Action pattern, whatever its Resource or Condition.
func policiesSpeakOf(req Request, action Action) bool {
	for _, d := range req.Principal.Policies {
		if allowsSpeakOf(d.Statements, action) {
			return true
		}
	}
	if req.BucketPolicy != nil && req.BucketPolicy.speaksOf(req.Principal, action) {
		return true
	}
	if req.SubBucketPolicy != nil && req.SubBucketPolicy.covers(req) && req.SubBucketPolicy.policy.speaksOf(req.Principal, action) {
		return true
	}
	for _, p := range req.SubBucketPolicies {
		if p != nil && p.covers(req) && p.policy.speaksOf(req.Principal, action) {
			return true
		}
	}
	return false
}

// allowsSpeakOf reports whether an Allow among statements has an Action
// pattern that covers action.
func allowsSpeakOf(statements []Statement, action Action) bool {
	for i := range statements {
		s := &statements[i]
		if s.Effect != Allow {
			continue
		}
		for _, pattern := range s.Actions {
			if patternCovers(Allow, pattern, action) {
				return true
			}
		}
	}
	return false
}

// judgeSubBuckets says what the policies of the sub-buckets the request is
// in say of it, as one source (ADR-0039): denied when one denies it,
// allowed when none denies and one allows, silent otherwise. Without a
// collector it stops at the first Deny; with one, every policy is read
// whole, and each statement cited names its sub-bucket.
func judgeSubBuckets(req Request, resource string, ctx Context, c *collector) verdict {
	result := silent
	// The first is req.SubBucketPolicy, then req.SubBucketPolicies, read
	// by index so that a decision allocates nothing more for them.
	for i := -1; i < len(req.SubBucketPolicies); i++ {
		p := req.SubBucketPolicy
		if i >= 0 {
			p = req.SubBucketPolicies[i]
		}
		if p == nil {
			continue
		}
		if c != nil {
			c.subBucket = p.name
		}
		switch p.judge(req, resource, ctx, c) {
		case denied:
			if c == nil {
				return denied
			}
			result = denied
		case allowed:
			if result != denied {
				result = allowed
			}
		}
	}
	if c != nil {
		c.subBucket = ""
	}
	return result
}

// owns reports whether the request is the preview of an object version by
// the user who committed it (ADR-0028), the sight or stop of an activity
// by the user who started it (PLAN Goal AG), or the list, sight or
// revocation of a file sent by email by its sender (ADR-0051): what makes a policy's silence
// an Allow. Nothing but a user owns a version - a version committed with
// the root identity or by a node names no user - and nothing but a preview
// is decided by ownership.
func owns(req Request) bool {
	if req.Principal.User == "" {
		return false
	}
	switch req.Action {
	case ActionPreviewObject:
		return req.ObjectCreator == "user/"+req.Principal.User
	case ActionGetActivity, ActionCancelActivity:
		return req.Initiator == "user/"+req.Principal.User
	case ActionListEmailShares, ActionGetEmailShare, ActionRevokeEmailShare:
		return req.ShareSender == "user/"+req.Principal.User
	}
	return false
}

// RootCredential is the deployment's root API key as it is stored: the secret
// is sealed and can be opened only with the KMS.
type RootCredential struct {
	// AccessKeyID is the public half of the key.
	AccessKeyID string
	// Secret is the sealed secret half.
	Secret SealedSecret
	// CreatedAt is when the deployment was bootstrapped.
	CreatedAt time.Time
}

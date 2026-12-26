import createClient, { type Middleware } from 'openapi-fetch';

import { readCsrfToken, storeCsrfToken } from './csrf';
import type { components, paths } from './schema';

/** Where the management API is served, on the same origin as the console. */
export const API_BASE = '/api/v1';

type Schemas = components['schemas'];

/** What is linked to a bucket (PLAN Goal T). */
export type BucketLinks = Schemas['BucketLinks'];
/** A statement of a policy that names a bucket. */
export type LinkedStatement = Schemas['LinkedStatement'];

/** Problem details (RFC 9457), the body of every refusal. */
export type Problem = Schemas['Problem'];
/** The answer to signing in. */
export type Session = Schemas['Session'];
/** Who the API says is making the requests. */
export type Identity = Schemas['Identity'];
export type ServerVersion = Schemas['ServerVersion'];
/** A bucket. */
export type Bucket = Schemas['Bucket'];
/** What the list of buckets says of a bucket beyond its name, as far as the caller may see it. */
export type BucketDetails = Schemas['BucketDetails'];
/** One upload into or download from a bucket, as the list of buckets tells it. */
export type BucketActivityEntry = Schemas['BucketActivityEntry'];
/** How much a bucket holds. */
export type BucketUsage = Schemas['BucketUsage'];
/** The quota of a bucket and what counts against it; `quota_bytes` is absent when it has none. */
export type BucketQuota = Schemas['BucketQuota'];
/** The policy of a bucket; `document` is absent when it has none. */
export type BucketPolicy = Schemas['BucketPolicy'];
/** A sub-bucket of a bucket, as a list of them names it: without its policy. */
export type SubBucketSummary = Schemas['SubBucketSummary'];
/** A sub-bucket of a bucket and its policy; `policy` is absent when it has none of its own. */
export type SubBucket = Schemas['SubBucket'];
/** The deployment's settings of sub-buckets: how many levels they may nest (ADR-0039). */
export type SubBucketSettings = Schemas['SubBucketSettings'];
/** A tag of a bucket or of a version of an object: a key and a value. */
export type Tag = Schemas['Tag'];
/** The tags of a bucket, in key order. */
export type BucketTags = Schemas['BucketTags'];
/** The tags of a version of an object, in key order. */
export type ObjectTags = Schemas['ObjectTags'];
/** The key of a tag the store gives an upload itself, which no client sets (ADR-0054). */
export type AutomaticTagKey = Schemas['AutomaticTagKey'];
/** The rules for the tags of a bucket's objects (ADR-0018). */
export type TagRules = Schemas['TagRules'];
/** A tag every object of a bucket - or of one of its sub-buckets - must carry. */
export type RequiredTag = Schemas['RequiredTag'];
/** A tag the deployment defines for its users to pick (ADR-0018). */
export type TagDefinition = Schemas['TagDefinition'];
/** One page of an object listing. */
export type ObjectList = Schemas['ObjectList'];
/** What is known about one object. */
export type ObjectMetadata = Schemas['ObjectMetadata'];
/** Who uploaded an object and who downloaded it: best-effort counts. */
export type ObjectAccess = Schemas['ObjectAccess'];
/** What a listing says of who uploaded an object and how often it was downloaded. */
export type ObjectAccessSummary = Schemas['ObjectAccessSummary'];
/** Background work - a bulk deletion - that runs on a node after the request that started it (PLAN Goal AG). */
export type Activity = Schemas['Activity'];
/** What became of sub-buckets asked to be removed (PLAN Goal AW). */
export type SubBucketRemoval = Schemas['SubBucketRemoval'];
/** The activities of every node, with each node's load. */
export type ActivityList = Schemas['ActivityList'];
/** How busy a node is: what its background work gives way to. */
export type NodeLoad = Schemas['NodeLoad'];
/** A place backups go to (ADR-0058). */
export type BackupDestination = Schemas['BackupDestination'];
/** A backup destination as it is defined; the secret is write-only. */
export type BackupDestinationPut = Schemas['BackupDestinationPut'];
/** How a test of a backup destination went. */
export type BackupDestinationTestResult = Schemas['BackupDestinationTestResult'];
/** What an import of the backups in a connected destination's repository did. */
export type BackupImportResult = Schemas['BackupImportResult'];
/** A backup plan, with its next five runs. */
export type BackupPlan = Schemas['BackupPlan'];
/** A backup plan as it is defined. */
export type BackupPlanPut = Schemas['BackupPlanPut'];
/** A backup: a run of a plan. */
export type BackupRun = Schemas['BackupRun'];
/** A page of what a backup holds. */
export type BackupContents = Schemas['BackupContents'];
/** What a restore asks for. */
export type RestoreRequest = Schemas['RestoreRequest'];
/** A restore, and where it stands. */
export type Restore = Schemas['Restore'];
/** What a restore would do, changing nothing. */
export type RestoreDryRun = Schemas['RestoreDryRun'];
/** One page of what a search found. */
export type SearchResults = Schemas['SearchResults'];
/** A bucket, a sub-bucket or an object that a search found. */
export type SearchResult = Schemas['SearchResult'];
/** How many objects and sub-buckets are under one prefix of a bucket (PLAN BC.2). */
export type PrefixCount = Schemas['PrefixCount'];
/** A user. */
export type User = Schemas['User'];
/** A group. */
export type Group = Schemas['Group'];
/** A role. */
export type Role = Schemas['Role'];
/** A policy. */
export type Policy = Schemas['Policy'];
/** A policy document in the IAM policy language. */
export type PolicyDocument = Schemas['PolicyDocument'];
/** What a policy can say, as the answering node understands it (ADR-0032). */
export type PolicyCatalogue = Schemas['PolicyCatalogue'];
/** One action a policy can grant, as the catalogue gives it. */
export type CatalogueAction = Schemas['CatalogueAction'];
/** One condition key of the policy language, as the catalogue gives it. */
export type CatalogueConditionKey = Schemas['CatalogueConditionKey'];
/** One kind of resource a policy can name, and its template. */
export type CatalogueResource = Schemas['CatalogueResource'];
/** What a validation says of a policy document: its faults, and what each statement does. */
export type PolicyValidation = Schemas['PolicyValidation'];
/** One thing wrong with a policy document, and where it is. */
export type PolicyFault = Schemas['PolicyFault'];
/** What one statement of a valid document does, as the node classifies it. */
export type StatementAnalysis = Schemas['StatementAnalysis'];
/** The answer to "Who may do this?": what the authorizer decides for a subject, and why (ADR-0032). */
export type AccessExplanation = Schemas['AccessExplanation'];
/** A statement that had a say in a decision, named only where the caller may read its policy. */
export type CitedStatement = Schemas['CitedStatement'];
/** An API key, without its secret. */
export type APIKey = Schemas['APIKey'];
/** A new API key together with its secret, which is returned once. */
export type APIKeyCreated = Schemas['APIKeyCreated'];
/** The nodes and drives of the deployment. */
export type ClusterStatus = Schemas['ClusterStatus'];
/** What the background work of a node has done. */
export type MaintenanceStatus = Schemas['MaintenanceStatus'];
/** How every node of the deployment is configured, as the answering node could gather it. */
export type Settings = Schemas['Settings'];
/** What one node says of itself, or why it said nothing. */
export type NodeSettings = Schemas['NodeSettings'];
/** One setting of one node, as it may be shown. */
export type Setting = Schemas['Setting'];
/** One drive of a node: where it is and what it belongs to. */
export type DriveSettings = Schemas['DriveSettings'];
/** A directory a node stores in. */
export type SettingsVolume = Schemas['SettingsVolume'];
export type SettingsHostLocation = Schemas['SettingsHostLocation'];
/** The file system behind a directory, where the node can tell. */
export type SettingsFilesystem = Schemas['SettingsFilesystem'];
/** What may be said of a certificate a node serves. */
export type SettingsCertificate = Schemas['SettingsCertificate'];
/** A setting that should be the same on every node and is not. */
export type SettingsMismatch = Schemas['SettingsMismatch'];
/** One record of the audit trail. */
export type AuditRecord = Schemas['AuditRecord'];
/** One page of the audit trail. */
export type AuditPage = Schemas['AuditPage'];
/** What the answering node knows of releases, and how this deployment installs one. */
export type UpdatesView = Schemas['UpdatesView'];
/** A release the update source listed, and whether it may be installed. */
export type AvailableRelease = Schemas['AvailableRelease'];
/** Why a release may not be installed from the running one. */
export type UpgradeRefusal = Schemas['UpgradeRefusal'];
/** Why the last check for updates could not be read, as a class. */
export type UpdateCheckError = Schemas['UpdateCheckError'];
/** How this deployment installs a release. */
export type UpgradeMode = Schemas['UpgradeMode'];
/** Where the latest upgrade stands, as read from the deployment. */
export type UpgradeProgress = Schemas['UpgradeProgress'];
/** Where an upgrade stands, in one word. */
export type UpgradeState = Schemas['UpgradeState'];
/** One node in an upgrade. */
export type UpgradeNode = Schemas['UpgradeNode'];
/**
 * A place outside the deployment that it sends to (ADR-0023, ADR-0025), as
 * the API shows it: the origin of its endpoint and never its path, whether
 * it has a secret and never the secret.
 */
export type Target = Schemas['Target'];
/** A target as it is defined or changed: its secret and the whole URL are written here, never read back. */
export type TargetPut = Schemas['TargetPut'];
/** How the deployment proves who it is to a target, as it is written: the secret with it. */
export type TargetAuthPut = Schemas['TargetAuthPut'];
/** The answer to a definition or a change: the target, and the signing key when this request made one. */
export type TargetPutResult = Schemas['TargetPutResult'];
/** Delivery to one target, as the node that leads has it: a state, counts and the class of the last failure. */
export type TargetStatus = Schemas['TargetStatus'];
/** What a test of a target came to (ADR-0056): ok or failed, the class of the failure, the ID the receiver was sent and how long it took. */
export type TargetTestResult = Schemas['TargetTestResult'];
/** One rule of a bucket's notifications, as the API keeps it. */
export type NotificationRule = Schemas['NotificationRule'];
/** One rule of a bucket's notifications, as it is sent. */
export type NotificationRulePut = Schemas['NotificationRulePut'];
/** The notification rules of a bucket. */
export type BucketNotifications = Schemas['BucketNotifications'];
/** One lifecycle rule of a bucket (ADR-0013): what is removed under a prefix, and when. */
export type LifecycleRule = Schemas['LifecycleRule'];
/** The lifecycle rules of a bucket, in the order they were given. */
export type BucketLifecycle = Schemas['BucketLifecycle'];
/** One name transformation of a bucket (ADR-0044): which file names are copied into a sub-bucket of which bucket. */
export type TransformRule = Schemas['TransformRule'];
/** What a file name must be for a transformation to copy it: an item, a sequence of digits, an extension. */
export type NamePattern = Schemas['NamePattern'];
/** Who set a bucket's name transformations: the copies are made as them. */
export type TransformOwner = Schemas['TransformOwner'];
/** The name transformations of a bucket, in the order they were given, with who set them and when. */
export type BucketTransformations = Schemas['BucketTransformations'];
/** What one enabled rule makes of a name tried against the transformations of a bucket. */
export type TransformTest = Schemas['TransformTest'];
/**
 * One name transformation of any version (ADR-0044, ADR-0049): a scope, a
 * pattern or a name builder, and a target with an optional template.
 */
export type TransformRuleV2 = Schemas['TransformRuleV2'];
/** Which keys of a bucket a rule is about: a prefix, and whether nested sub-buckets are left out. */
export type TransformScope = Schemas['TransformScope'];
/** Where the copies of a rule go: a bucket, a sub-bucket, sub-buckets around the item, or a template. */
export type TransformTarget = Schemas['TransformTarget'];
/** What a file name must be for a rule to copy it, as ordered parts (ADR-0049). */
export type NameBuilder = Schemas['NameBuilder'];
/** One part of a file name's stem: a length or the rest, a class and a role. */
export type NamePart = Schemas['NamePart'];
/** The name transformations of a bucket, of every version, with who set them and when. */
export type TransformationRules = Schemas['TransformationRules'];
/** What one rule, or a draft, makes of a name tried (`/transformation-rules/test`). */
export type TransformRuleTest = Schemas['TransformRuleTest'];
/** How the name transformations of a bucket are getting on, as the node that leads has it. */
export type TransformStatus = Schemas['TransformStatus'];
/** How many objects a transformation did not copy, for one reason. */
export type TransformSkip = Schemas['TransformSkip'];
/** One page of the sub-buckets of a bucket, and where the next begins. */
export type SubBucketPage = Schemas['SubBucketPage'];
/** Where the versions of a bucket are copied to (ADR-0026): one target, one bucket there, and the rules. */
export type BucketReplication = Schemas['BucketReplication'];
/** One rule of a bucket's replication. */
export type ReplicationRule = Schemas['ReplicationRule'];
/** How far the replication of a bucket has come, as the node that leads has it. */
export type BucketReplicationStatus = Schemas['BucketReplicationStatus'];
/** The walk that sends another deployment what it lacks of a bucket. */
export type ReplicationResync = Schemas['ReplicationResync'];
/** Whether a bucket is the replica of another deployment's, and of which. */
export type BucketReplicaMode = Schemas['BucketReplicaMode'];
/** Where one version stands in replication, as `x-amz-replication-status` says it. */
export type ReplicationStatus = NonNullable<ObjectMetadata['replication_status']>;
/** Whether files can be sent by email now, and the bounds a sender meets (ADR-0051). */
export type EmailSharingAvailability = Schemas['EmailSharingAvailability'];
/** A security code mailed to the sender: what the send names it by, and the masked address it went to. */
export type EmailShareCodeIssued = Schemas['EmailShareCodeIssued'];
/** A file sent by email: the record of ADR-0051 item 11. */
export type EmailShare = Schemas['EmailShare'];
/** Where a file sent by email stands. */
export type EmailShareStatus = Schemas['EmailShareStatus'];
/** Settings › Sharing (ADR-0051 item 10). */
export type SharingSettings = Schemas['SharingSettings'];
/** What the recipient's page shows of a link. */
export type ReceiveFacts = Schemas['ReceiveFacts'];

/**
 * The header the API sets on an answer it did not make now but kept: the
 * answer it gave before to a request with the same Idempotency-Key.
 */
export const REPLAYED_HEADER = 'Idempotent-Replayed';

/** A request the API refused. It carries the problem the API described. */
export class ApiError extends Error {
  /** The problem as the API reported it. */
  readonly problem: Problem;
  /**
   * Whether the API said that this is an answer it kept, given again to the
   * Idempotency-Key it was first given for. Only the upload with progress
   * tells: no other call of the console is made twice with one key.
   */
  readonly replayed: boolean;
  /**
   * Whether this is a 401 to a request that was sent with tokens an unlock
   * has replaced since - sent before the unlock, answered after it. It says
   * only that those tokens are refused now, not that the session ended: the
   * request never reached the authorizer, and the same request sent again
   * carries the new tokens. Only the calls made with `api` tell.
   */
  readonly staleTokens: boolean;
  /**
   * After how many seconds the API said to send the request again
   * (`Retry-After`), when it said so. Only the calls made with `api` tell.
   */
  readonly retryAfter: number | undefined;

  constructor(problem: Problem, replayed = false, staleTokens = false, retryAfter?: number) {
    super(problem.title);
    this.name = 'ApiError';
    this.problem = problem;
    this.replayed = replayed;
    this.staleTokens = staleTokens;
    this.retryAfter = retryAfter;
  }
}

/**
 * Reads `Retry-After` as a number of whole seconds from now: given as
 * seconds, or as an HTTP date (`Mon, 09 Nov 2026 12:01:30 GMT`). Undefined when there is none, or none that
 * reads.
 */
export function readRetryAfter(value: string | null, now: number = Date.now()): number | undefined {
  if (value === null) {
    return undefined;
  }
  const text = value.trim();
  if (/^\d+$/.test(text)) {
    const seconds = Number(text);
    return Number.isSafeInteger(seconds) ? seconds : undefined;
  }
  // Only the date of HTTP (IMF-fixdate): Date.parse reads "-5" and "1.5" as dates too.
  if (!/^[A-Z][a-z]{2}, \d{2} [A-Z][a-z]{2} \d{4} \d{2}:\d{2}:\d{2} GMT$/.test(text)) {
    return undefined;
  }
  const at = Date.parse(text);
  if (Number.isNaN(at)) {
    return undefined;
  }
  return Math.max(0, Math.ceil((at - now) / 1000));
}

/**
 * What is known of a 401 the console was answered: which request it
 * answered, and how many passwords an unlock of the session was refused
 * (403) since the session was last unlocked or ended. It says why the
 * session ended only as far as that can be told from here: the API does
 * not say.
 */
export interface Unauthorized {
  /** The operation the 401 answered, as the contract names its path: `/session/unlock`, `/buckets/{bucket}/object`. */
  path: string;
  /** Its method. */
  method: string;
  /** How many passwords unlocking was answered "wrong" before. */
  wrongPasswords: number;
}

const unauthorizedListeners = new Set<(cause: Unauthorized) => void>();
const lockedListeners = new Set<() => void>();

/**
 * Calls the listener whenever the API answers 401, which means there is no
 * session (any more) - but for a 401 to a request that was sent with the
 * tokens of before an unlock and answered after it: that one says only that
 * those tokens are refused now, and is the error of whoever made the
 * request. Returns the function that removes the listener.
 */
export function onUnauthorized(listener: (cause: Unauthorized) => void): () => void {
  unauthorizedListeners.add(listener);
  return () => {
    unauthorizedListeners.delete(listener);
  };
}

/**
 * The code of the problem the API answers a locked session with, status 423:
 * the session reached its timeout while its user was uploading, and may
 * store objects, ask who it is, unlock and sign out, and nothing else.
 */
export const SESSION_LOCKED = 'SessionLocked';

/**
 * Calls the listener whenever the API answers 423 with the code
 * `SessionLocked`: the session is there, and locked. It is not a 401 and is
 * told to nobody who listens for one. Returns the function that removes the
 * listener.
 */
export function onLocked(listener: () => void): () => void {
  lockedListeners.add(listener);
  return () => {
    lockedListeners.delete(listener);
  };
}

/**
 * The code of the problem the API answers a change with, status 403, when
 * it did not carry the CSRF token of the session the cookie stands for now.
 * The cookie is the browser's and the token this tab's: another tab that
 * signed in or unlocked since gave the browser a session whose token this
 * tab does not hold. It says nothing of the session, which is there:
 * `GET /session` returns its token, and who it is.
 */
export const CSRF_REFUSED = 'CSRFTokenInvalid';

const csrfRefusedListeners = new Set<() => void>();

/**
 * Calls the listener whenever the API answers 403 with the code
 * `CSRFTokenInvalid`: the tab holds a CSRF token that is not the session's.
 * Returns the function that removes the listener.
 */
export function onCsrfRefused(listener: () => void): () => void {
  csrfRefusedListeners.add(listener);
  return () => {
    csrfRefusedListeners.delete(listener);
  };
}

/** Whether an error is the API's refusal of the CSRF token this tab sent. */
export function isCsrfRefusal(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 403 && error.problem.code === CSRF_REFUSED;
}

// Told of a 403 only when its problem says that it is the CSRF token that
// was refused: any other 403 is a denial, for whoever asked to show.
function tellIfCsrfRefused(body: unknown): void {
  if (isProblem(body) && body.code === CSRF_REFUSED) {
    for (const listener of csrfRefusedListeners) {
      listener();
    }
  }
}

/**
 * How many wrong passwords end a session that is being unlocked, as the API
 * has it (`unlockAttempts` in internal/app/sessions.go). The API counts the
 * passwords of unlocking and of installing a release (`POST /upgrade`)
 * together. The console only uses it to say why a session ended.
 */
export const UNLOCK_ATTEMPTS = 5;

// How many passwords unlocking was answered "wrong" since the session was
// last unlocked or ended.
let wrongPasswords = 0;

/**
 * How many passwords unlocking or installing a release was answered "wrong"
 * since the session was last unlocked or ended: the API ends the session at
 * UNLOCK_ATTEMPTS. It is for saying so, and decides nothing.
 */
export function wrongPasswordCount(): number {
  return wrongPasswords;
}

function tellUnauthorized(path: string, method: string): void {
  const cause: Unauthorized = { path, method, wrongPasswords };
  // The session is gone: what was counted of it is of no use any more.
  wrongPasswords = 0;
  for (const listener of unauthorizedListeners) {
    // A listener that throws stops neither the others nor the request that
    // was answered 401: that request is settled by whoever sent it (M.5).
    try {
      listener(cause);
    } catch {
      // Nothing more to do with it here.
    }
  }
}

// Told of a 423 only when its problem says that it is the session that is
// locked: the status alone may come to mean something else one day.
function tellIfLocked(body: unknown): void {
  if (isProblem(body) && body.code === SESSION_LOCKED) {
    for (const listener of lockedListeners) {
      try {
        listener();
      } catch {
        // As tellUnauthorized: one listener stops nothing else.
      }
    }
  }
}

/** The path of unlocking, as the contract names it. */
export const UNLOCK_PATH = '/session/unlock';

/** The path of installing a release, as the contract names it: `POST` asks for the password again. */
export const UPGRADE_PATH = '/upgrade';

/** The path of sending a file by email, as the contract names it: `POST` asks for the password again (ADR-0051). */
export const EMAIL_SHARE_PATH = '/email-shares';

/**
 * Whether a 401 answered a request that carried the session user's password
 * - an unlock, or installing a release - so that the session may have been
 * ended by the API for too many wrong ones. The API says not why in the 401
 * (`Unauthenticated` either way); the count of wrong passwords tells.
 */
export function answeredPassword(cause: Unauthorized): boolean {
  return (
    cause.path === UNLOCK_PATH ||
    (cause.path === UPGRADE_PATH && cause.method === 'POST') ||
    (cause.path === EMAIL_SHARE_PATH && cause.method === 'POST')
  );
}

/**
 * How long an unlock is waited for. A server that has not answered by then
 * is taken as one that could not be reached: the unlock is given up (its
 * request aborted), whatever waited for it is sent, and the lock says so and
 * can be tried again. Without it, an unlock that hangs would hold every
 * upload and every request back for as long as it hangs.
 */
export const UNLOCK_TIMEOUT_MS = 20_000;

// The unlock that is on its way, if one is; it never rejects. Unlocking
// changes the session token and the CSRF token, and the ones before are
// refused from the moment the API has done it - a moment before the console
// has the new ones. A request sent in between would carry the old ones and
// be answered 401, which reads as "the session has ended" and would end the
// uploads the user just typed a password to keep. So nothing else is sent
// while an unlock is on its way: it waits here, and goes with the new tokens.
// For no longer than UNLOCK_TIMEOUT_MS; and signing out never waits.
let unlocking: Promise<void> | null = null;

// The unlock on its way, if one is: `abandoned` once the user signed out
// while it was, so that its answer, should it still come, is not kept.
let pendingUnlock: { abandoned: boolean } | null = null;

// Which tokens are the session's now: a number that goes up whenever an
// unlock gives the session new ones. Every request is stamped with it as it
// is sent, so that a 401 to a request that carried tokens of before - sent
// before an unlock, answered after it - is told from a session that ended.
let generation = 0;
// The stamps of the requests of `api` that have been sent and not answered,
// by the id the client gives each.
const sentWith = new Map<string, number>();
// The answers of `api` that were a 401 to tokens an unlock has replaced
// since: unwrap marks the error it makes of one (`staleTokens`).
const staleAnswers = new WeakSet<Response>();

const IDEMPOTENT_METHODS = new Set(['POST', 'PUT', 'DELETE']);

// What the API asks of a request made with a session: see sessionMiddleware.
function dress(request: Request): Request {
  // A token set by whoever made the request is left as it is: see signOut.
  if (request.method !== 'GET' && !request.headers.has('X-CSRF-Token')) {
    const token = readCsrfToken();
    if (token !== null) {
      request.headers.set('X-CSRF-Token', token);
    }
  }
  if (IDEMPOTENT_METHODS.has(request.method)) {
    request.headers.set('Idempotency-Key', crypto.randomUUID());
  }
  return request;
}

// Adds what the API asks of a session: the CSRF token on every request that is
// not a GET, and a fresh Idempotency-Key on every request that changes
// something. A 401 is reported to whoever listens, so that the sign-in screen
// can take over - unless the request was sent with tokens an unlock has
// replaced since; a 423 that says the session is locked to whoever listens
// for that, so that the lock can.
const sessionMiddleware: Middleware = {
  onRequest({ request, schemaPath, id }) {
    const send = () => {
      const dressed = dress(request);
      sentWith.set(id, generation);
      return dressed;
    };
    // Signing out is never held back: it must always be possible.
    const signingOut = schemaPath === '/session' && request.method === 'DELETE';
    if (unlocking === null || schemaPath === UNLOCK_PATH || signingOut) {
      return send();
    }
    // The token is read once the unlock is over: it is the new one then.
    return unlocking.then(send);
  },
  onResponse({ response, schemaPath, request, id }) {
    const sent = sentWith.get(id);
    sentWith.delete(id);
    if (response.status === 401) {
      const judge = () => {
        if (sent === undefined || sent === generation) {
          tellUnauthorized(schemaPath, request.method);
        } else {
          staleAnswers.add(response);
        }
      };
      // A 401 that comes while an unlock is on its way may be to the tokens
      // that unlock has just replaced at the API, before the console has the
      // new ones: it is judged once the unlock is over. The unlock's own 401
      // is judged at once - it is the end of the session - and so is the
      // sign-out's, which never waits for an unlock.
      const signingOut = schemaPath === '/session' && request.method === 'DELETE';
      if (unlocking !== null && schemaPath !== UNLOCK_PATH && !signingOut) {
        return unlocking.then(judge).then(() => undefined);
      }
      judge();
    } else if (response.status === 423) {
      // A copy is read, so that the answer itself is left for whoever asked.
      return response
        .clone()
        .json()
        .then(tellIfLocked, () => undefined)
        .then(() => undefined);
    } else if (response.status === 403) {
      // The same: and a refused CSRF token is told to whoever listens, so
      // that the console asks for the session's token and who it is.
      return response
        .clone()
        .json()
        .then(tellIfCsrfRefused, () => undefined)
        .then(() => undefined);
    }
    return undefined;
  },
  onError({ id }) {
    sentWith.delete(id);
    return undefined;
  },
};

/** The code of the API's 429 when the deployment's request throttle held a request back (ADR-0059). */
export const THROTTLED = 'Throttled';
/** How many times a request the throttle held back is sent again before its refusal is shown. */
export const THROTTLE_RETRIES = 3;
/** The longest `Retry-After`, in seconds, the console waits for before it sends a request again; a longer one is shown. */
export const THROTTLE_WAIT_MOST = 10;

/**
 * Whether a request may be sent again after the throttle held it back
 * (ADR-0059 item 30): a read, or a change that carries an Idempotency-Key -
 * the API admits a request before it looks at the key, so nothing was kept
 * under it, and a change that went through once is never made twice.
 */
export function retriesWhenThrottled(method: string, headers: Headers): boolean {
  return method === 'GET' || method === 'HEAD' || headers.has('Idempotency-Key');
}

// Waits, and no longer than until the signal is aborted.
function waitOrStop(ms: number, signal: AbortSignal | undefined): Promise<void> {
  return new Promise((resolve) => {
    const done = () => {
      clearTimeout(timer);
      signal?.removeEventListener('abort', done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal?.addEventListener('abort', done, { once: true });
  });
}

// Whether an answer is the throttle's 429, read from a copy so that the
// answer itself is left for whoever asked.
async function throttledAnswer(response: Response): Promise<boolean> {
  if (response.status !== 429) {
    return false;
  }
  try {
    const body: unknown = await response.clone().json();
    return isProblem(body) && body.code === THROTTLED;
  } catch {
    return false;
  }
}

/**
 * Sends a request of `api`, and sends it again - at most THROTTLE_RETRIES
 * times, after the `Retry-After` the API names (1 s when it names none) -
 * while the deployment's throttle holds it back with 429 `Throttled`, if it
 * may be sent again (retriesWhenThrottled) and the wait is at most
 * THROTTLE_WAIT_MOST seconds. Every attempt is the same request: the same
 * Idempotency-Key and the same body. Then the last answer is the answer.
 */
export async function fetchRetryingThrottled(request: Request): Promise<Response> {
  const retries = retriesWhenThrottled(request.method, request.headers);
  for (let attempt = 0; ; attempt += 1) {
    const response = await globalThis.fetch(retries ? request.clone() : request);
    if (!retries || attempt >= THROTTLE_RETRIES || !(await throttledAnswer(response))) {
      return response;
    }
    const wait = readRetryAfter(response.headers.get('Retry-After')) ?? 1;
    if (wait > THROTTLE_WAIT_MOST || request.signal.aborted) {
      return response;
    }
    await waitOrStop(Math.max(wait, 1) * 1000, request.signal);
    if (request.signal.aborted) {
      return response;
    }
  }
}

/**
 * The client of the management API, generated from api/openapi/admin.yaml.
 * Every call the console makes goes through it. A request the deployment's
 * throttle holds back is sent again as fetchRetryingThrottled says.
 */
export const api = createClient<paths>({
  baseUrl: API_BASE,
  credentials: 'same-origin',
  // fetch is looked up on every call rather than once, so that a test can replace it.
  fetch: (request) => fetchRetryingThrottled(request),
});
api.use(sessionMiddleware);

function isProblem(value: unknown): value is Problem {
  return typeof value === 'object' && value !== null && typeof (value as Problem).title === 'string';
}

/**
 * Awaits a call made with `api` and returns its data, or throws an ApiError
 * that holds the problem the API reported. An answer that is not
 * problem+json (a proxy's error page, say) becomes a problem with the HTTP
 * status as its title.
 */
export async function unwrap<T>(
  call: Promise<{ data?: T; error?: unknown; response: Response }>,
): Promise<T> {
  const { data, error, response } = await call;
  if (response.ok) {
    return data as T;
  }
  const stale = staleAnswers.has(response);
  const retryAfter = readRetryAfter(response.headers.get('Retry-After'));
  if (isProblem(error)) {
    throw new ApiError(error, false, stale, retryAfter);
  }
  throw new ApiError(
    {
      type: 'about:blank',
      title: `The server answered ${response.status} ${response.statusText}`.trim(),
      status: response.status,
      code: 'UnexpectedResponse',
    },
    false,
    stale,
    retryAfter,
  );
}

/**
 * Asks the answering node to ask its update source for releases now
 * (`POST /updates/check`), and returns what it knows then. The request has
 * no body, and says `Content-Type: application/json` all the same, as every
 * POST of the API must. A deployment without an update source answers 409
 * (`UpdatesOff`); a node that asked less than a minute ago 429, with
 * `Retry-After` in the error's `retryAfter`.
 */
export function checkForUpdates(): Promise<UpdatesView> {
  return unwrap(api.POST('/updates/check', { headers: { 'Content-Type': 'application/json' } }));
}

/**
 * Asks the deployment to install a release (`POST /upgrade`), with the
 * password of the session's user typed again: the SERVER judges it, in this
 * very request, and decides whether the caller may. Resolves to the progress
 * once the upgrade has begun (202). The password is sent once and kept
 * nowhere: not here, not in the error of a refusal.
 */
export function startUpgrade(version: string, password: string): Promise<UpgradeProgress> {
  return unwrap(api.POST(UPGRADE_PATH, { body: { version, password } })).catch((error: unknown) => {
    // The API counts a wrong password here with those of unlocking, and ends
    // the session at UNLOCK_ATTEMPTS: so does the console's count. A 403 is
    // also the answer to a caller who may not install - the API asks that
    // first, and then does not look at the password - and is counted all the
    // same: it is only ever said, never decided on.
    if (error instanceof ApiError && error.problem.status === 403 && error.problem.code === 'AccessDenied') {
      wrongPasswords += 1;
    }
    throw error;
  });
}

/**
 * Sends a file by email (`POST /email-shares`, ADR-0051): the destination,
 * the password of the session's user typed again and the security code that
 * was mailed to them, judged together by the SERVER. Resolves to the share,
 * `preparing`. A refusal of the password or the code is one 403
 * `AccessDenied`, which the API counts with the wrong passwords of unlocking
 * when it was the password: so does the console's count, which only says
 * why a session ended and decides nothing. The password and the code are
 * sent once and kept nowhere.
 */
export function sendEmailShare(body: Schemas['EmailShareSend']): Promise<EmailShare> {
  return unwrap(api.POST(EMAIL_SHARE_PATH, { body })).catch((error: unknown) => {
    if (error instanceof ApiError && error.problem.status === 403 && error.problem.code === 'AccessDenied') {
      wrongPasswords += 1;
    }
    throw error;
  });
}

/**
 * Unlocks the session with the password of its user. The API gives the
 * session a new token - the cookie - and a new CSRF token, and refuses the
 * ones it had: the new CSRF token is kept here, before the answer is handed
 * on, so that whatever is sent next carries it. Until then nothing else is
 * sent but a sign-out; see `unlocking`.
 *
 * A password that is not accepted is an ApiError of status 403, too many
 * attempts one of 429, and both leave the session as it was. A 401 means the
 * session has ended, and is told to whoever listens for that. An unlock not
 * answered within UNLOCK_TIMEOUT_MS is given up: an ApiError of status 0, as
 * a connection that failed is, and nothing waits for it any more. The
 * password is sent once and kept nowhere.
 */
export function unlock(password: string): Promise<Session> {
  // `abandoned`: the user signed out while it was on its way. `late`: it was
  // given up at UNLOCK_TIMEOUT_MS. Either way its answer, should it still
  // come, renews nothing here. `began`: the tokens it began with, so that a
  // late answer speaks only of the session it was sent for; `told`: that it
  // spoke, once (PLAN M.5).
  const attempt = { abandoned: false, late: false, began: readCsrfToken(), told: false };
  pendingUnlock = attempt;
  const stop = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      attempt.late = true;
      givenUp = true;
      stop.abort();
      reject(
        new ApiError({
          type: 'about:blank',
          title: 'The server did not answer in time',
          status: 0,
          code: 'UnexpectedResponse',
        }),
      );
    }, UNLOCK_TIMEOUT_MS);
  });
  const answered = unwrap(api.POST(UNLOCK_PATH, { body: { password }, signal: stop.signal })).then(
    (session) => {
      if (attempt.abandoned || attempt.late) {
        // The user signed out while this was on its way, or the console gave
        // it up and said the server could not be reached - and the API
        // carried it out all the same: the session lives on under the tokens
        // of this answer, which nothing here holds. It is ended with them,
        // and they are kept nowhere. Of one that was given up the console is
        // then told that the session ended: the tokens it has were replaced.
        const late = attempt.late && !attempt.abandoned;
        void unwrap(api.DELETE('/session', { headers: { 'X-CSRF-Token': session.csrf_token } }))
          .catch(() => undefined)
          .then(() => {
            // Only of the session it was sent for - this tab holds the token
            // it began with, not one of a session signed in to or unlocked
            // since - and only once.
            if (late && !attempt.told && attempt.began !== null && attempt.began === readCsrfToken()) {
              attempt.told = true;
              tellUnauthorized('/session', 'DELETE');
            }
          });
        throw new ApiError({ type: 'about:blank', title: 'Signed out', status: 401, code: 'SignedOut' });
      }
      storeCsrfToken(session.csrf_token);
      generation += 1;
      wrongPasswords = 0;
      givenUp = false;
      return session;
    },
    (error: unknown) => {
      // A refused CSRF token is no word on the password: the API did not
      // look at it.
      if (error instanceof ApiError && error.problem.status === 403 && !isCsrfRefusal(error)) {
        wrongPasswords += 1;
      }
      throw error;
    },
  );
  // An answer that comes after the unlock was given up is handled above,
  // and its failure is nobody's to hear.
  answered.catch(() => undefined);
  const call = Promise.race([answered, late]).finally(() => {
    clearTimeout(timer);
    if (pendingUnlock === attempt) {
      pendingUnlock = null;
    }
  });
  const over = call.then(
    () => undefined,
    () => undefined,
  );
  unlocking = over;
  void over.then(() => {
    if (unlocking === over) {
      unlocking = null;
    }
  });
  return call;
}

// Whether an unlock was given up since this was last asked (PLAN M.5): its
// answer may yet have reached the browser - the new cookie in its headers -
// though its body, and the CSRF token in it, never did.
let givenUp = false;

/**
 * Whether an unlock was given up at UNLOCK_TIMEOUT_MS and not settled since.
 * The console then asks `GET /session`, and a session that answers unlocked
 * without a CSRF token - the one the unlock renewed, whose token never
 * arrived - is ended as one the console holds no token for is. Asking does
 * not settle it: forgetUnlockGivenUp does, once a session answered unlocked,
 * so that an answer of "locked" that comes before the server carried the
 * unlock out leaves it to the next one.
 */
export function unlockWasGivenUp(): boolean {
  return givenUp;
}

/** Settles an unlock that was given up: see unlockWasGivenUp. */
export function forgetUnlockGivenUp(): void {
  givenUp = false;
}

/**
 * Ends the session: `DELETE /session`, sent at once. It never waits for an
 * unlock that is on its way - signing out must always be possible - and so
 * may carry the tokens that unlock is about to replace: the API may then
 * carry the unlock out after it, and the session would live on under the new
 * ones. So that unlock is abandoned: should it succeed, its tokens are not
 * kept and the session it renewed is ended in turn.
 *
 * A sign-out refused for its CSRF token - the browser's session is one that
 * another tab began or unlocked since - is sent once more with the token
 * `GET /session` returns: the session is the browser's, and so is signing
 * out of it.
 *
 * Resolves to null when the API signed the session out, and to why not when
 * it did not; it never rejects.
 */
export function signOut(): Promise<unknown> {
  if (pendingUnlock !== null) {
    pendingUnlock.abandoned = true;
  }
  const end = () => unwrap(api.DELETE('/session'));
  return end()
    .catch(async (error: unknown) => {
      if (!isCsrfRefusal(error)) {
        throw error;
      }
      const identity = await unwrap(api.GET('/session'));
      if (identity.csrf_token === undefined) {
        throw error;
      }
      storeCsrfToken(identity.csrf_token);
      return end();
    })
    .then(
      () => null,
      (error: unknown) => error,
    );
}

/**
 * The address an object is downloaded from. It is a plain same-origin link:
 * the session cookie authenticates it and the browser streams it to disk.
 */
export function objectDownloadUrl(bucket: string, key: string): string {
  const path: keyof paths = '/buckets/{bucket}/object';
  const query = new URLSearchParams({ key });
  return `${API_BASE}${path.replace('{bucket}', encodeURIComponent(bucket))}?${query.toString()}`;
}


/** What an upload in progress reports: bytes sent, of how many. */
export type UploadProgress = (sent: number, total: number) => void;

/**
 * Uploads a file as an object and reports how far it is. fetch cannot say how
 * much of a request body has been sent, so this one call is made with
 * XMLHttpRequest - to the same operation of the same contract, with what the
 * session middleware adds to every other call: the CSRF token, an
 * Idempotency-Key, the session cookie, the report of a 401 and of a locked
 * session, and the wait for an unlock that is on its way. A failure of the
 * connection is an ApiError of status 0.
 *
 * So is a 401 to an upload that was sent with the tokens of before an unlock
 * and answered after it: the API refused those tokens, not the session, and
 * the upload engine makes such an attempt again - with the same
 * Idempotency-Key, which nothing was stored under, and the new tokens - as
 * it does one whose connection failed. It is not told as a 401, and its
 * error has `staleTokens` set. A 401 that comes while an unlock is on its
 * way is judged once the unlock is over: one of these if the unlock gave
 * new tokens, the end of the session if it did not.
 *
 * `tagging`, when it is given and not empty, is sent as `X-CactusFS-Tagging`:
 * the tags of the version, as a URL query string. Whether they may be given,
 * and whether they keep to the bucket's tag rules, is the API's to say.
 *
 * An upload whose `signal` is aborted is given up: the request is aborted and
 * the promise rejects with an ApiError of status 0, "The upload was stopped".
 * Whoever aborted tells that from a failure by looking at the signal.
 *
 * Every request says how large the file is, as `X-CactusFS-Content-Length`
 * (PLAN Goal BK): the API refuses a body that is not that size with 400
 * `IncompleteBody` and stores nothing. An upload counts as stored only when
 * the `size` the API answers is the file's; another size rejects with an
 * ApiError of code UPLOAD_NOT_WHOLE, "Stored N bytes of M: the upload was not
 * whole", and a 2xx without a size with one of code `UnexpectedResponse`. When the upload had to be sent again under another Idempotency-Key
 * (see backgroundFetchStall), `onRekey` is told the key, so that a later
 * attempt at the same upload uses it.
 */
export function uploadObjectWithProgress(
  bucket: string,
  key: string,
  file: File,
  onProgress: UploadProgress,
  idempotencyKey: string = crypto.randomUUID(),
  signal?: AbortSignal,
  tagging?: string,
  onRekey?: (idempotencyKey: string) => void,
): Promise<ObjectMetadata> {
  const path: keyof paths = '/buckets/{bucket}/object';
  const query = new URLSearchParams({ key });
  const url = `${API_BASE}${path.replace('{bucket}', encodeURIComponent(bucket))}?${query.toString()}`;
  // The request is made at once, as it always was - unless an unlock is on
  // its way: then once that is over, with the tokens it left. Where the
  // browser offers Background Fetch it carries the upload, which then goes
  // on when the tab is closed (PLAN Goal AG); where it does not, or refuses
  // this request, it is sent from the page.
  //
  // The file is read whole first (PLAN BK.5): a browser that cannot read it
  // from the disk sends fewer bytes than it says, which the proxy in front
  // of the API refuses with a bare 400 (Chrome on macOS, 2026-12-24). A file
  // that cannot be read is not sent, and the user is told in words.
  const send = (whole: File) => {
    const fromPage = (withKey: string) => sendObject(url, whole, onProgress, withKey, signal, tagging);
    return typeof navigator !== 'undefined' && 'serviceWorker' in navigator
      ? sendInBackground(url, whole, onProgress, idempotencyKey, signal, tagging).then((sent) => {
          if ('stored' in sent) {
            return sent.stored;
          }
          if (sent.fromPage !== idempotencyKey) {
            onRekey?.(sent.fromPage);
          }
          return fromPage(sent.fromPage);
        })
      : fromPage(idempotencyKey);
  };
  const go = () => readWhole(file).then(send);
  return unlocking === null ? go() : unlocking.then(go);
}

/** The code of the ApiError of a file the browser could not read whole from the disk. Made by the console. */
export const FILE_NOT_READABLE = 'FileNotReadable';

/**
 * The code of the ApiError of an upload the proxy in front of the API
 * refused because fewer bytes came than the request said. Made by the console.
 */
export const UPLOAD_CUT_SHORT = 'UploadCutShort';

/**
 * Files up to this size are copied into memory before they are sent, so that
 * the body is the bytes read and nothing the disk can still take away (PLAN
 * BK.5). Four uploads go at once (UPLOADS_AT_ONCE), so at most 128 MiB is held.
 * A larger file is sent from the disk as it always was: reading it through
 * first would not keep the disk from failing later, and would read it twice.
 */
export const READ_WHOLE_IN_MEMORY = 32 * 1024 * 1024;

/** The ApiError of a file the browser could not read whole from the disk. */
function notReadable(file: File): ApiError {
  return new ApiError({
    type: 'about:blank',
    title: `This browser could not read ${file.name} whole from your disk - it may have changed or moved since you chose it. Choose it again and upload it.`,
    status: 0,
    code: FILE_NOT_READABLE,
  });
}

// Copies a file of up to READ_WHOLE_IN_MEMORY into memory before it is sent.
// It resolves to the file to send, or rejects with FILE_NOT_READABLE when the
// browser cannot read all of it.
async function readWhole(file: File): Promise<File> {
  if (file.size > READ_WHOLE_IN_MEMORY || typeof file.arrayBuffer !== 'function') {
    return file;
  }
  let bytes: ArrayBuffer;
  try {
    bytes = await file.arrayBuffer();
  } catch {
    throw notReadable(file);
  }
  if (bytes.byteLength !== file.size) {
    throw notReadable(file);
  }
  const copy = new File([bytes], file.name, { type: file.type, lastModified: file.lastModified });
  // The folder the file came from is its own, not the copy's.
  Object.defineProperty(copy, 'webkitRelativePath', { value: file.webkitRelativePath });
  return copy;
}

/**
 * The code of the ApiError of an upload the API answered as stored with
 * another size than the file's: it was not stored whole. Made by the console,
 * never by the API, whose own refusal of a body that is not the file is 400
 * `IncompleteBody` (UPLOAD_INCOMPLETE).
 */
export const UPLOAD_NOT_WHOLE = 'UploadNotWhole';

/** The problem code of the API's refusal of an upload whose body is not the size of the file. */
export const UPLOAD_INCOMPLETE = 'IncompleteBody';

/** The header that tells the API how large the file of an upload is. */
export const FILE_LENGTH_HEADER = 'X-CactusFS-Content-Length';

/**
 * The header that tells the API the path of the file an upload sends, for
 * its automatic tags `original_filepath` and `original_filename`, the last
 * part of that path (ADR-0054).
 */
export const ORIGINAL_PATH_HEADER = 'X-CactusFS-Original-Path';

/**
 * The value of ORIGINAL_PATH_HEADER for a file: as much of its path as a
 * browser gives a page, percent-encoded. A browser never tells a page where
 * a file is on the user's disk: of a file picked from a folder it gives the
 * path below that folder (`webkitRelativePath`, "Holiday/2026/beach.jpg"),
 * of any other only its name. The API makes the tag of it; nothing is
 * decided here.
 */
export function originalPathOf(file: File): string {
  // Some engines (and test DOMs) have no webkitRelativePath at all.
  const relative: string | undefined = file.webkitRelativePath;
  return encodeURIComponent(relative !== undefined && relative !== '' ? relative : file.name);
}

/**
 * What the API answered an upload with, as stored, when it is the whole
 * file: its `size` is the file's. Another size is an ApiError of
 * UPLOAD_NOT_WHOLE that says how much was stored, of how much; no size at all
 * is one of `UnexpectedResponse`.
 */
function storedWhole(body: unknown, file: File, status: number): ObjectMetadata {
  const size = typeof body === 'object' && body !== null ? (body as { size?: unknown }).size : undefined;
  if (typeof size !== 'number') {
    // No answer of this API: what was stored, if anything, is not known.
    // It is not taken for "not whole", which would send the file again
    // under a new key and could store it twice.
    throw new ApiError({
      type: 'about:blank',
      title: `The server answered ${String(status)} without the size it stored`,
      status,
      code: 'UnexpectedResponse',
    });
  }
  if (size !== file.size) {
    throw new ApiError({
      type: 'about:blank',
      title: `Stored ${String(size)} bytes of ${String(file.size)}: the upload was not whole`,
      status,
      code: UPLOAD_NOT_WHOLE,
    });
  }
  return body as ObjectMetadata;
}

// How many uploads Background Fetch has taken and not yet finished: those go
// on when the tab is closed. Any other upload on its way - waiting for its
// turn, pausing before a retry, sent from the page - does not.
let carried = 0;

/**
 * How many uploads the browser carries now through Background Fetch, which
 * go on after the tab is closed.
 */
export function uploadsCarried(): number {
  return carried;
}

/**
 * How long an upload carried by Background Fetch may go without progress
 * before the page sends it itself. Some browsers take the request and then
 * never send it (Chrome on macOS, 2026-12-17: 0 bytes of 256 KiB after 15 s,
 * no result, no failure, while the same PUT from the page was stored in under
 * 2 s). `firstByteMs` is the wait for the first byte, `stallMs` the wait for
 * more once some were sent; once every byte is sent the server's answer is
 * awaited however long it takes. When it happens once, `seen` is set and the
 * page sends every later upload itself until it is loaded again. The upload
 * keeps its Idempotency-Key, so one that did reach the server is not stored
 * twice. Tests may change these.
 *
 * Chrome on macOS has also sent the PUT without its body (2026-12-23: empty
 * objects with the tag of nothing, PLAN Goal BK). The API refuses such a
 * request, which says the file's size, with 400 `IncompleteBody` and keeps no
 * answer for its key; the page then sends the upload, with the same key, and
 * `seen` is set as for a stall. An answer of another size than the file's -
 * from a node of a release before that refusal, which stored what it got -
 * is taken the same way, but the page sends it under a new key: the old one
 * holds that answer, and a request of another length under it would be
 * refused as a reuse of the key.
 */
export const backgroundFetchStall = { firstByteMs: 10_000, stallMs: 60_000, seen: false };

/** What the console uses of the Background Fetch API, which lib.dom does not describe. */
interface BackgroundFetchRecordLike {
  responseReady: Promise<Response>;
}
interface BackgroundFetchRegistrationLike extends EventTarget {
  uploaded: number;
  uploadTotal: number;
  result: '' | 'success' | 'failure';
  failureReason: string;
  abort: () => Promise<boolean>;
  match: (request: Request) => Promise<BackgroundFetchRecordLike | undefined>;
}
interface BackgroundFetchManagerLike {
  fetch: (
    id: string,
    requests: Request[],
    options: { title: string; uploadTotal: number; downloadTotal: number },
  ) => Promise<BackgroundFetchRegistrationLike>;
}

/** The Background Fetch of the console's service worker, or null where there is none. */
async function backgroundFetch(): Promise<BackgroundFetchManagerLike | null> {
  if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) {
    return null;
  }
  try {
    const registration = await navigator.serviceWorker.getRegistration('/');
    if (registration?.active == null || !('backgroundFetch' in registration)) {
      return null;
    }
    return (registration as unknown as { backgroundFetch: BackgroundFetchManagerLike }).backgroundFetch;
  } catch {
    return null;
  }
}

/**
 * How an upload handed to Background Fetch ended: stored whole, or to be
 * sent from the page under the Idempotency-Key `fromPage`.
 */
type Carried = { stored: ObjectMetadata } | { fromPage: string };

// Makes the request of uploadObjectWithProgress through Background Fetch:
// the browser carries it, also after the tab is closed. It resolves to
// `fromPage` where there is no Background Fetch, the browser will not take
// the request, or took it and did not send it whole - then it is sent from
// the page; otherwise as sendObject does.
async function sendInBackground(
  url: string,
  file: File,
  onProgress: UploadProgress,
  idempotencyKey: string,
  signal: AbortSignal | undefined,
  tagging: string | undefined,
): Promise<Carried> {
  const fromPage: Carried = { fromPage: idempotencyKey };
  if (backgroundFetchStall.seen) {
    return fromPage;
  }
  const manager = await backgroundFetch();
  if (manager === null || signal?.aborted === true) {
    return fromPage;
  }
  const headers = new Headers({
    'Content-Type': file.type === '' ? 'application/octet-stream' : file.type,
    'Idempotency-Key': idempotencyKey,
    [FILE_LENGTH_HEADER]: String(file.size),
    [ORIGINAL_PATH_HEADER]: originalPathOf(file),
  });
  if (tagging !== undefined && tagging !== '') {
    headers.set('X-CactusFS-Tagging', tagging);
  }
  const token = readCsrfToken();
  if (token !== null) {
    headers.set('X-CSRF-Token', token);
  }
  const sent = generation;
  const request = new Request(url, { method: 'PUT', body: file, headers, credentials: 'same-origin' });
  let registration: BackgroundFetchRegistrationLike;
  try {
    registration = await manager.fetch(`cactusfs-upload-${crypto.randomUUID()}`, [request], {
      title: `Uploading ${file.name} to CactusFS`,
      uploadTotal: file.size,
      downloadTotal: 0,
    });
  } catch {
    // This browser will not carry it (a method or a body it does not take,
    // no room): the page sends it.
    return fromPage;
  }
  const stopped = () =>
    new ApiError({ type: 'about:blank', title: 'The upload was stopped', status: 0, code: 'UnexpectedResponse' });
  carried += 1;
  // Resolves to `fromPage` when the browser took the upload and then did not
  // send it, or not whole: the page sends it instead (see
  // backgroundFetchStall).
  const carriedUpload = new Promise<Carried>((resolve, reject) => {
    let settled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let lastUploaded = -1;
    const total = () => (registration.uploadTotal > 0 ? registration.uploadTotal : file.size);
    const done = () => {
      settled = true;
      clearTimeout(timer);
      signal?.removeEventListener('abort', stop);
      registration.removeEventListener('progress', progress);
    };
    const stalled = () => {
      if (settled) {
        return;
      }
      done();
      backgroundFetchStall.seen = true;
      void registration.abort();
      resolve(fromPage);
    };
    // Waits for the next byte; once every byte is sent, for the answer only.
    const watch = () => {
      clearTimeout(timer);
      if (registration.uploaded >= total()) {
        return;
      }
      timer = setTimeout(stalled, registration.uploaded > 0 ? backgroundFetchStall.stallMs : backgroundFetchStall.firstByteMs);
    };
    const stop = () => {
      void registration.abort();
      if (!settled) {
        done();
        reject(stopped());
      }
    };
    signal?.addEventListener('abort', stop, { once: true });
    const finish = async () => {
      if (settled) {
        return;
      }
      done();
      // A server's answer that is not 2xx ends a Background Fetch as a
      // failure of reason 'bad-status' (the specification, and Chromium):
      // the answer is there all the same, and is judged as any other - a
      // refusal of a body that was not whole among them.
      const answered = registration.result === 'success' || registration.failureReason === 'bad-status';
      if (!answered) {
        reject(
          new ApiError({
            type: 'about:blank',
            title: registration.failureReason === 'aborted' ? 'The upload was stopped' : 'The upload did not reach the server',
            status: 0,
            code: 'UnexpectedResponse',
          }),
        );
        return;
      }
      // The server answered and the answer cannot be read: the browser's
      // way of sending is not to be trusted with this upload, as after a
      // stall. The page sends it, under the same key - so that an upload the
      // server stored is not stored twice, and a refusal it kept is given
      // again - and every later upload of this page.
      const unreadable = () => {
        backgroundFetchStall.seen = true;
        resolve(fromPage);
      };
      let response: Response | undefined;
      try {
        const record = await registration.match(request);
        response = await record?.responseReady;
      } catch {
        response = undefined;
      }
      if (response === undefined) {
        if (registration.failureReason === 'bad-status') {
          unreadable();
          return;
        }
        reject(new ApiError({ type: 'about:blank', title: 'The upload did not reach the server', status: 0, code: 'UnexpectedResponse' }));
        return;
      }
      try {
        const judged = await judgeUpload(response, file, onProgress, sent);
        if (judged === 'unreadable') {
          unreadable();
          return;
        }
        if (judged !== 'notWhole' && judged !== 'refusedNotWhole') {
          resolve({ stored: judged });
          return;
        }
        // The browser did not send the file whole (PLAN Goal BK). The page
        // sends it, and every later upload of this page.
        backgroundFetchStall.seen = true;
        resolve(judged === 'refusedNotWhole' ? fromPage : { fromPage: crypto.randomUUID() });
      } catch (error) {
        reject(
          error instanceof ApiError
            ? error
            : new ApiError({ type: 'about:blank', title: 'The upload did not reach the server', status: 0, code: 'UnexpectedResponse' }),
        );
      }
    };
    const progress = () => {
      if (settled) {
        return;
      }
      onProgress(registration.uploaded, total());
      if (registration.result !== '') {
        void finish();
        return;
      }
      if (registration.uploaded !== lastUploaded) {
        lastUploaded = registration.uploaded;
        watch();
      }
    };
    registration.addEventListener('progress', progress);
    // It may have ended before anybody listened.
    if (registration.result !== '') {
      void finish();
    } else {
      lastUploaded = registration.uploaded;
      watch();
    }
  });
  return carriedUpload.finally(() => {
    carried -= 1;
  });
}

// Takes the answer to an upload carried by Background Fetch as sendObject
// takes the answer to its own request - but for an answer that says the
// browser did not send the file whole: 'refusedNotWhole' when the API
// refused the body (400 IncompleteBody, nothing stored, no answer kept),
// 'notWhole' when it stored another size than the file's, 'unreadable' when
// it is a 400 or a 5xx that carries no problem the console can read.
async function judgeUpload(
  response: Response,
  file: File,
  onProgress: UploadProgress,
  sent: number,
): Promise<ObjectMetadata | 'notWhole' | 'refusedNotWhole' | 'unreadable'> {
  if (response.status === 401 && sent !== generation) {
    throw new ApiError(
      { type: 'about:blank', title: 'The upload was sent before the session was unlocked', status: 0, code: 'UnexpectedResponse' },
      false,
      true,
    );
  }
  if (response.status === 401) {
    tellUnauthorized('/buckets/{bucket}/object', 'PUT');
  }
  let body: unknown;
  try {
    body = JSON.parse(await response.text()) as unknown;
  } catch {
    body = undefined;
  }
  if (response.status === 423) {
    tellIfLocked(body);
  }
  if (response.status === 403) {
    tellIfCsrfRefused(body);
  }
  if (response.status >= 200 && response.status < 300) {
    let stored: ObjectMetadata;
    try {
      stored = storedWhole(body, file, response.status);
    } catch (error) {
      if (error instanceof ApiError && error.problem.code === UPLOAD_NOT_WHOLE) {
        return 'notWhole';
      }
      throw error;
    }
    onProgress(file.size, file.size);
    return stored;
  }
  if (response.status === 400 && isProblem(body) && body.code === UPLOAD_INCOMPLETE) {
    return 'refusedNotWhole';
  }
  // Chrome keeps the status of an answer that ended a Background Fetch as a
  // failure ('bad-status') and may drop its body (2026-12-24: a bare 400 for
  // the API's refusal of a body that was not whole). For a 400 or a 5xx what
  // the API said is then not known, and sending again can only help: the
  // page sends the upload, under the same key (a stored upload is not stored
  // twice), and hears the answer for itself. A bare 401, 403, 413 or 423 is
  // final for this upload: sending the whole file again would not change it.
  if (!isProblem(body) && (response.status === 400 || response.status >= 500)) {
    return 'unreadable';
  }
  if (isProblem(body)) {
    throw new ApiError(
      body,
      response.headers.get(REPLAYED_HEADER) === 'true',
      false,
      readRetryAfter(response.headers.get('Retry-After')),
    );
  }
  throw new ApiError({
    type: 'about:blank',
    title: `The server answered ${String(response.status)} ${response.statusText}`.trim(),
    status: response.status,
    code: 'UnexpectedResponse',
  });
}

// Makes the request of uploadObjectWithProgress, now.
function sendObject(
  url: string,
  file: File,
  onProgress: UploadProgress,
  idempotencyKey: string,
  signal: AbortSignal | undefined,
  tagging: string | undefined,
): Promise<ObjectMetadata> {
  return new Promise((resolve, reject) => {
    const request = new XMLHttpRequest();
    const unexpected = (title: string) =>
      new ApiError({ type: 'about:blank', title, status: request.status, code: 'UnexpectedResponse' });
    if (signal?.aborted === true) {
      reject(unexpected('The upload was stopped'));
      return;
    }
    const stop = () => {
      request.abort();
    };
    signal?.addEventListener('abort', stop, { once: true });
    // However the request ends, nobody listens to the signal for it any more.
    request.onloadend = () => {
      signal?.removeEventListener('abort', stop);
    };
    request.open('PUT', url);
    request.responseType = 'text';
    request.setRequestHeader('Content-Type', file.type === '' ? 'application/octet-stream' : file.type);
    // The same key for every attempt at the same upload: an attempt that
    // was stored, though its answer was lost, is then not stored twice.
    request.setRequestHeader('Idempotency-Key', idempotencyKey);
    // How large the file is: the API refuses a body that is not that size
    // (PLAN Goal BK).
    request.setRequestHeader(FILE_LENGTH_HEADER, String(file.size));
    // The path of the file, as far as the browser gives it (ADR-0054).
    request.setRequestHeader(ORIGINAL_PATH_HEADER, originalPathOf(file));
    // The tags of the version, as the contract's `X-CactusFS-Tagging`: a URL
    // query string (`taggingOf` in ui/tags.ts). None, no header.
    if (tagging !== undefined && tagging !== '') {
      request.setRequestHeader('X-CactusFS-Tagging', tagging);
    }
    const token = readCsrfToken();
    if (token !== null) {
      request.setRequestHeader('X-CSRF-Token', token);
    }
    // Which tokens it carries: see `generation`.
    const sent = generation;
    request.upload.onprogress = (event) => {
      if (event.lengthComputable) {
        onProgress(event.loaded, event.total);
      }
    };
    request.onerror = () => {
      reject(unexpected('The upload did not reach the server'));
    };
    request.onabort = () => {
      reject(unexpected('The upload was stopped'));
    };
    // What the answer is taken for, once it can be judged.
    const loaded = () => {
      if (request.status === 401 && sent !== generation) {
        reject(
          new ApiError(
            {
              type: 'about:blank',
              title: 'The upload was sent before the session was unlocked',
              status: 0,
              code: 'UnexpectedResponse',
            },
            false,
            true,
          ),
        );
        return;
      }
      if (request.status === 401) {
        tellUnauthorized('/buckets/{bucket}/object', 'PUT');
      }
      let body: unknown;
      try {
        body = JSON.parse(request.responseText) as unknown;
      } catch {
        body = undefined;
      }
      // An upload is what a locked session may do, so this is not expected:
      // if it comes all the same, it says "locked" and not "ended".
      if (request.status === 423) {
        tellIfLocked(body);
      }
      if (request.status === 403) {
        tellIfCsrfRefused(body);
      }
      if (request.status >= 200 && request.status < 300) {
        // Stored only when stored whole (PLAN Goal BK).
        let stored: ObjectMetadata;
        try {
          stored = storedWhole(body, file, request.status);
        } catch (error) {
          reject(error instanceof Error ? error : new Error(String(error)));
          return;
        }
        onProgress(file.size, file.size);
        resolve(stored);
      } else if (isProblem(body)) {
        // The console and the API are one origin: every header of the answer
        // can be read.
        reject(
          new ApiError(
            body,
            request.getResponseHeader(REPLAYED_HEADER) === 'true',
            false,
            readRetryAfter(request.getResponseHeader('Retry-After')),
          ),
        );
      } else if (request.status === 400) {
        // Not the API, whose every refusal is a problem: a proxy in front of
        // it, which refuses a body shorter than its Content-Length.
        reject(
          new ApiError({
            type: 'about:blank',
            title: `A proxy in front of CactusFS refused ${file.name} (400): fewer bytes came than the file holds. Choose the file again and upload it.`,
            status: 400,
            code: UPLOAD_CUT_SHORT,
          }),
        );
      } else {
        reject(unexpected(`The server answered ${String(request.status)} ${request.statusText}`.trim()));
      }
    };
    request.onload = () => {
      // A 401 while an unlock is on its way may be to the tokens it has just
      // replaced at the API: it is judged once the unlock is over, as the
      // middleware judges the 401s of `api`. Should the unlock fail, it is
      // the end of the session after all.
      if (request.status === 401 && unlocking !== null) {
        void unlocking.then(loaded);
        return;
      }
      loaded();
    };
    request.send(file);
  });
}


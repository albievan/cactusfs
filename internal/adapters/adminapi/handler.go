// Package adminapi is the inbound adapter of the management API: REST and
// JSON under /api/v1, as api/openapi/admin.yaml defines it.
//
// The routing, the parameter binding and the request and response types are
// generated from that contract (package api). This package authenticates the
// caller, turns requests into calls of the use cases and their results into
// responses, and nothing else: whether a caller may do something is decided
// by the authorizer inside the use cases, never here.
package adminapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/adapters/httpdrain"
	"github.com/albievan/cactusfs/internal/adapters/httpsession"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// BasePath is where the API is served.
const BasePath = "/api/v1"

const (
	headerRequestID   = "X-Request-Id"
	headerIdempotency = "Idempotency-Key"
	headerReplayed    = "Idempotent-Replayed"
	// headerTagging carries the tags of an upload (ADR-0018).
	headerTagging = "X-CactusFS-Tagging"
	// headerFileLength is the size of the file an upload's client means to
	// send (PLAN BK.1).
	headerFileLength = "X-CactusFS-Content-Length"
	// headerOriginalPath is the path of an uploaded file as its client
	// knows it, for the automatic tag original_filepath (ADR-0054).
	headerOriginalPath = "X-CactusFS-Original-Path"
	// maxJSONBody bounds every request body but an upload and a count.
	maxJSONBody = 1 << 20
	// maxCountsBody bounds the body of a count under prefixes (PLAN BC.2):
	// 1000 prefixes of 1024 bytes, each byte perhaps escaped as \u00XX
	// (six bytes), with their quotes and commas.
	maxCountsBody = 8 << 20
	// maxIdempotencyKey is the longest idempotency key accepted.
	maxIdempotencyKey = 128
	// completeTimeout bounds storing the answer of an idempotent request
	// once the request itself is over.
	completeTimeout = 30 * time.Second
)

// The operations that carry an object, as the generated router names them.
const (
	patternUpload   = "PUT " + BasePath + "/buckets/{bucket}/object"
	patternDownload = "GET " + BasePath + "/buckets/{bucket}/object"
	patternPreview  = "GET " + BasePath + "/buckets/{bucket}/object/preview"
)

// DefaultPreviewStall is how long the client of a preview may take to
// accept the next bytes of it, when Config says nothing else.
const DefaultPreviewStall = 2 * time.Minute

// previewStall is how long the client of a preview may stall.
func (h *Handler) previewStall() time.Duration {
	if h.cfg.PreviewStall > 0 {
		return h.cfg.PreviewStall
	}
	return DefaultPreviewStall
}

// progressWriter gives every write of a response the time of the stall to
// be taken by the client: a deadline that moves with progress, where the
// listener's bounds the whole response.
type progressWriter struct {
	http.ResponseWriter
	transfer *http.ResponseController
	stall    time.Duration
}

// newProgressWriter returns w with a deadline of stall from now, moved on at
// every write.
func newProgressWriter(w http.ResponseWriter, transfer *http.ResponseController, stall time.Duration) *progressWriter {
	p := &progressWriter{ResponseWriter: w, transfer: transfer, stall: stall}
	p.extend()
	return p
}

// extend sets the deadline of the next write. The deadline is of the
// network, and so of the real time, never of the node's clock.
func (p *progressWriter) extend() {
	_ = p.transfer.SetWriteDeadline(time.Now().Add(p.stall))
}

// progressStep is the most a single write is given one stall for. A body
// held in memory reaches Write whole (io.Copy prefers its WriteTo), and a
// client taking it steadily but slower than its size a stall would be cut
// off as if it had stopped.
const progressStep = 64 << 10

// Write implements http.ResponseWriter. It writes b a step at a time, each
// step with a deadline of its own.
func (p *progressWriter) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		step := b[:min(len(b), progressStep)]
		p.extend()
		n, err := p.ResponseWriter.Write(step)
		written += n
		if err != nil {
			return written, err
		}
		b = b[n:]
	}
	return written, nil
}

// Unwrap lets http.ResponseController reach the connection.
func (p *progressWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// patternUnlock is the operation that unlocks a session. Its body holds a
// password, and nothing of it is kept: not a fingerprint either.
const patternUnlock = "POST " + BasePath + "/session/unlock"

// patternUpgrade is the operation that starts an upgrade. Its body holds the
// password of the session's user, and nothing of it is kept either: an
// upgrade is never started from a stored answer (ADR-0029).
const patternUpgrade = "POST " + BasePath + "/upgrade"

// The operations that validate a policy without storing it (ADR-0032): a
// named policy or a key's inline policy, a bucket's, a sub-bucket's.
const (
	patternValidatePolicy          = "POST " + BasePath + "/policy-validation"
	patternValidateBucketPolicy    = "POST " + BasePath + "/buckets/{bucket}/policy/validation"
	patternValidateSubBucketPolicy = "POST " + BasePath + "/buckets/{bucket}/subbuckets/{name}/policy/validation"
)

// patternTestTransformations is the operation that tries a name against the
// name transformations of a bucket (ADR-0044): it changes nothing.
const patternTestTransformations = "POST " + BasePath + "/buckets/{bucket}/transformations/test"

// patternTestTransformationRules is the test of a name against the rules of
// every version, or a draft rule (ADR-0049).
const patternTestTransformationRules = "POST " + BasePath + "/buckets/{bucket}/transformation-rules/test"

// patternTestTarget is the test of a target (ADR-0056): it sends a message
// each time it is asked, and is never answered from a kept answer.
const patternTestTarget = "POST " + BasePath + "/targets/{name}/test"

// patternTestBackupDestination is the test of a backup destination
// (ADR-0058): it probes the destination each time it is asked, and is never
// answered from a kept answer.
const patternTestBackupDestination = "POST " + BasePath + "/backup/destinations/{name}/test"

// patternPutBackupDestination is the definition of a backup destination,
// whose answer carries the recovery key of a repository it made: the answer
// kept for a repeat is kept without it (keptAnswer).
const patternPutBackupDestination = "PUT " + BasePath + "/backup/destinations/{name}"

// keyIgnored are the operations that take Idempotency-Key and do nothing
// with it, as signing in does: unlocking a session, starting an upgrade and
// sending a file by email, whose bodies hold a password (patternUnlock,
// patternUpgrade, patternSendEmailShare), and the
// validations of a policy, which change nothing and so have nothing to
// keep an answer of (ADR-0032), and the test of a name against the name
// transformations of a bucket, which changes nothing either (ADR-0044), nor
// does that of the rules of every version or of a draft (ADR-0049), nor the
// count of what is under prefixes of a bucket (PLAN BC.2), and the test of
// a target, which is to send its message again whenever it is asked
// (ADR-0056), nor that of a backup destination (ADR-0058). Each is carried
// out again whatever key it comes with, and nothing of it is reserved.
func keyIgnored(pattern string) bool {
	switch pattern {
	case patternUnlock, patternUpgrade, patternSendEmailShare, patternValidatePolicy, patternValidateBucketPolicy, patternValidateSubBucketPolicy,
		patternTestTransformations, patternTestTransformationRules, patternCountUnderPrefixes, patternTestTarget,
		patternTestBackupDestination:
		return true
	}
	return false
}

// Identities resolves API keys. It is implemented by app.IdentityService.
type Identities interface {
	// SecretFor returns the secret of an access key and the principal it
	// stands for; the error wraps domain.ErrCredentialNotFound for a key
	// that does not exist or does not work any more.
	SecretFor(ctx context.Context, accessKeyID string) ([]byte, iam.Principal, error)
	// Authenticated is told that a request proved it holds the secret.
	Authenticated(p iam.Principal)
	// AuthenticationFailed records a request that did not.
	AuthenticationFailed(ctx context.Context, accessKeyID string, session iam.Session, reason string)
}

// Observation describes one finished request, for metrics and traces.
type Observation struct {
	// Operation is the route that was matched, such as
	// "GET /api/v1/buckets/{bucket}", or "Unknown".
	Operation string
	Status    int
	Duration  time.Duration
	// OverUploadLimit says that the request was refused for an upload
	// larger than the caller's upload limit (ADR-0046).
	OverUploadLimit bool
}

// Config lists what a Handler depends on.
type Config struct {
	Buckets *app.BucketService
	Objects *app.ObjectService
	Search  *app.SearchService
	// Counts counts the objects and sub-buckets under prefixes of a bucket
	// (PLAN BC.2). Nil answers its operation 501.
	Counts   *app.PrefixCountService
	IAM      *app.IAMService
	Sessions *app.SessionService
	Cluster  *app.ClusterService
	// Settings answers how the nodes are configured. It may be nil on a
	// node that was not given the use case: the operation then answers 501.
	Settings *app.SettingsService
	// SubBuckets holds the sub-buckets of buckets (ADR-0017). It may be
	// nil on a node that was not given the use case: its operations then
	// answer 501. The policies of buckets are Buckets'.
	SubBuckets *app.SubBucketService
	// UploadSettings reads and changes the deployment's default upload
	// limit (ADR-0046). Nil answers its operations 501.
	UploadSettings *app.UploadSettingsService
	// EmailShares sends files by email and lists, reads and revokes them;
	// Receive is the recipient's side; SharingSettings Settings › Sharing
	// (ADR-0051). Nil answers their operations 501.
	EmailShares     *app.EmailShareService
	Receive         *app.ReceiveService
	SharingSettings *app.SharingSettingsService
	// SubBucketSettings reads and changes how deep sub-buckets may nest
	// (ADR-0039). It may be nil on a node that was not given the use case:
	// its operations then answer 501.
	SubBucketSettings *app.SubBucketSettingsService
	// Targets defines the places outside the deployment that it sends
	// to. It may be nil on a node that was not given the use case: its
	// operations then answer 501.
	Targets *app.TargetService
	// TagDefinitions holds the deployment's catalogue of tags (ADR-0018).
	// It may be nil on a node that was not given the use case: its
	// operations then answer 501. Tags and tag rules are Buckets' and
	// Objects'.
	TagDefinitions *app.TagDefinitionService
	// Updates checks for releases and installs one (ADR-0029). It may be
	// nil on a node that was not given the use case: its operations then
	// answer 501.
	Updates *app.UpdateService
	// Quotas reads, sets and removes the quotas of buckets (ADR-0024). It
	// may be nil on a node that was not given the use case: its operations
	// then answer 501.
	Quotas *app.QuotaService
	// Notifications reads, sets and removes the notification rules of
	// buckets (ADR-0025). It may be nil on a node that was not given the
	// use case: its operations then answer 501.
	Notifications *app.NotificationService
	// Replication reads and sets whether buckets are replicas of another
	// deployment's (ADR-0026). It may be nil on a node that was not given
	// the use case: its operations then answer 501.
	Replication *app.ReplicationService
	// Counter has the usage of a bucket counted again when asked
	// (ADR-0023). It may be nil on a node that was not given the use case:
	// the recount then answers 501.
	Counter *app.UsageCounter
	// PolicyTools answers the catalogue of the policy language and
	// validates a policy before it is put (ADR-0032). It may be nil on a
	// node that was not given the use case: its operations then answer
	// 501.
	PolicyTools *app.PolicyToolsService
	// Explain answers "Who may do this?" (ADR-0032). It may be nil on a
	// node that was not given the use case: the operation then answers
	// 501.
	Explain *app.ExplainService
	// BucketLinks tells what is linked to a bucket (PLAN Goal T). It may
	// be nil on a node that was not given the use case: the operation then
	// answers 501.
	BucketLinks *app.BucketLinksService
	// MailSettings keeps how the deployment sends email, and
	// PasswordResets resets passwords by email (PLAN Goal W). Either may be
	// nil in a test: its operations are then not yet available.
	MailSettings   *app.MailSettingsService
	PasswordResets *app.PasswordResetService
	// Activities runs and stops background work - bulk deletions (PLAN
	// Goal AG). It may be nil on a node that was not given the use case:
	// its operations then answer 501.
	Activities *app.ActivityService
	// Transforms reads and changes the name transformations of buckets
	// (ADR-0044). It may be nil on a node that was not given the use case:
	// its operations then answer 501. Run now is Activities'.
	Transforms *app.TransformService
	// Backups and restores (ADR-0058): where backups go, their plans,
	// their runs - started, cancelled, listed - their deletion, their
	// verification, what they hold, and restores. Each may be nil on a node
	// that was not given the use case: its operations then answer 501.
	BackupDestinations *app.BackupDestinationService
	BackupPlans        *app.BackupPlanService
	Backups            *app.BackupScheduler
	BackupPruner       *app.BackupPruner
	BackupVerifier     *app.BackupVerifier
	BackupBrowser      *app.BackupBrowser
	Restores           *app.RestoreService
	// ThrottleSettings reads, changes and explains the throttling
	// settings (ADR-0059); Throttle admits every request of the contract
	// that needs a credential, after it is authenticated, and tells how
	// throttling stands. Either may be nil: without ThrottleSettings its
	// operations answer 501, without Throttle nothing is throttled and the
	// status answers 501.
	ThrottleSettings *app.ThrottleSettingsService
	Throttle         Throttle
	// IOTimeout is the bound of the listener on a whole request and on a
	// whole response; a request that waits in the throttle's queues has
	// its deadlines moved by its wait. Zero moves nothing.
	IOTimeout   time.Duration
	Idempotency *app.IdempotencyService
	Identities  Identities
	Clock       ports.Clock
	Logger      *slog.Logger
	// SpecYAML and SpecJSON are the contract, served as it is.
	SpecYAML []byte
	SpecJSON []byte
	// Observe, when not nil, is called after every request.
	Observe func(ctx context.Context, o Observation)
	// PreviewStall is how long the client of a preview may take to accept
	// the next bytes of it before the transfer is ended; zero is
	// DefaultPreviewStall.
	PreviewStall time.Duration
	// Build is which build this node runs. It is told to callers who have
	// been authenticated and to nobody else: only the operations of the
	// contract that need a credential name it.
	Build buildinfo.Info
	// ClientAddresses decides the address a request comes from: the TCP
	// peer's, or - behind a proxy the operator trusts - the one the proxy
	// names (--trusted-proxies, --client-ip-header). The zero value trusts
	// no proxy.
	ClientAddresses ClientAddresses
}

// Handler serves the management API.
type Handler struct {
	cfg Config
	mux *http.ServeMux
	// exempt are the routes the throttle never holds back.
	exempt map[string]bool
	// drain bounds what is read of a body before an early answer.
	drain httpdrain.Bounds
}

// NewHandler returns the handler of everything under BasePath.
func NewHandler(cfg Config) *Handler {
	h := &Handler{cfg: cfg, mux: http.NewServeMux(), exempt: exemptRoutes()}
	strict := api.NewStrictHandlerWithOptions(&operations{h: h}, nil, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			h.fail(w, r, errors.Join(domain.ErrInvalidArgument, err))
		},
		ResponseErrorHandlerFunc: h.fail,
	})
	api.HandlerWithOptions(strict, api.StdHTTPServerOptions{
		BaseURL: BasePath, BaseRouter: h.mux, Middlewares: []api.MiddlewareFunc{h.pipeline},
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			h.fail(w, r, errors.Join(domain.ErrInvalidArgument, err))
		},
	})
	h.mux.HandleFunc("GET "+BasePath+"/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(w, "application/json", cfg.SpecJSON)
	})
	h.mux.HandleFunc("GET "+BasePath+"/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(w, "application/yaml", cfg.SpecYAML)
	})
	h.mux.HandleFunc(BasePath+"/", func(w http.ResponseWriter, r *http.Request) {
		h.problem(w, r, problem{status: http.StatusNotFound, code: "NotFound", title: "No such endpoint"})
	})
	return h
}

func writeBytes(w http.ResponseWriter, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// requestInfo is what the adapter knows about the request being served.
type requestInfo struct {
	id string
	// abortRead ends a read of the request's body that waits for a client
	// that has stopped sending: what the kill switch of an upload calls
	// (PLAN Goal AG).
	abortRead func()
	session   iam.Session
	// principal is who makes the request, once authenticated.
	principal iam.Principal
	// token is the session token the request came with, when it was
	// authenticated by a session.
	token string
	// sessionEnded is set by the operation that ended the session of the
	// request: the answer then makes the browser forget its cookie.
	sessionEnded bool
	// contentLength is the declared length of the request body, or -1.
	contentLength int64
	// started is set once the response has begun.
	started bool
	// overUploadLimit is set when the request is refused for an upload
	// larger than the caller's upload limit (ADR-0046).
	overUploadLimit bool
	// bodyNotWhole is set when the request is refused because its body
	// did not arrive whole: ended before its Content-Length, or not the
	// size of the file its client meant to send (PLAN BK.1).
	bodyNotWhole bool
}

type infoKey struct{}

func infoOf(ctx context.Context) *requestInfo {
	info, _ := ctx.Value(infoKey{}).(*requestInfo)
	if info == nil {
		return &requestInfo{}
	}
	return info
}

// statusWriter remembers whether, and how, a response began.
type statusWriter struct {
	http.ResponseWriter
	info   *requestInfo
	status int
}

// WriteHeader implements http.ResponseWriter.
func (w *statusWriter) WriteHeader(status int) {
	if !w.info.started {
		w.info.started, w.status = true, status
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write implements http.ResponseWriter.
func (w *statusWriter) Write(p []byte) (int, error) {
	if !w.info.started {
		w.info.started, w.status = true, http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func newRequestID() string {
	var id [12]byte
	// crypto/rand.Read does not fail on supported platforms.
	_, _ = rand.Read(id[:])
	return strings.ToUpper(hex.EncodeToString(id[:]))
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	begun := h.cfg.Clock.Now()
	info := &requestInfo{id: newRequestID(), contentLength: r.ContentLength}
	info.session = iam.Session{SecureTransport: r.TLS != nil, RequestID: info.id}
	info.session.SourceIP = h.cfg.ClientAddresses.Of(r)
	header := w.Header()
	header.Set(headerRequestID, info.id)
	header.Set("X-Content-Type-Options", "nosniff")
	// Answers are about the caller and the moment: nothing may keep them.
	header.Set("Cache-Control", "no-store")

	sw := &statusWriter{ResponseWriter: w, info: info}
	info.abortRead = func() { _ = http.NewResponseController(w).SetReadDeadline(time.Now()) }
	ctx := context.WithValue(r.Context(), infoKey{}, info)
	r = r.WithContext(ctx)
	h.mux.ServeHTTP(sw, r)

	if h.cfg.Observe != nil {
		operation := r.Pattern
		if operation == "" || strings.HasSuffix(operation, BasePath+"/") {
			operation = "Unknown"
		}
		h.cfg.Observe(ctx, Observation{
			Operation: operation, Status: sw.status, Duration: h.cfg.Clock.Now().Sub(begun), OverUploadLimit: info.overUploadLimit,
		})
	}
}

// pipeline runs between the generated routing and every operation of the
// contract: it authenticates, bounds the body and makes the request safe to
// repeat. The generated code has, by then, marked in the context whether the
// contract asks for a credential.
func (h *Handler) pipeline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		info := infoOf(ctx)
		public := ctx.Value(api.ApiKeyScopes) == nil && ctx.Value(api.SessionScopes) == nil
		if !public {
			if err := h.authenticate(r, info); err != nil {
				h.fail(w, r, err)
				return
			}
			if !h.admit(w, r, info) {
				return
			}
		}
		// Which operation this is, is what the router matched - never what
		// the path looks like: a user can be named "object".
		upload := r.Pattern == patternUpload
		reads := r.Pattern == patternDownload || r.Pattern == patternPreview
		download := reads && r.Method == http.MethodGet || r.Pattern == patternReceiveDownload
		if receiving(r.Pattern) {
			// A file sent by email (ADR-0051): the link's token, the
			// one-time password and the ticket must reach no other site,
			// as a Referer or otherwise.
			w.Header().Set("Referrer-Policy", "no-referrer")
		}
		if reads && r.Method != http.MethodGet {
			// HEAD would fetch and decrypt an object to throw it away;
			// what is known about an object has its own operation.
			w.Header().Set("Allow", http.MethodGet)
			h.problem(w, r, problem{status: http.StatusMethodNotAllowed, code: "MethodNotAllowed", title: "Method not allowed"})
			return
		}
		if upload || download {
			// The listener bounds a whole request and response, for
			// messages that are small. An object is not, and its caller
			// is known by now: the transfer takes as long as it takes.
			transfer := http.NewResponseController(w)
			_ = transfer.SetReadDeadline(time.Time{})
			_ = transfer.SetWriteDeadline(time.Time{})
			if r.Pattern == patternPreview || r.Pattern == patternReceiveDownload {
				// But a preview holds one of the few places a node has for
				// previews until its body is closed: a client that stops
				// taking the bytes would keep it for ever. So does the
				// download of a file sent by email hold its claim (ADR-0051).
				// Each write must be taken within the stall; one that is not
				// ends the transfer, which closes the body and gives the
				// place - and the claim - back.
				w = newProgressWriter(w, transfer, h.previewStall())
			}
		}
		if !upload {
			want := "application/json"
			if r.Pattern == patternReceiveDownload {
				// A form, so that a browser posts the ticket without
				// putting it in an address (ADR-0051 item 7).
				want = "application/x-www-form-urlencoded"
			}
			if r.Method == http.MethodPost || r.Method == http.MethodPut {
				if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != want {
					h.problem(w, r, problem{
						status: http.StatusUnsupportedMediaType, code: "UnsupportedMediaType", title: "Unsupported media type",
						detail: "the body of this request must be " + want,
					})
					return
				}
			}
			limit := int64(maxJSONBody)
			if r.Pattern == patternCountUnderPrefixes {
				limit = maxCountsBody
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			_, required := requiredFields()[r.Pattern]
			_, policy := policyFields()[r.Pattern]
			if required || policy {
				// What the contract requires is there before anything is
				// carried out, reserved or kept: the generated decoder
				// would take a field that is missing for its zero value.
				// A policy is given once: the decoder would keep the last
				// of two.
				body, err := io.ReadAll(r.Body)
				if err != nil {
					h.fail(w, r, errors.Join(domain.ErrIncompleteBody, err))
					return
				}
				if err := requireFields(r.Pattern, body); err != nil {
					h.fail(w, r, err)
					return
				}
				if err := refuseRepeatedPolicy(r.Pattern, body); err != nil {
					h.fail(w, r, err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
		}
		if upload && info.token != "" {
			// The session use case is told that an upload of the session
			// is in flight on this node, and when it no longer is: what a
			// session that reaches its timeout meanwhile then is, it
			// decides (ADR-0027). Nothing is decided here.
			defer h.cfg.Sessions.UploadBegun(ctx, info.token)()
		}
		key := r.Header.Get(headerIdempotency)
		if key == "" || public || !httpsession.Mutating(r) || keyIgnored(r.Pattern) {
			// Unlocking takes the header and does nothing with it, as
			// signing in does: its body holds a password, of which not
			// even a hash is kept, and its answer holds a session, which
			// is never given twice. Starting an upgrade is the same: its
			// body holds a password, and its password is judged again
			// every time it is sent. A validation changes nothing: it is
			// carried out again, and authorized again, every time.
			next.ServeHTTP(w, r)
			return
		}
		h.idempotent(w, r, info, key, upload, next)
	})
}

// drainUnread takes what is left of the body of an authenticated request off
// the wire, within h.drain, before an answer that does not need it: an
// upload refused before it is read - by its quota, its bucket, its tags or
// the authorizer - would otherwise reach a client still sending it as a
// reset connection, not as the problem. Nothing is read for a caller who did
// not authenticate, nor once the response has begun.
func (h *Handler) drainUnread(w http.ResponseWriter, r *http.Request, info *requestInfo) {
	if info.started || info.principal.Anonymous() {
		return
	}
	h.drain.Drain(w, r, 0)
}

var errUnauthenticated = errors.New("not authenticated")

// errNotImplemented is the error of an operation of the contract that this
// node was not given the use case for.
var errNotImplemented = errors.New("not available on this node")

// authenticate establishes who makes the request: the owner of an API key
// sent as a bearer credential, or the user of a console session.
func (h *Handler) authenticate(r *http.Request, info *requestInfo) error {
	ctx := r.Context()
	refuse := func(accessKeyID, reason string) error {
		h.cfg.Identities.AuthenticationFailed(ctx, accessKeyID, info.session, reason)
		return errUnauthenticated
	}
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		scheme, credential, _ := strings.Cut(authorization, " ")
		id, secret, ok := strings.Cut(strings.TrimSpace(credential), ":")
		if !strings.EqualFold(scheme, "Bearer") || !ok || id == "" || secret == "" {
			return refuse("", "malformed Authorization header")
		}
		want, principal, err := h.cfg.Identities.SecretFor(ctx, id)
		if errors.Is(err, domain.ErrCredentialNotFound) {
			return refuse(id, "unknown or expired access key")
		}
		if err != nil {
			return err
		}
		defer clear(want)
		if subtle.ConstantTimeCompare(want, []byte(secret)) != 1 {
			return refuse(id, "wrong secret key")
		}
		principal.Session = info.session
		h.cfg.Identities.Authenticated(principal)
		info.principal = principal
		return nil
	}
	if token := httpsession.Token(r); token != "" {
		// The session use case records its own refusals.
		principal, err := h.cfg.Sessions.Authenticate(ctx, token, httpsession.CSRFToken(r), httpsession.Mutating(r), info.session)
		if errors.Is(err, domain.ErrCSRFTokenRefused) {
			// The session is there; the tab's token is not its token. Not
			// a 401, which a console takes for the end of its session.
			return err
		}
		if errors.Is(err, domain.ErrAccessDenied) {
			return errors.Join(errUnauthenticated, err)
		}
		if err != nil {
			return err
		}
		info.principal, info.token = principal, token
		return nil
	}
	return refuse("", "no credential")
}

// legacyScopeOf is the scope the release before gave a console user's keys
// - the name alone - and the time from which a record under it is this
// user's; it is only read (app.IdempotentRequest.LegacyScope), so that a
// repeat during a rolling upgrade is not carried out twice. Empty for an
// API key, whose scope did not change.
func legacyScopeOf(info *requestInfo) (string, time.Time) {
	if info.token == "" {
		return "", time.Time{}
	}
	return "session:" + info.principal.User, info.principal.UserCreatedAt
}

// scopeOf names whose idempotency keys a request's key belongs with. The
// scope of a console user names the user and when the user was made: a user
// who is deleted and made again under the same name is another caller, and
// is not given the answers - the secret of an API key among them - that
// were kept for the one before. An API key's ID is never given twice.
func scopeOf(info *requestInfo) string {
	switch p := info.principal; {
	case info.token != "":
		return "session:" + p.User + "@" + p.UserCreatedAt.UTC().Format(time.RFC3339Nano)
	case p.Root:
		return "root:" + p.AccessKeyID
	default:
		return "key:" + p.AccessKeyID
	}
}

// answerRecorder passes a response on and keeps a copy of it.
type answerRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
	// tooLarge is set once the body no longer fits what is kept.
	tooLarge bool
}

// WriteHeader implements http.ResponseWriter.
func (a *answerRecorder) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
	a.ResponseWriter.WriteHeader(status)
}

// Write implements http.ResponseWriter.
func (a *answerRecorder) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	if a.body.Len()+len(p) > app.MaxIdempotentAnswer {
		a.tooLarge = true
	} else {
		a.body.Write(p)
	}
	return a.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the connection.
func (a *answerRecorder) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// idempotent serves a request that carries an idempotency key.
func (h *Handler) idempotent(w http.ResponseWriter, r *http.Request, info *requestInfo, key string, upload bool, next http.Handler) {
	ctx := r.Context()
	if len(key) > maxIdempotencyKey || strings.ContainsFunc(key, func(c rune) bool { return c < 0x21 || c > 0x7e }) {
		h.fail(w, r, errors.Join(domain.ErrInvalidArgument, errors.New("Idempotency-Key must be 1 to 128 printable ASCII characters")))
		return
	}
	// What makes two requests the same request. An upload is not read
	// twice to find out: its length and type stand for its content, and
	// the tags it gives (PLAN D.0) are part of what it asks for. Each of
	// those headers is given at most once; the generated decoder refuses
	// a second.
	var (
		content   string
		concealed []string
		action    iam.Action
		resource  iam.Resource
	)
	if upload {
		content = "length:" + strconv.FormatInt(r.ContentLength, 10) + ";type:" + r.Header.Get("Content-Type")
		if tagging := r.Header.Values(headerTagging); len(tagging) > 0 {
			content += ";tagging:" + strings.Join(tagging, "\n")
		}
		// The path it gives (ADR-0054) is part of what it asks for too.
		if path := r.Header.Values(headerOriginalPath); len(path) > 0 {
			content += ";path:" + strings.Join(path, "\n")
		}
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			// Too large maps to 413 by itself; anything else is a
			// request that did not arrive whole.
			h.fail(w, r, errors.Join(domain.ErrIncompleteBody, err))
			return
		}
		// The body of an operation that may carry a secret - a password,
		// the secret of a target, the path of its endpoint - is taken out
		// whole before anything is hashed, and handed to the use case to
		// be concealed: a plain hash of a body that holds a secret, kept
		// for a day, would be a way to test guesses of it. The bodies of
		// other operations are hashed as they always were.
		shown, taken := conceal(r.Pattern, body)
		sum := sha256.Sum256(shown)
		content, concealed = hex.EncodeToString(sum[:]), taken
		r.Body = io.NopCloser(bytes.NewReader(body))
		action, resource = firstQuestion(r, body)
	}
	legacyScope, legacySince := legacyScopeOf(info)
	answer, reservation, err := h.cfg.Idempotency.Begin(ctx, app.IdempotentRequest{
		Scope: scopeOf(info), LegacyScope: legacyScope, LegacySince: legacySince, Key: key, Fingerprint: strings.Join([]string{r.Method, r.URL.Path, r.URL.RawQuery, content}, "\n"),
		Operation: r.Method + " " + r.URL.Path, Concealed: concealed,
		// Who asks, whether for an upload, and what the operation will ask
		// the authorizer: what follows from that is the use case's to say.
		Principal: info.principal, Upload: upload, Action: action, Resource: resource,
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if answer != nil {
		// A repeated upload is answered from what was kept, without
		// its body.
		h.drainUnread(w, r, info)
		if answer.ContentType != "" {
			w.Header().Set("Content-Type", answer.ContentType)
		}
		w.Header().Set(headerReplayed, "true")
		w.WriteHeader(answer.Status)
		_, _ = w.Write(answer.Body)
		return
	}

	recorder := &answerRecorder{ResponseWriter: w}
	next.ServeHTTP(recorder, r)

	// The request is over; its answer is stored whether or not the client
	// is still there.
	done, cancel := context.WithTimeout(context.WithoutCancel(ctx), completeTimeout)
	defer cancel()
	if recorder.tooLarge || recorder.status == 0 || recorder.status == http.StatusLocked || info.bodyNotWhole {
		// Not an answer to keep. That of a locked session least of all: it
		// is of the moment, and the repeat that comes once the session is
		// unlocked is to be carried out, not told "locked" for a day. Nor
		// the refusal of a body that did not arrive whole (PLAN BK.1):
		// nothing was stored, and the file sent again under the same key
		// - with another length, which would otherwise be a reuse of the
		// key - is to be stored, not told "incomplete" for a day.
		err = h.cfg.Idempotency.Abandon(done, reservation)
	} else {
		// What is kept is what may be given again: never a recovery key.
		err = h.cfg.Idempotency.Complete(done, reservation, app.IdempotentAnswer{
			Status: recorder.status, ContentType: recorder.Header().Get("Content-Type"),
			Body: keptAnswer(r.Pattern, recorder.status, recorder.body.Bytes()),
		})
	}
	if err != nil {
		h.cfg.Logger.ErrorContext(ctx, "the answer of an idempotent request could not be stored",
			slog.String("request_id", info.id), slog.Any("error", err))
	}
}

// codeIncompleteBody is the code of the problem that refuses an upload
// whose body is not the size of the file its client meant to send.
const codeIncompleteBody = "IncompleteBody"

// codeOwnedNotStopped is the code of the problem that says a change of a
// user was made but the name transformations they set were not stopped.
const codeOwnedNotStopped = "OwnedNotStopped"

// codeTooManyRequests is the code of the problem that says "again in a
// moment", as against the one that makes a caller wait after failed
// sign-ins.
const codeTooManyRequests = "TooManyRequests"

// codeThrottled is the code of the 429 of the request throttle (ADR-0059).
const codeThrottled = "Throttled"

// codeCSRFTokenInvalid is the code of the 403 that refuses a change of a
// console session made without that session's CSRF token: told apart from
// a denial by its code, so that a console asks for the token anew.
const codeCSRFTokenInvalid = "CSRFTokenInvalid"

// mailTestDetail says why a test email failed, by the kind of failure the
// SMTP adapter saw (PLAN Goal AF): fixed words, never the relay's reply,
// which may echo an address, nor an address or a secret. Whoever sends a
// test may change the relay, and needs to know what to look at.
func mailTestDetail(why mail.Failure) string {
	switch why {
	case mail.FailureUnreachable:
		return "The mail relay could not be reached from this node: check the host and the port, and that the node may connect out to them - " +
			"on Kubernetes the deployment's NetworkPolicy lets the pods out only where it says (deploy/deploy.sh: K8S_EGRESS_TO and K8S_EGRESS_PORTS; the chart: networkPolicy.egressTo)."
	case mail.FailureNotAllowed:
		return "This node does not connect to the address of the mail relay: an address on this machine or a link-local one is reached only when --egress-allow (CACTUSFS_EGRESS_ALLOW) names its range."
	case mail.FailureTLS:
		return "TLS with the mail relay failed: check Security - STARTTLS on port 587, TLS on port 465 - and, for a relay with a certificate of its own, the CA certificate."
	case mail.FailureAuthentication:
		return "The mail relay refused the user name and password. Gmail and Microsoft 365 take an app password here, not the password of the account; " +
			"a password changed or revoked at the provider needs to be typed again."
	case mail.FailureRefused:
		return "The mail relay refused the message: check Send as - many relays send only from the address of the user who signs in - and the address the test was sent to."
	default:
		return "The mail relay did not take the message. The node's log says why, under the request ID."
	}
}

// detailTooManyBuckets is what a caller is told when a search or the list of
// buckets could not decide in its time which buckets are theirs. It is said in so many words
// because the answer is a 503 with Retry-After like any other, and unlike
// any other it may be no passing state.
const detailTooManyBuckets = "Deciding which buckets are yours to see took longer than a call has. " +
	"A node that was started not long ago remembers more of the bucket policies with every call and gets further each time: ask again. " +
	"If the answer stays the same, this deployment has more buckets with policies than can be decided in that time - " +
	"a limit of the deployment's size, not an outage. A search of one bucket, a call by the root identity, " +
	"and the list of buckets of who may list every bucket are not subject to it."

// codeEntityInUse is the code of a refusal because something else refers to
// what was to be changed or removed. Its detail is always detailEntityInUse:
// the error behind it may name what refers - the bucket whose configuration
// names a target, say - which a caller who may change the one need not be
// allowed to know of.
const (
	codeEntityInUse   = "EntityInUse"
	detailEntityInUse = "Something refers to it: what refers to it must be changed or removed first."
)

// codeReleaseNotVerified is the code of an upgrade refused because the
// release did not verify. Its detail is always detailReleaseNotVerified:
// what failed - the verifier's words, a certificate's identity, a digest -
// is for the node's log, not for the caller (ADR-0029).
const (
	codeReleaseNotVerified   = "ReleaseNotVerified"
	detailReleaseNotVerified = "The release could not be verified against its signature; nothing was installed. The node's log says why."
)

// problem is a problem+json answer in the making.
type problem struct {
	status int
	code   string
	title  string
	detail string
	// faults are the located faults of the policy document the request
	// sent, on the 400 that refuses it (ADR-0032).
	faults []iam.PolicyFault
	// scope is the kind of limit of a 429 Throttled (ADR-0059).
	scope string
}

// problemOf maps an error of the use cases to an answer. This is the only
// place where domain errors become HTTP.
func problemOf(err error) problem {
	is := func(target error) bool { return errors.Is(err, target) }
	var tooLarge *http.MaxBytesError
	var overLimit *object.TooLargeError
	var shareRefused *app.ShareCodeRefusal
	switch {
	case onlyOwnedNotStopped(err):
		// Before every other: the change was made, and is not to be taken
		// for failed whatever the cause beside it says (ADR-0044). The
		// stop is tried again in the background. When something else
		// failed beside it - keys that could not be revoked - that is
		// what is answered, by the cases below.
		return problem{
			status: http.StatusServiceUnavailable, code: codeOwnedNotStopped, title: "Done, but the user's name transformations are not stopped",
			detail: "the change was made; the name transformations the user set could not be stopped now and are tried again - " +
				"if this persists, an administrator should disable the user or remove the rules",
		}
	case errors.As(err, &overLimit):
		// Over the caller's upload limit (ADR-0046): the limit is said,
		// in bytes, so that the console can say it.
		return problem{
			status: http.StatusRequestEntityTooLarge, code: "EntityTooLarge", title: "Larger than the upload limit",
			detail: fmt.Sprintf("the upload limit is %d bytes", overLimit.Limit),
		}
	case is(domain.ErrEntityTooLarge), errors.As(err, &tooLarge):
		return problem{status: http.StatusRequestEntityTooLarge, code: "EntityTooLarge", title: "Request body too large"}
	case is(errUnauthenticated), is(domain.ErrCredentialNotFound):
		return problem{status: http.StatusUnauthorized, code: "Unauthenticated", title: "Authentication required"}
	case is(domain.ErrThrottled) && !is(domain.ErrShuttingDown):
		// The request throttle (ADR-0059): the kind of limit only, never
		// a rate or a key. A request that waited while the node stops is
		// the 503 of a node that stops, below.
		p := problem{status: http.StatusTooManyRequests, code: codeThrottled, title: "Too many requests", scope: throttle.ScopeNode.String()}
		var refused *throttle.RefusedError
		if errors.As(err, &refused) {
			p.scope = refused.Scope.String()
		}
		return p
	case is(domain.ErrTooManyAttempts):
		return problem{status: http.StatusTooManyRequests, code: "TooManyAttempts", title: "Too many attempts"}
	case is(domain.ErrTooManyRequests):
		return problem{status: http.StatusTooManyRequests, code: codeTooManyRequests, title: "Too many requests at once"}
	case is(domain.ErrSessionLocked):
		// Not a 401, which says that the session is gone, and not a denial:
		// the session is there and waits for its user's password (ADR-0027).
		// It is asked before the denial, so that an error that names both is
		// told as the lock.
		return problem{status: http.StatusLocked, code: "SessionLocked", title: "The session is locked"}
	case is(domain.ErrCSRFTokenRefused):
		// A denial with a code of its own: the console asks GET /session
		// for the token of the session there is now.
		return problem{
			status: http.StatusForbidden, code: codeCSRFTokenInvalid, title: "The CSRF token is not the session's",
			detail: "the request did not carry the CSRF token of this session; GET /session returns it",
		}
	case is(domain.ErrAccessDenied):
		return problem{status: http.StatusForbidden, code: "AccessDenied", title: "Access denied"}
	case is(domain.ErrQuotaExceeded):
		// A limit and no denial: told apart from one by its code, never by
		// its status (ADR-0024).
		return problem{status: http.StatusForbidden, code: "QuotaExceeded", title: "The bucket quota has been reached"}
	case is(domain.ErrBucketNotFound):
		return problem{status: http.StatusNotFound, code: "NoSuchBucket", title: "No such bucket"}
	case is(domain.ErrSubBucketNotFound):
		// Not NotFound, which is kept for a path the contract does not
		// name (PLAN C.0).
		return problem{status: http.StatusNotFound, code: "NoSuchSubBucket", title: "No such sub-bucket"}
	case is(domain.ErrObjectNotFound):
		return problem{status: http.StatusNotFound, code: "NoSuchObject", title: "No such object"}
	case is(domain.ErrVersionNotFound):
		return problem{status: http.StatusNotFound, code: "NoSuchVersion", title: "No such version"}
	case is(domain.ErrEntityNotFound):
		return problem{status: http.StatusNotFound, code: "NoSuchEntity", title: "No such entity"}
	case is(domain.ErrNotPreviewable):
		// The object is there and may be downloaded; it is not of a kind
		// the console shows (ADR-0028).
		return problem{status: http.StatusUnsupportedMediaType, code: "NotPreviewable", title: "The object cannot be previewed"}
	case is(domain.ErrPreviewTooLarge):
		return problem{status: http.StatusRequestEntityTooLarge, code: "PreviewTooLarge", title: "The object is too large to preview"}
	case is(domain.ErrUpdatesOff):
		// None of the answers of updates is a denial (ADR-0029): the
		// caller was allowed to ask.
		return problem{status: http.StatusConflict, code: "UpdatesOff", title: "Checking for updates is off"}
	case is(domain.ErrUpgradeNotAllowed):
		return problem{status: http.StatusConflict, code: "UpgradeNotAllowed", title: "The upgrade to this version is not allowed"}
	case is(domain.ErrUpgradeRunning):
		return problem{status: http.StatusConflict, code: "UpgradeRunning", title: "An upgrade is already running"}
	case is(domain.ErrReleaseNotVerified):
		return problem{status: http.StatusPreconditionFailed, code: codeReleaseNotVerified, title: "The release did not verify"}
	case is(domain.ErrUpgradeUnavailable):
		return problem{status: http.StatusNotImplemented, code: "UpgradeUnavailable", title: "Upgrading from the console is not available"}
	case is(errPreviewNeedsCustomerKey):
		return problem{status: http.StatusConflict, code: "CustomerKeyRequired", title: "The object is encrypted with a customer key"}
	case is(domain.ErrMethodNotAllowed):
		return problem{status: http.StatusMethodNotAllowed, code: "MethodNotAllowed", title: "Not possible for this resource"}
	case is(domain.ErrBucketAlreadyExists):
		return problem{status: http.StatusConflict, code: "BucketAlreadyExists", title: "Bucket already exists"}
	case is(domain.ErrBucketNotEmpty):
		return problem{status: http.StatusConflict, code: "BucketNotEmpty", title: "Bucket is not empty"}
	case is(domain.ErrInvalidBucketState):
		// What the bucket is decides against the change: it keeps no
		// versions, it is replicated, or it is a replica (ADR-0026).
		return problem{status: http.StatusConflict, code: "InvalidBucketState", title: "Not possible in the bucket's state"}
	case is(domain.ErrInvalidResetToken):
		return problem{status: http.StatusBadRequest, code: "InvalidResetToken", title: "The link to reset the password is not valid"}
	case is(domain.ErrPreconditionFailed):
		// A user or a group changed since the version the change was made
		// from (PLAN Goal AA).
		return problem{status: http.StatusPreconditionFailed, code: "PreconditionFailed", title: "Changed since it was read"}
	case is(domain.ErrSubBucketExists):
		return problem{status: http.StatusPreconditionFailed, code: "SubBucketExists", title: "The sub-bucket is there already"}
	case is(domain.ErrTooManySubBuckets):
		return problem{status: http.StatusConflict, code: "TooManySubBuckets", title: "The bucket has as many sub-buckets as it can have"}
	case is(domain.ErrSubBucketNotEmpty):
		return problem{status: http.StatusConflict, code: "SubBucketNotEmpty", title: "Sub-bucket is not empty"}
	case is(domain.ErrSubBucketTooDeep):
		// An argument the caller can change, told apart from the others
		// (ADR-0039): the path has more levels than the deployment allows.
		return problem{status: http.StatusBadRequest, code: "SubBucketTooDeep", title: "The sub-bucket would be too deep"}
	case is(domain.ErrNoSuchParentSubBucket):
		return problem{status: http.StatusNotFound, code: "NoSuchParentSubBucket", title: "The parent sub-bucket does not exist"}
	case is(domain.ErrShareGone):
		// Sending a file by email (ADR-0051): used, expired, voided or
		// revoked - nothing the caller sends brings it back.
		return problem{status: http.StatusGone, code: "ShareGone", title: "The file is no longer available"}
	case is(domain.ErrShareClaimed):
		return problem{status: http.StatusConflict, code: "ShareClaimed", title: "A download of the file is in progress"}
	case is(domain.ErrCodeSpent):
		return problem{status: http.StatusGone, code: "SecurityCodeGone", title: "The security code is used or expired"}
	case is(domain.ErrEntityExists):
		return problem{status: http.StatusConflict, code: "EntityAlreadyExists", title: "Entity already exists"}
	case is(domain.ErrEntityInUse):
		return problem{status: http.StatusConflict, code: codeEntityInUse, title: "Entity is in use"}
	case is(domain.ErrRequestInProgress):
		return problem{status: http.StatusConflict, code: "RequestInProgress", title: "Request in progress"}
	case is(domain.ErrConflict):
		return problem{status: http.StatusConflict, code: "Conflict", title: "State has changed"}
	case is(domain.ErrIdempotencyKeyReused):
		return problem{status: http.StatusUnprocessableEntity, code: "IdempotencyKeyReused", title: "Idempotency key reused"}
	case is(domain.ErrInvalidBucketName):
		return problem{status: http.StatusBadRequest, code: "InvalidBucketName", title: "Invalid bucket name"}
	case is(domain.ErrInvalidObjectKey):
		return problem{status: http.StatusBadRequest, code: "InvalidObjectKey", title: "Invalid object key"}
	case is(domain.ErrTagRule):
		// Before the argument error it is one of: the contract tells a
		// bucket's tag rules refusing apart from tags that cannot be kept
		// at all (ADR-0018). Its detail names the rule, never a value.
		return problem{status: http.StatusBadRequest, code: "TagRuleViolated", title: "Against the bucket's tag rules"}
	case is(domain.ErrInvalidPolicy):
		// Before the argument error it is one of: the contract names the
		// policies a bucket and a sub-bucket cannot keep apart.
		return problem{status: http.StatusBadRequest, code: "InvalidPolicy", title: "Invalid policy"}
	case errors.As(err, &shareRefused):
		// Why a code of a file sent by email cannot be issued (ADR-0051),
		// each told apart for the console.
		return problem{status: http.StatusBadRequest, code: shareRefusalCodes[shareRefused.Reason], title: "This file cannot be sent by email"}
	case (is(domain.ErrBodyNotWhole) || is(domain.ErrIncompleteBody)) && !is(domain.ErrOutcomeUnknown):
		// A body that did not arrive whole: not the size of the file its
		// client meant to send (PLAN BK.1), or ended before its
		// Content-Length - an upload's or any other request's. The
		// console tells it apart and sends the file again; nothing was
		// stored or changed. An outcome that is not known is never said
		// to be this refusal: it may have been committed.
		p := problem{status: http.StatusBadRequest, code: codeIncompleteBody, title: "The request body did not arrive whole"}
		var notWhole *bodyNotWholeError
		if errors.As(err, &notWhole) {
			p.title = "The upload did not arrive whole"
			p.detail = notWhole.Error()
		}
		return p
	case is(domain.ErrInvalidArgument), is(domain.ErrBadDigest), is(domain.ErrInvalidRange),
		is(domain.ErrCustomerKeyRequired):
		return problem{status: http.StatusBadRequest, code: "InvalidArgument", title: "Invalid request"}
	case is(errNotImplemented):
		return problem{status: http.StatusNotImplemented, code: "NotImplemented", title: "Not available on this node"}
	case is(domain.ErrOutcomeUnknown):
		// A change whose outcome is not known may have been committed. A
		// 503 with Retry-After would invite the caller to make it again -
		// and a change may be sent without an Idempotency-Key. It is an
		// internal error, also where the chain says, besides, that
		// something was unavailable.
		return problem{status: http.StatusInternalServerError, code: "InternalError", title: "Internal error"}
	case is(domain.ErrUnavailable), is(domain.ErrNotLeader), is(domain.ErrInsufficientDrives),
		is(domain.ErrKeyUnavailable), is(domain.ErrShuttingDown), is(domain.ErrDriveOffline), is(domain.ErrNoTopology),
		is(context.DeadlineExceeded), is(context.Canceled):
		return problem{status: http.StatusServiceUnavailable, code: "ServiceUnavailable", title: "Temporarily unavailable"}
	default:
		return problem{status: http.StatusInternalServerError, code: "InternalError", title: "Internal error"}
	}
}

// fail answers a request with the problem an error stands for.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	info := infoOf(ctx)
	p := problemOf(err)
	var overLimit *object.TooLargeError
	info.overUploadLimit = errors.As(err, &overLimit)
	// An outcome that is not known is no refusal, whatever else is said.
	info.bodyNotWhole = (errors.Is(err, domain.ErrIncompleteBody) || errors.Is(err, domain.ErrBodyNotWhole)) && !errors.Is(err, domain.ErrOutcomeUnknown)
	if info.sessionEnded && !info.started {
		httpsession.Clear(w)
	}
	switch {
	case info.started:
		// The response has begun - a download failed part-way. Nothing
		// more can be said in it: with the write deadline in the past
		// net/http closes the connection, and the client sees a transfer
		// that fell short.
		level := slog.LevelError
		if errors.Is(err, domain.ErrPreviewTooLarge) || errors.Is(err, domain.ErrNotPreviewable) || errors.Is(err, os.ErrDeadlineExceeded) {
			// No fault of the node: a preview cut off where the object was
			// found to be no thing to show (a GIF frame past its screen),
			// or a client that stopped taking what it asked for.
			level = slog.LevelWarn
		}
		h.cfg.Logger.Log(ctx, level, "response aborted", slog.String("request_id", info.id), slog.Any("error", err))
		_ = http.NewResponseController(w).SetWriteDeadline(time.Unix(1, 0))
		return
	case p.status >= http.StatusInternalServerError:
		// What went wrong inside is for the log, not for the caller.
		switch {
		case errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled):
			// Nothing went wrong inside: the caller went away - the
			// console asked for something else - and what it had asked for
			// was given up. That is said, and it is no error of this node.
			// A fault that only happens to meet a caller who left is
			// still a fault, and is logged as one below.
			h.cfg.Logger.InfoContext(ctx, "request cancelled by the client", slog.String("request_id", info.id), slog.Any("error", err))
		case errors.Is(err, domain.ErrUpgradeUnavailable):
			// How the deployment was set up, not a fault (ADR-0029).
			h.cfg.Logger.InfoContext(ctx, "request refused", slog.String("request_id", info.id), slog.Any("error", err))
		case errors.Is(err, domain.ErrThrottled):
			// A request that waited in the throttle's queues while the
			// node stops (ADR-0059 item 16): it never started, and a retry
			// on another node is safe. No fault.
			h.cfg.Logger.InfoContext(ctx, "request refused: the node stops", slog.String("request_id", info.id))
		case errors.Is(err, domain.ErrTooManyBuckets):
			// A limit of the size of the deployment, not an outage.
			h.cfg.Logger.WarnContext(ctx, "request refused", slog.String("request_id", info.id), slog.Any("error", err))
		default:
			h.cfg.Logger.ErrorContext(ctx, "request failed", slog.String("request_id", info.id), slog.Any("error", err))
		}
		var mailTest *app.MailTestError
		isMailTest := errors.As(err, &mailTest)
		if p.status == http.StatusServiceUnavailable && !isMailTest {
			// Not for a failed test email: what fixes it is a change of the
			// settings, not a moment's wait.
			w.Header().Set("Retry-After", "1")
		}
		if isMailTest {
			p.detail = mailTestDetail(mailTest.Failure)
		}
		if errors.Is(err, domain.ErrTooManyBuckets) {
			// One of the failures of this kind a caller is told about, in
			// words of this adapter: it tells nothing of what is inside,
			// and without it the caller would wait for what does not pass.
			p.detail = detailTooManyBuckets
		}
		var below *ports.BelowLevelError
		if errors.As(err, &below) {
			// A rolling upgrade under way, not a fault: the levels are no
			// secret (GET /settings says the cluster's), and the console
			// says from them what waits for the upgrade (ADR-0047).
			p.detail = below.Detail()
		}
	case p.status == http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer realm="cactusfs"`)
	case p.code == codeThrottled:
		// How long until the limits would let the request through: told
		// by the throttle, at least a second.
		retry := int64(1)
		var refused *throttle.RefusedError
		if errors.As(err, &refused) {
			retry = refused.RetryAfterSeconds()
		}
		w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
	case p.code == codeTooManyRequests:
		// The node is busy with this caller's own work, or with as much
		// as it does at a time: a moment later there is room again. A
		// check for releases says when it may be asked again.
		retry := "1"
		var throttled *app.CheckThrottledError
		var limited *ports.ThrottledError
		switch {
		case errors.As(err, &throttled):
			retry = strconv.Itoa(int(math.Ceil(throttled.RetryAfter.Seconds())))
		case errors.As(err, &limited):
			// A bound of the rate of the work, such as the tests of a
			// target (ADR-0056): when there is room again.
			retry = strconv.Itoa(max(int(math.Ceil(limited.RetryAfter.Seconds())), 1))
		}
		w.Header().Set("Retry-After", retry)
		p.detail = publicDetail(err)
	case p.status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "300")
	case p.status == http.StatusForbidden, p.status == http.StatusLocked:
		// A refusal says nothing about what it protects.
	case p.code == codeEntityInUse:
		p.detail = detailEntityInUse
	case info.overUploadLimit, p.code == codeIncompleteBody && p.detail != "":
		// The limit, in bytes, as problemOf said it (ADR-0046), or the
		// sizes of a body that is not the whole file (PLAN BK.1): what
		// the console tells its user.
	case p.code == codeReleaseNotVerified:
		// The whole chain to the log: it names no secret - the source's
		// origin at most, never a path, a token or a password.
		h.cfg.Logger.WarnContext(ctx, "upgrade refused: the release did not verify", slog.String("request_id", info.id), slog.Any("error", err))
		p.detail = detailReleaseNotVerified
	default:
		p.detail = publicDetail(err)
		p.faults = refusedFaults(p, err)
	}
	h.problem(w, r, p)
}

// refusedFaults are the faults a 400 that refuses a policy document gives
// with it (ADR-0032): InvalidPolicy for a bucket's or a sub-bucket's policy,
// InvalidArgument for a named policy or the inline policy of an API key.
// They are what the use case's parse of the document the caller sent found
// (app.PolicyFaults), and never those of a document already stored; none
// for any other answer.
func refusedFaults(p problem, err error) []iam.PolicyFault {
	if p.status != http.StatusBadRequest || (p.code != "InvalidPolicy" && p.code != "InvalidArgument") {
		return nil
	}
	refused, ok := app.PolicyFaults(err)
	if !ok {
		return nil
	}
	return refused.Faults()
}

// maxDetail bounds the detail of a problem, in bytes.
const maxDetail = 512

// publicDetail is what a caller is told of an error that is theirs to
// correct: what the use case says of it - which field, which role does not
// exist, why a policy is not understood - and not the chain of calls it
// passed through on its way out ("iam.UpdateUser: raftmeta.PutUser: ..."),
// which names the code inside. Every part of the message that is no more
// than a qualified name of a function is left out; what is left is bounded.
func publicDetail(err error) string {
	var lines []string
	for line := range strings.SplitSeq(err.Error(), "\n") {
		var kept []string
		for part := range strings.SplitSeq(line, ": ") {
			if part = strings.TrimSpace(part); part != "" && !callSite(part) {
				kept = append(kept, part)
			}
		}
		if len(kept) > 0 {
			lines = append(lines, strings.Join(kept, ": "))
		}
	}
	detail := strings.Join(lines, "; ")
	if len(detail) > maxDetail {
		detail = strings.ToValidUTF8(detail[:maxDetail], "") + "..."
	}
	return detail
}

// callSite reports whether s is the qualified name of a function, as the
// use cases and adapters begin their errors with: "iam.UpdateUser",
// "idempotency.fingerprint", "raftmeta.PutUser" - an identifier, a dot and
// an identifier, and nothing else.
func callSite(s string) bool {
	pkg, fn, ok := strings.Cut(s, ".")
	if !ok || pkg == "" || fn == "" || pkg[0] < 'a' || pkg[0] > 'z' {
		return false
	}
	identifier := func(word string) bool {
		for i, c := range word {
			letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
			if !letter && (i == 0 || c < '0' || c > '9') {
				return false
			}
		}
		return true
	}
	return identifier(pkg) && identifier(fn)
}

func (h *Handler) problem(w http.ResponseWriter, r *http.Request, p problem) {
	info := infoOf(r.Context())
	h.drainUnread(w, r, info)
	body := api.Problem{Type: "about:blank", Title: p.title, Status: p.status, Code: p.code}
	if p.detail != "" {
		body.Detail = &p.detail
	}
	if info.id != "" {
		body.RequestId = &info.id
	}
	if len(p.faults) > 0 {
		faults := faultsOf(p.faults)
		body.Faults = &faults
	}
	if p.scope != "" {
		body.Scope = &p.scope
	}
	instance := r.URL.Path
	body.Instance = &instance
	response := api.GetSessiondefaultApplicationProblemPlusJSONResponse{Body: body, StatusCode: p.status}
	if err := response.VisitGetSessionResponse(w); err != nil {
		h.cfg.Logger.ErrorContext(r.Context(), "write problem", slog.String("request_id", info.id), slog.Any("error", err))
	}
}

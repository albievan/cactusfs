package adminapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/adapters/httpsession"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/mail"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/release"
	"github.com/albievan/cactusfs/internal/domain/tagging"
	"github.com/albievan/cactusfs/internal/ports"
)

// operations implements the generated server interface: one method per
// operation of the contract. A method translates and calls a use case; an
// error it returns becomes a problem+json answer in Handler.fail.
type operations struct {
	h *Handler
}

var _ api.StrictServerInterface = (*operations)(nil)

func who(ctx context.Context) iam.Principal { return infoOf(ctx).principal }

// --- session ---

// server is the build of this node, as the contract says it. Only answers
// to authenticated callers carry it.
func (o *operations) server() api.ServerVersion {
	build := o.h.cfg.Build
	return api.ServerVersion{Version: build.Version, Build: build.Build, Commit: stringOrNil(build.Commit)}
}

// SignIn implements api.StrictServerInterface.
func (o *operations) SignIn(ctx context.Context, request api.SignInRequestObject) (api.SignInResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	signed, err := o.h.cfg.Sessions.SignIn(ctx, request.Body.Username, request.Body.Password, infoOf(ctx).session)
	if errors.Is(err, domain.ErrAccessDenied) {
		// Not who they say they are: 401, and no word about why.
		return nil, errors.Join(errUnauthenticated, err)
	}
	if err != nil {
		return nil, err
	}
	// The browser keeps the cookie for as long as the session can be
	// locked, which is longer than to its timeout: it is what unlocks.
	cookie := httpsession.Cookie(signed.Token, signed.CookieExpires).String()
	return api.SignIn200JSONResponse{
		Body: api.Session{
			User: signed.User, CsrfToken: signed.CSRFToken, ExpiresAt: signed.ExpiresAt, Server: o.server(),
			MaxUploadBytes: o.uploadLimitOf(ctx, iam.Principal{User: signed.User}),
		},
		Headers: api.SignIn200ResponseHeaders{SetCookie: &cookie},
	}, nil
}

// GetSession implements api.StrictServerInterface.
func (o *operations) GetSession(ctx context.Context, _ api.GetSessionRequestObject) (api.GetSessionResponseObject, error) {
	info := infoOf(ctx)
	identity := api.Identity{Kind: api.IdentityKindUser, Via: api.IdentityViaApiKey, Server: o.server()}
	if info.principal.Root {
		identity.Kind = api.IdentityKindRoot
	} else {
		identity.User = &info.principal.User
	}
	if info.token != "" {
		identity.Via = api.IdentityViaSession
		// What the session is - locked or not - is the use case's to say.
		status, err := o.h.cfg.Sessions.Status(ctx, info.token)
		if errors.Is(err, domain.ErrAccessDenied) {
			// It ended between the authentication of this request and now.
			return nil, errors.Join(errUnauthenticated, err)
		}
		if err != nil {
			return nil, err
		}
		identity.Locked, identity.ExpiresAt, identity.LockEndsAt = &status.Locked, &status.ExpiresAt, timeOrNil(status.LockEndsAt)
		identity.CsrfToken, err = o.csrfTokenOf(ctx, info.token)
		if err != nil {
			return nil, err
		}
	} else {
		identity.AccessKeyId = &info.principal.AccessKeyID
	}
	identity.MaxUploadBytes = o.uploadLimitOf(ctx, info.principal)
	return api.GetSession200JSONResponse(identity), nil
}

// csrfTokenOf is the CSRF token of the session of token as GET /session
// tells it to the browser that holds the session's cookie, so that every
// tab holds the token of the session there is now; nil when the use case
// has none to tell.
func (o *operations) csrfTokenOf(ctx context.Context, token string) (*string, error) {
	csrf, err := o.h.cfg.Sessions.CSRFToken(ctx, token)
	if errors.Is(err, domain.ErrAccessDenied) {
		// It ended between the authentication of this request and now.
		return nil, errors.Join(errUnauthenticated, err)
	}
	if err != nil || csrf == "" {
		return nil, err
	}
	return &csrf, nil
}

// SignOut implements api.StrictServerInterface.
func (o *operations) SignOut(ctx context.Context, _ api.SignOutRequestObject) (api.SignOutResponseObject, error) {
	info := infoOf(ctx)
	if info.token != "" {
		if err := o.h.cfg.Sessions.SignOut(ctx, info.token, info.session); err != nil {
			return nil, err
		}
	}
	cookie := httpsession.Expired().String()
	return api.SignOut204Response{Headers: api.SignOut204ResponseHeaders{SetCookie: &cookie}}, nil
}

// UnlockSession implements api.StrictServerInterface. Whether the password
// unlocks the session, and what follows from one that does not, is the use
// case's; this carries the tokens.
func (o *operations) UnlockSession(ctx context.Context, request api.UnlockSessionRequestObject) (api.UnlockSessionResponseObject, error) {
	info := infoOf(ctx)
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	if info.token == "" {
		return nil, fmt.Errorf("%w: the request was made with an API key, which has no session to unlock", domain.ErrInvalidArgument)
	}
	unlocked, err := o.h.cfg.Sessions.Unlock(ctx, info.token, request.Body.Password, info.session)
	if errors.Is(err, domain.ErrCredentialNotFound) && errors.Is(err, domain.ErrTooManyAttempts) {
		// This request ended the session, for too many wrong passwords:
		// 401, and the browser forgets its cookie. A session that had
		// ended before is a 401 too, and the cookie is left alone: it may
		// be this session, unlocked a moment ago by the same request sent
		// twice, and the cookie the browser has by now is the new one.
		info.sessionEnded = true
	}
	if err != nil {
		return nil, err
	}
	cookie := httpsession.Cookie(unlocked.Token, unlocked.CookieExpires).String()
	return api.UnlockSession200JSONResponse{
		Body: api.Session{
			User: unlocked.User, CsrfToken: unlocked.CSRFToken, ExpiresAt: unlocked.ExpiresAt, Server: o.server(),
			MaxUploadBytes: o.uploadLimitOf(ctx, iam.Principal{User: unlocked.User}),
		},
		Headers: api.UnlockSession200ResponseHeaders{SetCookie: &cookie},
	}, nil
}

// --- buckets ---

// ListBuckets implements api.StrictServerInterface.
func (o *operations) ListBuckets(ctx context.Context, request api.ListBucketsRequestObject) (api.ListBucketsResponseObject, error) {
	if d := request.Params.Details; d == nil || !*d {
		buckets, err := o.h.cfg.Buckets.List(ctx, who(ctx))
		if err != nil {
			return nil, err
		}
		out := make(api.ListBuckets200JSONResponse, len(buckets))
		for i, b := range buckets {
			out[i] = api.Bucket{Name: b.Name, CreatedAt: b.CreatedAt}
		}
		return out, nil
	}
	// What of each bucket the caller may be shown is the use case's to
	// say: this maps what it answers.
	detailed, err := o.h.cfg.Buckets.ListDetailed(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListBuckets200JSONResponse, len(detailed))
	for i, d := range detailed {
		out[i] = api.Bucket{Name: d.Bucket.Name, CreatedAt: d.Bucket.CreatedAt, Details: bucketDetailsOf(d)}
	}
	return out, nil
}

// bucketDetailsOf maps what a list says of a bucket beyond its name to the
// contract.
func bucketDetailsOf(d app.BucketDetail) *api.BucketDetails {
	out := api.BucketDetails{AccessIncluded: d.AccessIncluded, PolicyIncluded: d.PolicyIncluded}
	if d.AccessIncluded {
		if d.Bucket.CreatedBy != "" {
			out.CreatedBy = &d.Bucket.CreatedBy
		}
		activity := api.BucketActivity{
			Uploads:   make([]api.BucketActivityEntry, len(d.Activity.Uploads)),
			Downloads: make([]api.BucketActivityEntry, len(d.Activity.Downloads)),
		}
		for i, u := range d.Activity.Uploads {
			activity.Uploads[i] = activityEntryOf(u.At, u.By, u.Key, false)
		}
		for i, r := range d.Activity.Downloads {
			activity.Downloads[i] = activityEntryOf(r.At, r.By, r.Key, r.Presigned)
		}
		out.Activity = &activity
	}
	if d.PolicyIncluded && d.Policy != nil {
		out.Policy = &api.BucketPolicySummary{Statements: d.Policy.Statements, OpenToAnyone: d.Policy.OpenToAnyone}
	}
	return &out
}

// activityEntryOf maps one upload or download to the contract. A key the
// use case withheld is empty, and is left out.
func activityEntryOf(at time.Time, by, key string, presigned bool) api.BucketActivityEntry {
	entry := api.BucketActivityEntry{At: at, By: by}
	if key != "" {
		entry.Key = &key
	}
	if presigned {
		entry.Presigned = &presigned
	}
	return entry
}

// CreateBucket implements api.StrictServerInterface.
func (o *operations) CreateBucket(ctx context.Context, request api.CreateBucketRequestObject) (api.CreateBucketResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	// A bucket made here keeps its tags in lower case from the start
	// (ADR-0018): the use case makes it so, and takes the bucket back when
	// it cannot.
	// The answer is the bucket as it was written: whoever may make a
	// bucket need not be allowed to list it, and nothing is read again.
	b, err := o.h.cfg.Buckets.CreateLowercasing(ctx, who(ctx), request.Body.Name)
	if err != nil {
		return nil, err
	}
	return api.CreateBucket201JSONResponse{Name: b.Name, CreatedAt: b.CreatedAt}, nil
}

// GetBucket implements api.StrictServerInterface.
func (o *operations) GetBucket(ctx context.Context, request api.GetBucketRequestObject) (api.GetBucketResponseObject, error) {
	b, err := o.h.cfg.Buckets.Get(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucket200JSONResponse{Name: b.Name, CreatedAt: b.CreatedAt}, nil
}

// DeleteBucket implements api.StrictServerInterface.
func (o *operations) DeleteBucket(ctx context.Context, request api.DeleteBucketRequestObject) (api.DeleteBucketResponseObject, error) {
	if err := o.h.cfg.Buckets.Delete(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucket204Response{}, nil
}

// --- objects ---

const defaultListLimit = 200

// GetBucketLinks implements api.StrictServerInterface.
func (o *operations) GetBucketLinks(ctx context.Context, request api.GetBucketLinksRequestObject) (api.GetBucketLinksResponseObject, error) {
	if o.h.cfg.BucketLinks == nil {
		return nil, notYet("bucket links")
	}
	links, err := o.h.cfg.BucketLinks.Links(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	out := api.GetBucketLinks200JSONResponse{
		Bucket: links.Bucket, Arn: iam.Resource{Bucket: links.Bucket}.String(), ObjectsArn: iam.Resource{Bucket: links.Bucket, Key: "*"}.String(),
		Policies:      make([]api.LinkedPolicy, len(links.Policies)),
		RolesIncluded: links.RolesIncluded, Roles: make([]api.LinkedRole, len(links.Roles)),
		GroupsIncluded: links.GroupsIncluded, Groups: make([]api.LinkedGroup, len(links.Groups)),
		UsersIncluded: links.UsersIncluded, Users: make([]api.LinkedUser, len(links.Users)),
	}
	for i, p := range links.Policies {
		statements := make([]api.LinkedStatement, len(p.Statements))
		for j, s := range p.Statements {
			statements[j] = api.LinkedStatement{
				Index: s.Index, Sid: stringOrNil(s.Sid), Effect: api.LinkedStatementEffect(s.Effect),
				Actions: orEmpty(s.Actions), Resources: orEmpty(s.Resources), Conditional: s.Conditional,
				Bucket: s.Bucket, Objects: api.LinkedStatementObjects(s.Objects),
			}
		}
		out.Policies[i] = api.LinkedPolicy{Name: p.Name, BuiltIn: p.BuiltIn, Statements: statements}
	}
	for i, r := range links.Roles {
		out.Roles[i] = api.LinkedRole{Name: r.Name, Policies: orEmpty(r.Policies)}
	}
	for i, g := range links.Groups {
		out.Groups[i] = api.LinkedGroup{Name: g.Name, Roles: orEmpty(g.Roles)}
	}
	for i, u := range links.Users {
		policies := orEmpty(u.Policies)
		out.Users[i] = api.LinkedUser{Name: u.Name, Disabled: u.Disabled, Roles: orEmpty(u.Roles), Groups: orEmpty(u.Groups), Policies: &policies}
	}
	return out, nil
}

// GetBucketUsage implements api.StrictServerInterface.
func (o *operations) GetBucketUsage(ctx context.Context, request api.GetBucketUsageRequestObject) (api.GetBucketUsageResponseObject, error) {
	usage, err := o.h.cfg.Objects.Usage(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	out := api.GetBucketUsage200JSONResponse{
		ObjectCount: usage.Objects, TotalSize: usage.Bytes, Complete: usage.Complete, Exact: usage.Exact,
		QuotaBytes: positiveOrNil(usage.QuotaBytes),
	}
	if usage.Exact {
		// The figures of the record; absent when they were counted for
		// this request, which does not count them.
		out.Versions, out.StoredBytes, out.UploadBytes = &usage.Versions, &usage.StoredBytes, &usage.UploadBytes
	}
	return out, nil
}

// ListObjects implements api.StrictServerInterface.
func (o *operations) ListObjects(ctx context.Context, request api.ListObjectsRequestObject) (api.ListObjectsResponseObject, error) {
	opts := object.ListOptions{MaxKeys: defaultListLimit}
	if p := request.Params.Prefix; p != nil {
		opts.Prefix = *p
	}
	if d := request.Params.Delimiter; d != nil {
		opts.Delimiter = *d
	}
	if c := request.Params.ContinuationToken; c != nil {
		opts.Continuation = *c
	}
	if l := request.Params.Limit; l != nil {
		if *l < 1 || *l > object.MaxListKeys {
			return nil, fmt.Errorf("%w: limit must be 1 to %d", domain.ErrInvalidArgument, object.MaxListKeys)
		}
		opts.MaxKeys = *l
	}
	// Whether the caller may be shown what was asked for with "access" is
	// the use case's to say: this maps what it answers.
	listing, err := o.h.cfg.Objects.ListWithAccess(ctx, who(ctx), request.Bucket, opts, request.Params.Access != nil && *request.Params.Access)
	if err != nil {
		return nil, err
	}
	page := listing.Page
	out := api.ObjectList{
		Objects: make([]api.ObjectSummary, len(page.Objects)), CommonPrefixes: page.CommonPrefixes, Truncated: page.Truncated,
		AccessIncluded: listing.Included,
	}
	if out.CommonPrefixes == nil {
		out.CommonPrefixes = []string{}
	}
	for i, v := range page.Objects {
		out.Objects[i] = api.ObjectSummary{Key: v.Key, Size: v.Size, Etag: v.ETag, LastModified: v.ModifiedAt}
		if i < len(listing.Access) && listing.Access[i] != nil {
			out.Objects[i].Access = accessSummaryOf(*listing.Access[i])
		}
	}
	if page.Truncated {
		out.NextContinuationToken = &page.NextContinuation
	}
	return api.ListObjects200JSONResponse(out), nil
}

func metadataOf(v object.Version) api.ObjectMetadata {
	out := api.ObjectMetadata{
		Bucket: v.Bucket, Key: v.Key, Size: v.Size, Etag: v.ETag, LastModified: v.ModifiedAt,
		ContentType: v.ContentType, Encryption: v.Encryption.Scheme,
	}
	// A status no rule gave the version is absent, and so is one the
	// contract does not name (a newer release's, read from a newer entry):
	// the field is an enum, and a word outside it would break a client.
	if s := api.ObjectMetadataReplicationStatus(v.Replication); s.Valid() {
		out.ReplicationStatus = &s
	}
	return out
}

// GetObjectMetadata implements api.StrictServerInterface.
func (o *operations) GetObjectMetadata(ctx context.Context, request api.GetObjectMetadataRequestObject) (api.GetObjectMetadataResponseObject, error) {
	// As a read would see it: the metadata of an object under a customer
	// key is for the holder of that key, which this API never is.
	v, err := o.h.cfg.Objects.Stat(ctx, who(ctx), app.GetInput{Bucket: request.Bucket, Key: request.Params.Key})
	if err != nil {
		return nil, err
	}
	return api.GetObjectMetadata200JSONResponse(metadataOf(v)), nil
}

// accessSummaryOf maps what a listing says of the access to an object to the
// contract.
func accessSummaryOf(a app.AccessSummary) *api.ObjectAccessSummary {
	out := api.ObjectAccessSummary{UploadedAt: a.UploadedAt, DownloadCount: a.Downloads, CopyCount: a.Copies}
	if a.UploadedBy != "" {
		out.UploadedBy = &a.UploadedBy
	}
	if !a.LastDownloadedAt.IsZero() {
		out.LastDownloadedAt = &a.LastDownloadedAt
	}
	return &out
}

// accessOf maps what is known of the reading of a version to the contract.
func accessOf(a app.ObjectAccess) api.ObjectAccess {
	out := api.ObjectAccess{
		UploadedAt: a.Version.ModifiedAt, DownloadCount: a.Access.Downloads, CopyCount: a.Access.Copies,
		Readers:      make([]api.ObjectReader, len(a.Access.Readers)),
		OtherReaders: a.Access.OtherReaders, OtherDownloads: a.Access.OtherDownloads, OtherCopies: a.Access.OtherCopies,
	}
	if a.Version.CreatedBy != "" {
		out.UploadedBy = &a.Version.CreatedBy
	}
	if !a.Access.LastAt.IsZero() {
		out.LastDownloadedAt = &a.Access.LastAt
	}
	for i, r := range a.Access.Readers {
		out.Readers[i] = api.ObjectReader{Who: r.Who, Presigned: r.Presigned, Downloads: r.Downloads, Copies: r.Copies, LastAt: r.LastAt}
	}
	return out
}

// GetObjectAccess implements api.StrictServerInterface.
func (o *operations) GetObjectAccess(ctx context.Context, request api.GetObjectAccessRequestObject) (api.GetObjectAccessResponseObject, error) {
	// Which version is named is read by the use case, after it has asked
	// whether the caller may know anything of the object at all.
	version := ""
	if id := request.Params.VersionId; id != nil {
		version = *id
	}
	access, err := o.h.cfg.Objects.Access(ctx, who(ctx), request.Bucket, request.Params.Key, version)
	if err != nil {
		return nil, err
	}
	return api.GetObjectAccess200JSONResponse(accessOf(access)), nil
}

// GetObject implements api.StrictServerInterface. The content is always
// sent as an attachment of an opaque type: whatever was uploaded, a browser
// saves it and never renders it on the console's origin.
func (o *operations) GetObject(ctx context.Context, request api.GetObjectRequestObject) (api.GetObjectResponseObject, error) {
	out, err := o.h.cfg.Objects.Get(ctx, who(ctx), app.GetInput{Bucket: request.Bucket, Key: request.Params.Key})
	if err != nil {
		return nil, err
	}
	v := out.Version
	disposition := attachment(v.Key)
	modified := v.ModifiedAt.UTC().Format(http.TimeFormat)
	return api.GetObject200ApplicationoctetStreamResponse{
		Body: out.Body, ContentLength: v.Size,
		Headers: api.GetObject200ResponseHeaders{
			ContentDisposition: &disposition, ContentLength: &v.Size, ETag: &v.ETag, LastModified: &modified,
		},
	}, nil
}

// attachment is the Content-Disposition of an object's content: saved, and
// never shown, by a browser that is sent it.
func attachment(key string) string {
	if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(key)}); disposition != "" {
		return disposition
	}
	return "attachment"
}

// The headers of a preview that are always the same (ADR-0028): whatever a
// preview holds, a browser that is sent it navigates to nothing, runs
// nothing, and hands it to no other origin.
const (
	previewPolicy         = "sandbox; default-src 'none'"
	previewResourcePolicy = "same-origin"
)

// errPreviewNeedsCustomerKey marks an object under SSE-C asked for as a
// preview. Of a preview, which this API can never make with a customer key,
// that is a conflict with the state of the object (409) and not, as of a
// request that could have carried the key, a request to be made otherwise
// (400): the contract of previewObject says so, and the other operations
// keep their answer.
var errPreviewNeedsCustomerKey = errors.New("a preview of an object under a customer key")

// PreviewObject implements api.StrictServerInterface. Who may preview what,
// of which version and how much, is the use case's to say; this carries its
// answer, always as an opaque attachment that the console draws itself.
func (o *operations) PreviewObject(ctx context.Context, request api.PreviewObjectRequestObject) (api.PreviewObjectResponseObject, error) {
	version := ""
	if id := request.Params.VersionId; id != nil {
		version = *id
	}
	out, err := o.h.cfg.Objects.Preview(ctx, who(ctx), app.PreviewInput{Bucket: request.Bucket, Key: request.Params.Key, VersionID: version})
	if errors.Is(err, domain.ErrCustomerKeyRequired) {
		return nil, errors.Join(errPreviewNeedsCustomerKey, err)
	}
	if err != nil {
		return nil, err
	}
	// A converted image (ADR-0055) says what it was converted from: the
	// bytes are a PNG, still sent as an opaque attachment.
	// Its entity tag is weak and its own: the bytes are not the object's.
	var converted *string
	etag := out.Version.ETag
	if out.Converted != "" {
		from := string(out.Converted)
		converted = &from
		etag = `W/"` + strings.Trim(etag, `"`) + `-png"`
	}
	return api.PreviewObject200ApplicationoctetStreamResponse{
		Body: out.Body, ContentLength: out.Length,
		Headers: api.PreviewObject200ResponseHeaders{
			ContentDisposition: attachment(out.Version.Key), ContentLength: out.Length, ETag: etag,
			ContentSecurityPolicy: previewPolicy, CrossOriginResourcePolicy: previewResourcePolicy,
			XCactusFSPreviewKind: api.PreviewKind(out.Kind), XCactusFSPreviewTruncated: out.Truncated,
			XCactusFSPreviewConverted: converted,
		},
	}, nil
}

// contentTag is the entity tag of an object stored through this API: a
// SHA-256 of the content, cut to the length S3 clients expect and marked,
// like the tag of a multipart upload, as not being an MD5.
func contentTag(sum hash.Hash) string {
	return `"` + hex.EncodeToString(sum.Sum(nil))[:32] + `-1"`
}

// bodyNotWholeError refuses an upload whose body is not the size of the
// file its client said it meant to send. Its sizes are the caller's own,
// and are what the problem's detail says.
type bodyNotWholeError struct {
	body, file int64
}

// Error implements error.
func (e *bodyNotWholeError) Error() string {
	if e.body < 0 {
		return fmt.Sprintf("the body has no Content-Length; the file is %d bytes", e.file)
	}
	return fmt.Sprintf("the body is %d bytes; the file is %d", e.body, e.file)
}

// Unwrap makes it a domain.ErrBodyNotWhole.
func (e *bodyNotWholeError) Unwrap() error { return domain.ErrBodyNotWhole }

// originalPath decodes the header X-CactusFS-Original-Path (ADR-0054):
// percent-encoded UTF-8, as encodeURIComponent writes it, of at most
// object.MaxOriginalPath bytes once decoded. No header, or an empty one, is
// no path. One that does not decode is refused, and the error holds
// nothing of it.
func originalPath(header *string) (string, error) {
	if header == nil || *header == "" {
		return "", nil
	}
	path, err := url.PathUnescape(*header)
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: %s is not percent-encoded", domain.ErrInvalidArgument, headerOriginalPath)
	case len(path) > object.MaxOriginalPath:
		return "", fmt.Errorf("%w: %s is longer than %d bytes", domain.ErrInvalidArgument, headerOriginalPath, object.MaxOriginalPath)
	case !utf8.ValidString(path):
		return "", fmt.Errorf("%w: %s is not UTF-8", domain.ErrInvalidArgument, headerOriginalPath)
	}
	return path, nil
}

// PutObject implements api.StrictServerInterface.
func (o *operations) PutObject(ctx context.Context, request api.PutObjectRequestObject) (api.PutObjectResponseObject, error) {
	size := infoOf(ctx).contentLength
	if size < 0 {
		// A client that said how large the file is and sent no
		// Content-Length did not send the file as said: refused as a body
		// that is not whole, whose answer is not kept, so that the same
		// upload sent again under its key is carried out (PLAN BK.4).
		if file := request.Params.XCactusFSContentLength; file != nil {
			return nil, &bodyNotWholeError{body: size, file: *file}
		}
		return nil, fmt.Errorf("%w: Content-Length is required", domain.ErrInvalidArgument)
	}
	// The size of the file the client means to send (PLAN BK.1): a body
	// that is not that size is not the file, whatever Content-Length says of
	// it, and is refused before any of it is read or stored. A browser has
	// sent an upload so, with an empty body and Content-Length: 0.
	if file := request.Params.XCactusFSContentLength; file != nil {
		if *file < 0 || *file > object.MaxSize {
			return nil, fmt.Errorf("%w: %s must be 0 to %d", domain.ErrInvalidArgument, headerFileLength, int64(object.MaxSize))
		}
		if *file != size {
			return nil, &bodyNotWholeError{body: size, file: *file}
		}
	}
	// The tags are passed on as they were given, a key given twice
	// included: whether they may be given and kept is the use case's.
	var tags []object.Tag
	if tagging := request.Params.XCactusFSTagging; tagging != nil {
		parsed, err := object.ParseTagging(*tagging)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", headerTagging, err)
		}
		tags = parsed
	}
	path, err := originalPath(request.Params.XCactusFSOriginalPath)
	if err != nil {
		return nil, err
	}
	contentType := "application/octet-stream"
	if t := request.Params.ContentType; t != nil && *t != "" {
		contentType = *t
	}
	sum := sha256.New()
	v, err := o.h.cfg.Objects.Put(ctx, who(ctx), app.PutInput{
		Bucket: request.Bucket, Key: request.Params.Key, Body: io.TeeReader(request.Body, sum), Size: size, Abort: infoOf(ctx).abortRead,
		ContentType: contentType, Tags: tags,
		// Every upload of this API is given the automatic tags (ADR-0054);
		// which, and how, is the use case's.
		Automatic: &app.AutomaticInput{OriginalPath: path},
		Verify:    func() (string, error) { return contentTag(sum), nil },
	})
	if err != nil {
		return nil, err
	}
	return api.PutObject200JSONResponse(metadataOf(v)), nil
}

// DeleteObject implements api.StrictServerInterface.
func (o *operations) DeleteObject(ctx context.Context, request api.DeleteObjectRequestObject) (api.DeleteObjectResponseObject, error) {
	if _, err := o.h.cfg.Objects.Delete(ctx, who(ctx), app.DeleteInput{Bucket: request.Bucket, Key: request.Params.Key}); err != nil {
		return nil, err
	}
	return api.DeleteObject204Response{}, nil
}

// --- search ---

// Search implements api.StrictServerInterface.
func (o *operations) Search(ctx context.Context, request api.SearchRequestObject) (api.SearchResponseObject, error) {
	if p := request.Params.Prefix; p != nil && *p == "" {
		return nil, fmt.Errorf("%w: a prefix is not empty", domain.ErrInvalidArgument)
	}
	in := app.SearchInput{
		Query: request.Params.Q, Bucket: optional(request.Params.Bucket), Prefix: optional(request.Params.Prefix),
		Continuation: optional(request.Params.Continuation),
	}
	if l := request.Params.Limit; l != nil {
		// Zero is the use case's word for "not said"; here it was said.
		if *l < 1 || *l > app.MaxSearchLimit {
			return nil, fmt.Errorf("%w: limit must be 1 to %d", domain.ErrInvalidArgument, app.MaxSearchLimit)
		}
		in.Limit = *l
	}
	found, err := o.h.cfg.Search.Search(ctx, who(ctx), in)
	if err != nil {
		return nil, err
	}
	out := api.SearchResults{
		Results: make([]api.SearchResult, len(found.Results)), Match: api.SearchResultsMatch(found.MatchKind),
		Examined: found.Examined, Complete: found.Complete, NextContinuation: stringOrNil(found.NextContinuation),
	}
	for i, r := range found.Results {
		switch r.Kind {
		case app.SearchResultBucket:
			out.Results[i] = api.SearchResult{Kind: app.SearchResultBucket, Bucket: r.Bucket}
			continue
		case app.SearchResultSubBucket:
			path := r.Path
			out.Results[i] = api.SearchResult{Kind: app.SearchResultSubBucket, Bucket: r.Bucket, Path: &path}
			continue
		}
		out.Results[i] = api.SearchResult{
			Kind: app.SearchResultObject, Bucket: r.Bucket, Key: &r.Key, Size: &r.Size,
			LastModified: timeOrNil(r.ModifiedAt), Etag: stringOrNil(r.ETag),
		}
	}
	return api.Search200JSONResponse(out), nil
}

// --- users ---

func names(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func optional[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// versionOf is the version an If-Match header names, its quotes taken off;
// "" when there is none. "*", a weak tag and a list are refused: a version
// is one strong value, the one the node gave.
func versionOf(header *api.IfMatchVersion) (string, error) {
	if header == nil {
		return "", nil
	}
	value := strings.TrimSpace(*header)
	if value == "*" || strings.HasPrefix(value, "W/") || strings.Contains(value, ",") {
		return "", fmt.Errorf("%w: If-Match names one version, as the node gave it: not *, a weak tag or a list", domain.ErrInvalidArgument)
	}
	return strings.Trim(value, `"`), nil
}

func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func userOf(u iam.User) api.User {
	policies, version := names(u.Policies), u.Version()
	out := api.User{
		Name: u.Name, Groups: names(u.Groups), Roles: names(u.Roles), Disabled: u.Disabled,
		HasPassword: u.PasswordHash != "", CreatedAt: u.CreatedAt, Email: stringOrNil(u.Email),
		Policies: &policies, Version: &version,
	}
	// Absent when the user has none, and is held to the default.
	if u.MaxUploadBytes != 0 {
		limit := u.MaxUploadBytes
		out.MaxUploadBytes = &limit
	}
	// And so the sharing limits (ADR-0053): absent, the global settings hold.
	if u.MaxShareBytes != 0 {
		bytes := u.MaxShareBytes
		out.MaxShareBytes = &bytes
	}
	if u.MaxSharesPerDay != 0 {
		perDay := u.MaxSharesPerDay
		out.MaxSharesPerDay = &perDay
	}
	// Absent when no sign-in is recorded (ADR-0047).
	if !u.LastSignInAt.IsZero() {
		at := u.LastSignInAt.UTC()
		out.LastSignInAt = &at
	}
	return out
}

// ListUsers implements api.StrictServerInterface.
func (o *operations) ListUsers(ctx context.Context, _ api.ListUsersRequestObject) (api.ListUsersResponseObject, error) {
	users, err := o.h.cfg.IAM.ListUsers(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListUsers200JSONResponse, len(users))
	for i, u := range users {
		out[i] = userOf(u)
	}
	return out, nil
}

// CreateUser implements api.StrictServerInterface.
func (o *operations) CreateUser(ctx context.Context, request api.CreateUserRequestObject) (api.CreateUserResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	b := request.Body
	u, err := o.h.cfg.IAM.CreateUser(ctx, who(ctx), app.UserInput{
		Name: b.Name, Groups: optional(b.Groups), Roles: optional(b.Roles), Disabled: optional(b.Disabled), Password: optional(b.Password),
		Email: b.Email, Policies: b.Policies, MaxUploadBytes: b.MaxUploadBytes,
		MaxShareBytes: b.MaxShareBytes, MaxSharesPerDay: b.MaxSharesPerDay,
	})
	if err != nil {
		return nil, err
	}
	return api.CreateUser201JSONResponse(userOf(u)), nil
}

// GetUser implements api.StrictServerInterface.
func (o *operations) GetUser(ctx context.Context, request api.GetUserRequestObject) (api.GetUserResponseObject, error) {
	u, err := o.h.cfg.IAM.GetUser(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetUser200JSONResponse(userOf(u)), nil
}

// UpdateUser implements api.StrictServerInterface.
func (o *operations) UpdateUser(ctx context.Context, request api.UpdateUserRequestObject) (api.UpdateUserResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	b := request.Body
	version, err := versionOf(request.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	u, err := o.h.cfg.IAM.UpdateUser(ctx, who(ctx), app.UserInput{
		Name: request.Name, Groups: b.Groups, Roles: b.Roles, Disabled: b.Disabled, Password: optional(b.Password),
		Email: b.Email, Policies: b.Policies, MaxUploadBytes: b.MaxUploadBytes, IfMatch: version,
		MaxShareBytes: b.MaxShareBytes, MaxSharesPerDay: b.MaxSharesPerDay,
	})
	if err != nil {
		return nil, err
	}
	return api.UpdateUser200JSONResponse(userOf(u)), nil
}

// DeleteUser implements api.StrictServerInterface.
func (o *operations) DeleteUser(ctx context.Context, request api.DeleteUserRequestObject) (api.DeleteUserResponseObject, error) {
	if err := o.h.cfg.IAM.DeleteUser(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeleteUser204Response{}, nil
}

// RevokeUser implements api.StrictServerInterface.
func (o *operations) RevokeUser(ctx context.Context, request api.RevokeUserRequestObject) (api.RevokeUserResponseObject, error) {
	done, err := o.h.cfg.IAM.RevokeUser(ctx, who(ctx), request.Name)
	notStopped := false
	if err != nil {
		// The sessions ended and the keys dealt with, but the user's name
		// transformations not turned off (ADR-0044): the revocation was
		// made, and is answered as made, with that said. Any other failure
		// beside it is a failure.
		if !onlyOwnedNotStopped(err) || !done.SessionsEnded {
			return nil, err
		}
		notStopped = true
	}
	out := api.RevokeUser200JSONResponse{
		SessionsEnded: done.SessionsEnded,
		KeysRevoked:   orEmpty(done.KeysRevoked),
		KeysLeft:      orEmpty(done.KeysLeft),
	}
	if notStopped {
		out.TransformationsNotStopped = &notStopped
	}
	return out, nil
}

// onlyOwnedNotStopped reports whether err says only that what a user owns
// was not stopped: it is domain.ErrOwnedNotStopped told beside its cause
// ("...: %w: %w", the sentinel one of the two), or wraps such an error, or
// joins only such errors. An error joined beside it that is not one - keys
// that could not be listed - makes it false.
func onlyOwnedNotStopped(err error) bool {
	if err == nil {
		return false
	}
	var multi interface{ Unwrap() []error }
	if !errors.As(err, &multi) {
		return errors.Is(err, domain.ErrOwnedNotStopped)
	}
	children := multi.Unwrap()
	for _, child := range children {
		if theOwnedNotStopped(child) {
			// The sentinel itself, beside its cause.
			return true
		}
	}
	some := false
	for _, child := range children {
		if child == nil {
			continue
		}
		if !onlyOwnedNotStopped(child) {
			return false
		}
		some = true
	}
	return some
}

// theOwnedNotStopped reports whether err is domain.ErrOwnedNotStopped
// itself, wrapping nothing.
func theOwnedNotStopped(err error) bool {
	var multi interface{ Unwrap() []error }
	return errors.Is(err, domain.ErrOwnedNotStopped) && errors.Unwrap(err) == nil && !errors.As(err, &multi)
}

// orEmpty is a list that is never null in JSON.
func orEmpty(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// --- API keys ---

// documentOf turns a policy into the JSON object the contract carries.
func documentOf(d iam.Document) (api.PolicyDocument, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return api.PolicyDocument(raw), nil
}

func keyOf(k iam.APIKey) (api.APIKey, error) {
	out := api.APIKey{
		AccessKeyId: k.AccessKeyID, Owner: k.Owner, Description: k.Description, CreatedAt: k.CreatedAt,
		ExpiresAt: timeOrNil(k.ExpiresAt), LastUsedAt: timeOrNil(k.LastUsedAt),
	}
	if k.InlinePolicy != nil {
		doc, err := documentOf(*k.InlinePolicy)
		if err != nil {
			return api.APIKey{}, err
		}
		out.InlinePolicy = &doc
	}
	return out, nil
}

// ListAPIKeys implements api.StrictServerInterface.
func (o *operations) ListAPIKeys(ctx context.Context, request api.ListAPIKeysRequestObject) (api.ListAPIKeysResponseObject, error) {
	keys, err := o.h.cfg.IAM.ListAPIKeys(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	out := make(api.ListAPIKeys200JSONResponse, len(keys))
	for i, k := range keys {
		if out[i], err = keyOf(k); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListAllAPIKeys implements api.StrictServerInterface: every key of the
// deployment, without its secret (ADR-0047). Who may list them is the use
// case's to decide.
func (o *operations) ListAllAPIKeys(ctx context.Context, _ api.ListAllAPIKeysRequestObject) (api.ListAllAPIKeysResponseObject, error) {
	keys, err := o.h.cfg.IAM.ListAllAPIKeys(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListAllAPIKeys200JSONResponse, len(keys))
	for i, k := range keys {
		if out[i], err = keyOf(k); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CreateAPIKey implements api.StrictServerInterface.
func (o *operations) CreateAPIKey(ctx context.Context, request api.CreateAPIKeyRequestObject) (api.CreateAPIKeyResponseObject, error) {
	in := app.APIKeyInput{Owner: request.Name}
	if b := request.Body; b != nil {
		in.Description, in.ExpiresAt = optional(b.Description), optional(b.ExpiresAt)
		if b.InlinePolicy != nil {
			in.InlinePolicy = policyBytes(*b.InlinePolicy)
		}
	}
	creds, key, err := o.h.cfg.IAM.CreateAPIKey(ctx, who(ctx), in)
	if err != nil {
		return nil, err
	}
	out, err := keyOf(key)
	if err != nil {
		return nil, err
	}
	return api.CreateAPIKey201JSONResponse{Key: out, SecretKey: creds.SecretKey}, nil
}

// DeleteAPIKey implements api.StrictServerInterface.
func (o *operations) DeleteAPIKey(ctx context.Context, request api.DeleteAPIKeyRequestObject) (api.DeleteAPIKeyResponseObject, error) {
	if err := o.h.cfg.IAM.DeleteAPIKey(ctx, who(ctx), request.AccessKeyId); err != nil {
		return nil, err
	}
	return api.DeleteAPIKey204Response{}, nil
}

// --- groups ---

func groupOf(g iam.Group) api.Group {
	version := g.Version()
	return api.Group{Name: g.Name, Roles: names(g.Roles), CreatedAt: g.CreatedAt, Version: &version}
}

// ListGroups implements api.StrictServerInterface.
func (o *operations) ListGroups(ctx context.Context, _ api.ListGroupsRequestObject) (api.ListGroupsResponseObject, error) {
	groups, err := o.h.cfg.IAM.ListGroups(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListGroups200JSONResponse, len(groups))
	for i, g := range groups {
		out[i] = groupOf(g)
	}
	return out, nil
}

func (o *operations) putGroup(ctx context.Context, name string, roles []string, create bool) (api.Group, error) {
	if err := o.h.cfg.IAM.PutGroup(ctx, who(ctx), iam.Group{Name: name, Roles: roles}, create); err != nil {
		return api.Group{}, err
	}
	g, err := o.h.cfg.IAM.GetGroup(ctx, who(ctx), name)
	if err != nil {
		return api.Group{}, err
	}
	return groupOf(g), nil
}

// CreateGroup implements api.StrictServerInterface.
func (o *operations) CreateGroup(ctx context.Context, request api.CreateGroupRequestObject) (api.CreateGroupResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	g, err := o.putGroup(ctx, request.Body.Name, request.Body.Roles, true)
	if err != nil {
		return nil, err
	}
	return api.CreateGroup201JSONResponse(g), nil
}

// GetGroup implements api.StrictServerInterface.
func (o *operations) GetGroup(ctx context.Context, request api.GetGroupRequestObject) (api.GetGroupResponseObject, error) {
	g, err := o.h.cfg.IAM.GetGroup(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetGroup200JSONResponse(groupOf(g)), nil
}

// UpdateGroup implements api.StrictServerInterface.
func (o *operations) UpdateGroup(ctx context.Context, request api.UpdateGroupRequestObject) (api.UpdateGroupResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	version, err := versionOf(request.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	if version != "" {
		// A change at a version (PLAN Goal AA).
		if err := o.h.cfg.IAM.ReplaceGroup(ctx, who(ctx), iam.Group{Name: request.Name, Roles: request.Body.Roles}, version); err != nil {
			return nil, err
		}
		g, err := o.h.cfg.IAM.GetGroup(ctx, who(ctx), request.Name)
		if err != nil {
			return nil, err
		}
		return api.UpdateGroup200JSONResponse(groupOf(g)), nil
	}
	g, err := o.putGroup(ctx, request.Name, request.Body.Roles, false)
	if err != nil {
		return nil, err
	}
	return api.UpdateGroup200JSONResponse(g), nil
}

// DeleteGroup implements api.StrictServerInterface.
func (o *operations) DeleteGroup(ctx context.Context, request api.DeleteGroupRequestObject) (api.DeleteGroupResponseObject, error) {
	if err := o.h.cfg.IAM.DeleteGroup(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeleteGroup204Response{}, nil
}

// --- roles ---

func roleOf(r iam.Role) api.Role {
	return api.Role{Name: r.Name, Policies: names(r.Policies), BuiltIn: r.BuiltIn, CreatedAt: r.CreatedAt}
}

// ListRoles implements api.StrictServerInterface.
func (o *operations) ListRoles(ctx context.Context, _ api.ListRolesRequestObject) (api.ListRolesResponseObject, error) {
	roles, err := o.h.cfg.IAM.ListRoles(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListRoles200JSONResponse, len(roles))
	for i, r := range roles {
		out[i] = roleOf(r)
	}
	return out, nil
}

func (o *operations) putRole(ctx context.Context, name string, policies []string, create bool) (api.Role, error) {
	if err := o.h.cfg.IAM.PutRole(ctx, who(ctx), iam.Role{Name: name, Policies: policies}, create); err != nil {
		return api.Role{}, err
	}
	r, err := o.h.cfg.IAM.GetRole(ctx, who(ctx), name)
	if err != nil {
		return api.Role{}, err
	}
	return roleOf(r), nil
}

// CreateRole implements api.StrictServerInterface.
func (o *operations) CreateRole(ctx context.Context, request api.CreateRoleRequestObject) (api.CreateRoleResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	r, err := o.putRole(ctx, request.Body.Name, request.Body.Policies, true)
	if err != nil {
		return nil, err
	}
	return api.CreateRole201JSONResponse(r), nil
}

// GetRole implements api.StrictServerInterface.
func (o *operations) GetRole(ctx context.Context, request api.GetRoleRequestObject) (api.GetRoleResponseObject, error) {
	r, err := o.h.cfg.IAM.GetRole(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetRole200JSONResponse(roleOf(r)), nil
}

// UpdateRole implements api.StrictServerInterface.
func (o *operations) UpdateRole(ctx context.Context, request api.UpdateRoleRequestObject) (api.UpdateRoleResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	r, err := o.putRole(ctx, request.Name, request.Body.Policies, false)
	if err != nil {
		return nil, err
	}
	return api.UpdateRole200JSONResponse(r), nil
}

// DeleteRole implements api.StrictServerInterface.
func (o *operations) DeleteRole(ctx context.Context, request api.DeleteRoleRequestObject) (api.DeleteRoleResponseObject, error) {
	if err := o.h.cfg.IAM.DeleteRole(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeleteRole204Response{}, nil
}

// --- policies ---

func policyOf(p iam.Policy) (api.Policy, error) {
	doc, err := documentOf(p.Document)
	if err != nil {
		return api.Policy{}, err
	}
	return api.Policy{Name: p.Name, Document: doc, BuiltIn: p.BuiltIn, CreatedAt: p.CreatedAt}, nil
}

// ListPolicies implements api.StrictServerInterface.
func (o *operations) ListPolicies(ctx context.Context, _ api.ListPoliciesRequestObject) (api.ListPoliciesResponseObject, error) {
	policies, err := o.h.cfg.IAM.ListPolicies(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListPolicies200JSONResponse, len(policies))
	for i, p := range policies {
		if out[i], err = policyOf(p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (o *operations) putPolicy(ctx context.Context, name string, document api.PolicyDocument, create bool) (api.Policy, error) {
	if err := o.h.cfg.IAM.PutPolicy(ctx, who(ctx), name, policyBytes(document), create); err != nil {
		return api.Policy{}, err
	}
	p, err := o.h.cfg.IAM.GetPolicy(ctx, who(ctx), name)
	if err != nil {
		return api.Policy{}, err
	}
	return policyOf(p)
}

// CreatePolicy implements api.StrictServerInterface.
func (o *operations) CreatePolicy(ctx context.Context, request api.CreatePolicyRequestObject) (api.CreatePolicyResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	p, err := o.putPolicy(ctx, request.Body.Name, request.Body.Document, true)
	if err != nil {
		return nil, err
	}
	return api.CreatePolicy201JSONResponse(p), nil
}

// GetPolicy implements api.StrictServerInterface.
func (o *operations) GetPolicy(ctx context.Context, request api.GetPolicyRequestObject) (api.GetPolicyResponseObject, error) {
	p, err := o.h.cfg.IAM.GetPolicy(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	out, err := policyOf(p)
	if err != nil {
		return nil, err
	}
	return api.GetPolicy200JSONResponse(out), nil
}

// UpdatePolicy implements api.StrictServerInterface.
func (o *operations) UpdatePolicy(ctx context.Context, request api.UpdatePolicyRequestObject) (api.UpdatePolicyResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	p, err := o.putPolicy(ctx, request.Name, request.Body.Document, false)
	if err != nil {
		return nil, err
	}
	return api.UpdatePolicy200JSONResponse(p), nil
}

// DeletePolicy implements api.StrictServerInterface.
func (o *operations) DeletePolicy(ctx context.Context, request api.DeletePolicyRequestObject) (api.DeletePolicyResponseObject, error) {
	if err := o.h.cfg.IAM.DeletePolicy(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeletePolicy204Response{}, nil
}

// --- the policy builder: catalogue, validation, explanation (ADR-0032) ---
//
// What the language can say, whether a document would be taken and what the
// authorizer decides are the use cases' to say (PolicyToolsService,
// ExplainService): each asks the single authorizer and records what it
// must. These carry their answers to the contract, and the documents of
// requests to them as they were sent.

// policyTools is the use case of the catalogue and of validation, or the
// answer of a node that was not given it.
func (o *operations) policyTools() (*app.PolicyToolsService, error) {
	if o.h.cfg.PolicyTools == nil {
		return nil, notYet("policy tools")
	}
	return o.h.cfg.PolicyTools, nil
}

// explainer is the use case of "Who may do this?", or the answer of a node
// that was not given it.
func (o *operations) explainer() (*app.ExplainService, error) {
	if o.h.cfg.Explain == nil {
		return nil, notYet("explain")
	}
	return o.h.cfg.Explain, nil
}

// actionNames are actions as the contract carries them; never nil, so that
// a list the contract requires is an empty list and not null.
func actionNames(actions []iam.Action) []string {
	out := make([]string, len(actions))
	for i, a := range actions {
		out[i] = string(a)
	}
	return out
}

// listOf is a list the contract requires: empty, never null.
func listOf(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// catalogueOf maps the catalogue of the policy language to the contract.
func catalogueOf(c app.PolicyCatalogue) api.PolicyCatalogue {
	out := api.PolicyCatalogue{
		Version:       c.Version,
		Actions:       make([]api.CatalogueAction, len(c.Actions)),
		ConditionKeys: make([]api.CatalogueConditionKey, len(c.ConditionKeys)),
		Resources:     make([]api.CatalogueResource, len(c.Resources)),
		Limits: api.PolicyLimits{
			MaxBytes: c.Limits.MaxBytes, MaxStatements: c.Limits.MaxStatements, MaxValues: c.Limits.MaxValues, MaxDepth: c.Limits.MaxDepth,
		},
		BucketPolicyPrincipals: api.PolicyPrincipalForms{
			Anyone: listOf(c.BucketPolicyPrincipals.Anyone), UserArnPrefix: c.BucketPolicyPrincipals.UserARNPrefix,
		},
	}
	for i, a := range c.Actions {
		out.Actions[i] = api.CatalogueAction{
			Name: string(a.Name), Group: a.Group, Description: a.Description, Resources: listOf(a.Resources),
			Read: a.Read, ByNameOnly: a.ByNameOnly, InBucketPolicy: a.InBucketPolicy, Anonymous: a.Anonymous,
			InSubBucketPolicy: a.InSubBucketPolicy,
		}
	}
	for i, k := range c.ConditionKeys {
		out.ConditionKeys[i] = api.CatalogueConditionKey{
			Key: k.Key, Operators: listOf(k.Operators), ValueKind: api.CatalogueConditionKeyValueKind(k.ValueKind), WhenUnknown: k.WhenUnknown,
		}
	}
	for i, r := range c.Resources {
		out.Resources[i] = api.CatalogueResource{Kind: r.Kind, Template: r.Template, Description: r.Description}
	}
	return out
}

// faultsOf maps the located faults of a document to the contract. A fault
// outside any statement has no statement; the byte offset of a fault of
// JSON syntax has no field: such a fault cannot arrive through this API,
// whose bodies are JSON with the document in them.
func faultsOf(faults []iam.PolicyFault) []api.PolicyFault {
	out := make([]api.PolicyFault, len(faults))
	for i, f := range faults {
		out[i] = api.PolicyFault{Pointer: f.Pointer, Reason: f.Reason}
		if f.Statement != iam.NoStatement {
			statement := f.Statement
			out[i].Statement = &statement
		}
	}
	return out
}

// validationOf maps a validation to the contract. open_to_anyone is said of
// the statements of a bucket's or a sub-bucket's policy only (forBuckets).
func validationOf(v app.PolicyValidation, forBuckets bool) api.PolicyValidation {
	out := api.PolicyValidation{
		Valid: v.Valid, Faults: faultsOf(v.Faults), Truncated: v.Truncated,
		Statements: make([]api.StatementAnalysis, len(v.Statements)),
	}
	for i, s := range v.Statements {
		out.Statements[i] = api.StatementAnalysis{
			Index: s.Index, Sid: stringOrNil(s.Sid), Effect: api.StatementAnalysisEffect(s.Effect),
			Actions: actionNames(s.Actions), AnonymousActions: actionNames(s.AnonymousActions),
			NeverAnonymous: actionNames(s.NeverAnonymous), UnmatchedPatterns: listOf(s.UnmatchedPatterns),
		}
		if forBuckets {
			open := s.OpenToAnyone
			out.Statements[i].OpenToAnyone = &open
		}
	}
	return out
}

// citationsOf maps cited statements to the contract: a statement in a
// policy the caller may not read keeps its source and effect, and nothing
// more.
func citationsOf(citations []app.Citation) []api.CitedStatement {
	out := make([]api.CitedStatement, len(citations))
	for i, c := range citations {
		out[i] = api.CitedStatement{Source: api.DecisionSource(c.Source), Effect: api.CitedStatementEffect(c.Effect), Readable: c.Readable}
		if c.Readable {
			document, statement := c.Document, c.Statement
			out[i].Policy, out[i].DocumentIndex, out[i].StatementIndex, out[i].Sid = stringOrNil(c.Policy), &document, &statement, stringOrNil(c.Sid)
			out[i].SubBucket = stringOrNil(c.SubBucket)
		}
	}
	return out
}

// explanationOf maps an explanation to the contract. A subject that would
// not authenticate is given no decision.
func explanationOf(e app.AccessExplanation) api.AccessExplanation {
	out := api.AccessExplanation{
		Subject: api.ExplainedSubject{
			Kind: api.ExplainedSubjectKind(e.Subject.Kind), User: stringOrNil(e.Subject.User), AccessKeyId: stringOrNil(e.Subject.AccessKeyID),
		},
		Request:       api.ExplainedRequest{Action: string(e.Action), Resource: e.Resource, ListPrefix: stringOrNil(e.ListPrefix)},
		Authenticates: e.Authenticates,
		Assumed:       api.ExplanationAssumptions{Time: e.Assumed.Time, SecureTransport: e.Assumed.SecureTransport},
		NotConsidered: make([]api.AccessExplanationNotConsidered, len(e.NotConsidered)),
	}
	if e.Assumed.SourceIP.IsValid() {
		out.Assumed.SourceIp = stringOrNil(e.Assumed.SourceIP.String())
	}
	for i, n := range e.NotConsidered {
		out.NotConsidered[i] = api.AccessExplanationNotConsidered(n)
	}
	if !e.Authenticates {
		if e.NotAuthenticated != "" {
			why := api.AccessExplanationNotAuthenticated(e.NotAuthenticated)
			out.NotAuthenticated = &why
		}
		return out
	}
	allowed, source := e.Allowed, api.DecisionSource(e.Source)
	statements, unknown := citationsOf(e.Statements), citationsOf(e.UnknownAddress)
	out.Allowed, out.Source, out.Statements, out.UnknownAddress = &allowed, &source, &statements, &unknown
	if e.Rule != "" {
		rule := api.AccessExplanationRule(e.Rule)
		out.Rule = &rule
	}
	if e.KeyPolicy != nil {
		out.KeyPolicy = &api.KeyPolicyVerdict{Allowed: e.KeyPolicy.Allowed, Statements: citationsOf(e.KeyPolicy.Statements)}
	}
	return out
}

// GetPolicyCatalogue implements api.StrictServerInterface.
func (o *operations) GetPolicyCatalogue(ctx context.Context, _ api.GetPolicyCatalogueRequestObject) (api.GetPolicyCatalogueResponseObject, error) {
	tools, err := o.policyTools()
	if err != nil {
		return nil, err
	}
	catalogue, err := tools.Catalogue(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetPolicyCatalogue200JSONResponse(catalogueOf(catalogue)), nil
}

// given is an optional field of a request whose contract bounds it below by
// 1 character: "" when it is absent, and an error wrapping
// domain.ErrInvalidArgument when it is given empty - an empty name is no
// name, and is not taken for no name at all. Nothing of the request but the
// field's name is in the error.
func given(field string, value *string) (string, error) {
	if value == nil {
		return "", nil
	}
	if *value == "" {
		return "", fmt.Errorf("%w: %q is given and empty", domain.ErrInvalidArgument, field)
	}
	return *value, nil
}

// ValidatePolicy implements api.StrictServerInterface: a named policy, or
// with key_owner the inline policy of a new API key, judged as its put
// would judge it. A refused document is an answer, not an error.
func (o *operations) ValidatePolicy(ctx context.Context, request api.ValidatePolicyRequestObject) (api.ValidatePolicyResponseObject, error) {
	tools, err := o.policyTools()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	name, err := given("name", request.Body.Name)
	if err != nil {
		return nil, err
	}
	owner, err := given("key_owner", request.Body.KeyOwner)
	if err != nil {
		return nil, err
	}
	validation, err := tools.ValidateIdentity(ctx, who(ctx), app.IdentityPolicyValidation{
		Document: policyBytes(request.Body.Document), Name: name, KeyOwner: owner,
	})
	if err != nil {
		return nil, err
	}
	return api.ValidatePolicy200JSONResponse(validationOf(validation, false)), nil
}

// ValidateBucketPolicy implements api.StrictServerInterface.
func (o *operations) ValidateBucketPolicy(ctx context.Context, request api.ValidateBucketPolicyRequestObject) (api.ValidateBucketPolicyResponseObject, error) {
	tools, err := o.policyTools()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	validation, err := tools.ValidateBucket(ctx, who(ctx), request.Bucket, policyBytes(request.Body.Document))
	if err != nil {
		return nil, err
	}
	return api.ValidateBucketPolicy200JSONResponse(validationOf(validation, true)), nil
}

// ValidateSubBucketPolicy implements api.StrictServerInterface.
func (o *operations) ValidateSubBucketPolicy(ctx context.Context, request api.ValidateSubBucketPolicyRequestObject) (api.ValidateSubBucketPolicyResponseObject, error) {
	tools, err := o.policyTools()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	validation, err := tools.ValidateSubBucket(ctx, who(ctx), request.Bucket, request.Name, policyBytes(request.Body.Policy))
	if err != nil {
		return nil, err
	}
	return api.ValidateSubBucketPolicy200JSONResponse(validationOf(validation, true)), nil
}

// ExplainAccess implements api.StrictServerInterface. Its errors are the
// use case's, whose texts are fixed: a refusal is answered 403 with no
// detail, as every refusal is, and a record that could not be appended 503
// or 500 with none either (Handler.fail).
func (o *operations) ExplainAccess(ctx context.Context, request api.ExplainAccessRequestObject) (api.ExplainAccessResponseObject, error) {
	explain, err := o.explainer()
	if err != nil {
		return nil, err
	}
	q := request.Params
	in := app.ExplainRequest{
		Anonymous: optional(q.Anonymous), Action: iam.Action(q.Action), ListPrefix: optional(q.ListPrefix),
		SourceIP: optional(q.SourceIp), SecureTransport: q.SecureTransport,
	}
	// The fields the contract bounds below by 1 character: one given
	// empty is refused, not taken for one not given.
	for _, field := range []struct {
		name  string
		value *string
		into  *string
	}{
		{"user", q.User, &in.User},
		{"access_key_id", q.AccessKeyId, &in.AccessKeyID},
		{"bucket", q.Bucket, &in.Bucket},
		{"key", q.Key, &in.Key},
		{"admin_resource", q.AdminResource, &in.AdminResource},
	} {
		if *field.into, err = given(field.name, field.value); err != nil {
			return nil, err
		}
	}
	answer, err := explain.Explain(ctx, who(ctx), in)
	if err != nil {
		return nil, err
	}
	return api.ExplainAccess200JSONResponse(explanationOf(answer)), nil
}

// --- cluster ---

func stringOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// GetCluster implements api.StrictServerInterface.
func (o *operations) GetCluster(ctx context.Context, _ api.GetClusterRequestObject) (api.GetClusterResponseObject, error) {
	status, err := o.h.cfg.Cluster.Status(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := api.ClusterStatus{
		DeploymentId: status.DeploymentID, AnsweredBy: status.AnsweredBy, Server: o.server(), Leader: status.Leader,
		Nodes: make([]api.Node, len(status.Nodes)), ErasureSets: make([]api.ErasureSet, len(status.Sets)),
		NodeFailuresTolerated: status.NodeFailuresTolerated, DrivesOnline: status.DrivesOnline, DrivesTotal: status.DrivesTotal,
	}
	for i, n := range status.Nodes {
		roles := make([]string, len(n.Roles))
		for j, role := range n.Roles {
			roles[j] = string(role)
		}
		version := n.MetadataVersion
		out.Nodes[i] = api.Node{
			Id: n.ID, Roles: roles, Leader: n.ID == status.Leader, MetadataVersion: &version,
			Labels: api.NodeLabels{
				Region: stringOrNil(n.Labels.Region), Zone: stringOrNil(n.Labels.Zone),
				Rack: stringOrNil(n.Labels.Rack), Host: stringOrNil(n.Labels.Host),
			},
		}
	}
	for i, set := range status.Sets {
		drives := make([]api.Drive, len(set))
		for j, d := range set {
			state := api.Offline
			if d.Online {
				state = api.Online
			}
			drives[j] = api.Drive{Id: d.ID, NodeId: d.NodeID, State: state}
		}
		out.ErasureSets[i] = api.ErasureSet{Index: i, Drives: drives}
	}
	return api.GetCluster200JSONResponse(out), nil
}

// GetMaintenance implements api.StrictServerInterface.
func (o *operations) GetMaintenance(ctx context.Context, _ api.GetMaintenanceRequestObject) (api.GetMaintenanceResponseObject, error) {
	m, err := o.h.cfg.Cluster.Maintenance(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetMaintenance200JSONResponse{
		NodeId: m.NodeID, StartedAt: m.StartedAt,
		Scrub: api.ScrubStatus{
			Passes: m.ScrubPasses, LastPassAt: timeOrNil(m.LastScrubAt), Objects: int64(m.LastScrub.Objects),
			Damaged: int64(m.LastScrub.Damaged), ShardsRebuilt: int64(m.LastScrub.ShardsRebuilt),
			Unrecoverable: int64(m.LastScrub.Unrecoverable), Bytes: m.LastScrub.Bytes,
		},
		Heal: api.HealStatus{Objects: m.HealedObjects, ShardsRebuilt: m.HealedShards, Unrecoverable: m.UnrecoverableObject},
		Collection: api.CollectionStatus{
			Passes: m.GCPasses, LastPassAt: timeOrNil(m.LastGCAt), Shards: int64(m.LastGC.Shards), Removed: int64(m.LastGC.Removed),
		},
	}, nil
}

// --- settings ---

// bytesOf carries a number of bytes into the contract's signed integer.
func bytesOf(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

func filesystemOf(fs cluster.Filesystem) *api.SettingsFilesystem {
	if fs == (cluster.Filesystem{}) {
		return nil
	}
	return &api.SettingsFilesystem{Type: fs.Type, Device: fs.Device, MountPoint: fs.MountPoint}
}

// hostOf is where a directory is on its server, or nil when nothing is known
// of it - a node of an older release says nothing.
func hostOf(h cluster.HostLocation) *api.SettingsHostLocation {
	if !h.Known() {
		return nil
	}
	return &api.SettingsHostLocation{Source: h.Source, Server: stringOrNil(h.Server), Path: stringOrNil(h.Path), Device: stringOrNil(h.Device)}
}

// stringsOf returns list as an array of the contract, which is never null.
func stringsOf(list []string) []string {
	return append([]string{}, list...)
}

// nodeSettingsOf translates the answer of one node. A node that did not
// answer has its reason and nothing else; of what went wrong the use case
// has told this adapter nothing.
func nodeSettingsOf(answer cluster.NodeAnswer) api.NodeSettings {
	if !answer.Answered {
		reason := api.NodeSettingsReasonFailed
		switch answer.Reason {
		case cluster.ReasonUnreachable:
			reason = api.NodeSettingsReasonUnreachable
		case cluster.ReasonTimeout:
			reason = api.NodeSettingsReasonTimeout
		case cluster.ReasonUnsupported:
			reason = api.NodeSettingsReasonUnsupported
		case cluster.ReasonFailed, cluster.ReasonNone:
		}
		return api.NodeSettings{NodeId: answer.NodeID, Reason: &reason}
	}
	n := answer.Settings
	roles, labels := stringsOf(n.Roles), map[string]string{}
	for name, value := range n.Labels {
		labels[name] = value
	}
	settings := make([]api.Setting, len(n.Settings))
	for i, setting := range n.Settings {
		settings[i] = api.Setting{
			Name: setting.Name, Env: stringOrNil(setting.Env), Flag: stringOrNil(setting.Flag), Group: stringOrNil(setting.Group),
			Kind: string(setting.Kind), Scope: string(setting.Scope), Source: string(setting.Source),
			Set: setting.Set, Value: stringOrNil(setting.Value),
		}
	}
	drives := make([]api.DriveSettings, len(n.Drives))
	for i, drive := range n.Drives {
		drives[i] = api.DriveSettings{
			Id: drive.ID, Directory: drive.Directory, Label: stringOrNil(drive.Label), Filesystem: filesystemOf(drive.Filesystem),
			TotalBytes: bytesOf(drive.TotalBytes), FreeBytes: bytesOf(drive.FreeBytes), Online: drive.Online, Host: hostOf(drive.Host),
		}
		if set := drive.ErasureSet; set >= 0 {
			drives[i].ErasureSet = &set
		}
	}
	certificates := make([]api.SettingsCertificate, len(n.Certificates))
	for i, certificate := range n.Certificates {
		certificates[i] = api.SettingsCertificate{
			Use: certificate.Use, Subject: certificate.Subject, Issuer: certificate.Issuer,
			DnsNames: stringsOf(certificate.DNSNames), IpAddresses: stringsOf(certificate.IPAddresses),
			NotBefore: certificate.NotBefore, NotAfter: certificate.NotAfter,
		}
	}
	out := api.NodeSettings{
		NodeId: answer.NodeID, Answered: true, Roles: &roles, Labels: &labels,
		StartedAt: timeOrNil(n.StartedAt), KmsKeyId: stringOrNil(n.KMSKeyID),
		Settings: &settings, Drives: &drives, Certificates: &certificates,
	}
	if n.Build != (cluster.Build{}) {
		out.Server = &api.ServerVersion{Version: n.Build.Version, Build: n.Build.Build, Commit: stringOrNil(n.Build.Commit)}
	}
	if n.Metadata != (cluster.Volume{}) {
		out.Metadata = &api.SettingsVolume{
			Directory: n.Metadata.Directory, Filesystem: filesystemOf(n.Metadata.Filesystem), Host: hostOf(n.Metadata.Host),
			TotalBytes: bytesOf(n.Metadata.TotalBytes), FreeBytes: bytesOf(n.Metadata.FreeBytes),
		}
	}
	return out
}

// GetSettings implements api.StrictServerInterface. It translates what the
// use case gathered and decides nothing: who may read it, what is redacted
// and what a node that did not answer is said to be are the use case's.
func (o *operations) GetSettings(ctx context.Context, _ api.GetSettingsRequestObject) (api.GetSettingsResponseObject, error) {
	if o.h.cfg.Settings == nil {
		return nil, fmt.Errorf("settings: %w", errNotImplemented)
	}
	view, err := o.h.cfg.Settings.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := api.Settings{
		AnsweredBy: view.AnsweredBy,
		Cluster: api.SettingsCluster{
			DeploymentId: view.Cluster.DeploymentID, MetadataLevel: view.Cluster.MetadataLevel, Leader: stringOrNil(view.Cluster.Leader),
			Nodes: view.Cluster.Nodes, Voters: view.Cluster.Voters,
			ErasureSets: make([]api.SettingsErasureSet, len(view.Cluster.ErasureSets)),
		},
		Nodes: make([]api.NodeSettings, len(view.Nodes)), Mismatches: make([]api.SettingsMismatch, len(view.Mismatches)),
	}
	for i, set := range view.Cluster.ErasureSets {
		out.Cluster.ErasureSets[i] = api.SettingsErasureSet{
			Index: set.Index, Drives: set.Drives, Data: set.Data, Parity: set.Parity,
			ReadQuorum: set.ReadQuorum, WriteQuorum: set.WriteQuorum,
		}
	}
	for i, answer := range view.Nodes {
		out.Nodes[i] = nodeSettingsOf(answer)
	}
	for i, mismatch := range view.Mismatches {
		values := make([]api.SettingsMismatchValue, len(mismatch.Values))
		for j, value := range mismatch.Values {
			values[j] = api.SettingsMismatchValue{NodeId: value.NodeID, Value: value.Value}
		}
		out.Mismatches[i] = api.SettingsMismatch{Setting: mismatch.Setting, Values: values}
	}
	return api.GetSettings200JSONResponse(out), nil
}

// --- audit ---

const defaultAuditLimit = 100

// maxAuditLimit is the largest page of the audit trail a caller may ask
// for: one less than the store gives in full.
const maxAuditLimit = ports.MaxAuditPage - 1

// sequenceFrom carries the contract's signed integer into a sequence number
// of the trail; a number below 0 - refused before - is 0.
func sequenceFrom(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// sequenceOf carries a sequence number of the trail into the contract's
// signed integer.
func sequenceOf(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

// ListAudit implements api.StrictServerInterface.
func (o *operations) ListAudit(ctx context.Context, request api.ListAuditRequestObject) (api.ListAuditResponseObject, error) {
	after, limit := optional(request.Params.After), defaultAuditLimit
	if l := request.Params.Limit; l != nil {
		limit = *l
	}
	if after < 0 || limit < 1 || limit > maxAuditLimit {
		return nil, fmt.Errorf("%w: after must not be negative and limit must be 1 to %d", domain.ErrInvalidArgument, maxAuditLimit)
	}
	if o := request.Params.Order; o != nil && *o != api.Asc && *o != api.Desc {
		return nil, fmt.Errorf("%w: order must be asc or desc", domain.ErrInvalidArgument)
	}
	desc := request.Params.Order != nil && *request.Params.Order == api.Desc
	if request.Params.Before != nil && !desc {
		return nil, fmt.Errorf("%w: before is for order=desc only", domain.ErrInvalidArgument)
	}
	if desc && request.Params.After != nil {
		return nil, fmt.Errorf("%w: after is for order=asc only; with order=desc, give before", domain.ErrInvalidArgument)
	}
	page := api.AuditPage{}
	var records []audit.Record
	filter := audit.Filter{Resource: optional(request.Params.Resource)}
	if request.Params.Action != nil {
		filter.Actions = *request.Params.Action
	}
	if !filter.Empty() {
		// Read through the filter, at most audit.MaxScan records looked at
		// (PLAN BO.9). What the filter is, is the use case's to judge.
		from := uint64(after)
		if desc {
			before := optional(request.Params.Before)
			if request.Params.Before != nil && before < 1 {
				return nil, fmt.Errorf("%w: before must be 1 or more", domain.ErrInvalidArgument)
			}
			from = sequenceFrom(before)
		}
		found, err := o.h.cfg.IAM.AuditSearch(ctx, who(ctx), filter, desc, from, limit)
		if err != nil {
			return nil, err
		}
		records = found.Records
		var next *int64
		switch {
		case len(records) > limit:
			records = records[:limit]
			n := sequenceOf(records[limit-1].Sequence)
			next = &n
		case found.ScannedTo != 0:
			n := sequenceOf(found.ScannedTo)
			next, page.ScannedTo = &n, &n
		}
		if desc {
			newest := sequenceOf(found.Latest)
			page.LatestSequence, page.NextBefore = &newest, next
		} else {
			page.NextAfter = next
		}
		shown := api.AuditFilter{Resource: request.Params.Resource}
		if len(filter.Actions) > 0 {
			actions := slices.Clone(filter.Actions)
			shown.Action = &actions
		}
		page.Filter = &shown
	} else if desc {
		// Absent is "the newest"; given, it is a sequence, 1 or more, as the
		// contract says.
		before := optional(request.Params.Before)
		if request.Params.Before != nil && before < 1 {
			return nil, fmt.Errorf("%w: before must be 1 or more", domain.ErrInvalidArgument)
		}
		var latest uint64
		var err error
		records, latest, err = o.h.cfg.IAM.AuditNewest(ctx, who(ctx), sequenceFrom(before), limit)
		if err != nil {
			return nil, err
		}
		newest := sequenceOf(latest)
		page.LatestSequence = &newest
		// The oldest of the page is not the first record: older ones follow.
		if n := len(records); n > 0 && records[n-1].Sequence > 1 {
			next := sequenceOf(records[n-1].Sequence)
			page.NextBefore = &next
		}
	} else {
		// One more than asked for tells whether there is a next page: the
		// store gives a page of the largest limit and one more in full.
		var err error
		records, err = o.h.cfg.IAM.AuditLog(ctx, who(ctx), uint64(after), limit+1)
		if err != nil {
			return nil, err
		}
		if len(records) > limit {
			records = records[:limit]
			next := sequenceOf(records[limit-1].Sequence)
			page.NextAfter = &next
		}
	}
	page.Records = make([]api.AuditRecord, len(records))
	for i, r := range records {
		record := api.AuditRecord{
			Sequence: sequenceOf(r.Sequence), Time: r.Time, Actor: r.Actor, Action: r.Action, Resource: r.Resource,
			Outcome: string(r.Outcome), Hash: r.Hash, PreviousHash: r.PreviousHash,
			AccessKeyId: stringOrNil(r.AccessKeyID), SourceIp: stringOrNil(r.SourceIP), RequestId: stringOrNil(r.RequestID),
		}
		if len(r.Details) > 0 {
			details := r.Details
			record.Details = &details
		}
		page.Records[i] = record
	}
	return api.ListAudit200JSONResponse(page), nil
}

// --- quotas, targets, notifications, replication (PLAN 8.0.3) ---
//
// The operations below that answer notYet are in the contract and have no
// use case yet: the contract comes first, and each is written with the step
// of PLAN.md that names it (targets were, with PLAN 8.0.13, their status
// comes with 8.0.14; quotas were, with PLAN 8.3.3; the notification rules
// of buckets were, with PLAN 8.2.2). Until then a caller that has
// authenticated is told 501, as for any operation this node was not given
// the use case for - which says nothing of any bucket or target, so it is
// said before anybody is asked what the caller may do.

// notYet is the answer of an operation that is not written yet.
func notYet(operation string) error {
	return fmt.Errorf("%s: %w", operation, errNotImplemented)
}

// --- quotas and the recount of usage (ADR-0023, ADR-0024) ---
//
// Who may read, set or remove a quota, or have a bucket counted again, is
// the use cases' to decide (QuotaService, UsageCounter): each asks the
// single authorizer with an admin: action on the bucket. These carry the
// figures between the contract and the use cases.

// quotas is the use case of quotas, or the answer of a node that was not
// given it.
func (o *operations) quotas() (*app.QuotaService, error) {
	if o.h.cfg.Quotas == nil {
		return nil, notYet("quota")
	}
	return o.h.cfg.Quotas, nil
}

// bucketQuotaOf maps a quota to the contract: quota_bytes absent when the
// bucket has none.
func bucketQuotaOf(q app.BucketQuota) api.BucketQuota {
	return api.BucketQuota{QuotaBytes: positiveOrNil(q.QuotaBytes), UsedBytes: q.UsedBytes, Exact: q.Exact}
}

// positiveOrNil is n, or nil when it is not above nothing: a quota of 0 is
// none.
func positiveOrNil(n int64) *int64 {
	if n <= 0 {
		return nil
	}
	return &n
}

// GetBucketQuota implements api.StrictServerInterface.
func (o *operations) GetBucketQuota(ctx context.Context, request api.GetBucketQuotaRequestObject) (api.GetBucketQuotaResponseObject, error) {
	quotas, err := o.quotas()
	if err != nil {
		return nil, err
	}
	q, err := quotas.Get(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketQuota200JSONResponse(bucketQuotaOf(q)), nil
}

// PutBucketQuota implements api.StrictServerInterface. The bounds of a
// quota are the use case's to judge: a body that is no quota is the
// decoder's to refuse.
func (o *operations) PutBucketQuota(ctx context.Context, request api.PutBucketQuotaRequestObject) (api.PutBucketQuotaResponseObject, error) {
	quotas, err := o.quotas()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	q, err := quotas.Set(ctx, who(ctx), request.Bucket, request.Body.QuotaBytes)
	if err != nil {
		return nil, err
	}
	return api.PutBucketQuota200JSONResponse(bucketQuotaOf(q)), nil
}

// DeleteBucketQuota implements api.StrictServerInterface.
func (o *operations) DeleteBucketQuota(ctx context.Context, request api.DeleteBucketQuotaRequestObject) (api.DeleteBucketQuotaResponseObject, error) {
	quotas, err := o.quotas()
	if err != nil {
		return nil, err
	}
	if err := quotas.Delete(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucketQuota204Response{}, nil
}

// RecountBucketUsage implements api.StrictServerInterface. 202 says that
// the count was begun: its first entry is committed, and the rest follow
// on the node that leads the metadata group.
func (o *operations) RecountBucketUsage(ctx context.Context, request api.RecountBucketUsageRequestObject) (api.RecountBucketUsageResponseObject, error) {
	if o.h.cfg.Counter == nil {
		return nil, notYet("usage recount")
	}
	if err := o.h.cfg.Counter.Recount(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.RecountBucketUsage202Response{}, nil
}

// --- bucket policies and sub-buckets (ADR-0017) ---
//
// Who may read or change a bucket's policy, and which sub-buckets a caller
// is shown, are the use cases' to decide (BucketService, SubBucketService):
// each asks the single authorizer and records what it changes. These carry
// the documents between JSON objects of the contract and the bytes the use
// cases keep.

// policyBytes is the document of a request as the use cases take it: the
// bytes the client sent, as the generated decoder found them
// (api.PolicyDocument is a json.RawMessage). The parsers judge those - a
// key given twice, the size as sent - and not a decoded and re-encoded
// copy, which would keep one of two values. A document that is no policy is
// the parser's to refuse.
func policyBytes(document api.PolicyDocument) []byte {
	return []byte(document)
}

// policyDocumentOf is a stored document as the contract shows it, as it was
// set; nil when there is none. A stored policy was parsed before it was
// kept, so one that is not JSON is a fault of this node.
func policyDocumentOf(raw []byte) (*api.PolicyDocument, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if !json.Valid(raw) {
		return nil, errors.New("adminapi.policyDocumentOf: a stored policy is not JSON")
	}
	out := api.PolicyDocument(raw)
	return &out, nil
}

// subBuckets is the use case of sub-buckets, or the answer of a node that
// was not given it.
func (o *operations) subBuckets() (*app.SubBucketService, error) {
	if o.h.cfg.SubBuckets == nil {
		return nil, notYet("sub-buckets")
	}
	return o.h.cfg.SubBuckets, nil
}

// subBucketOf maps a sub-bucket, with its policy, to the contract.
func subBucketOf(sub bucket.SubBucket) (api.SubBucket, error) {
	policy, err := policyDocumentOf(sub.Policy)
	if err != nil {
		return api.SubBucket{}, err
	}
	return api.SubBucket{Name: lastSegment(sub.Name), Path: sub.Name, CreatedAt: sub.CreatedAt, Policy: policy}, nil
}

// GetBucketPolicy implements api.StrictServerInterface: the document S3's
// GetBucketPolicy answers too.
func (o *operations) GetBucketPolicy(ctx context.Context, request api.GetBucketPolicyRequestObject) (api.GetBucketPolicyResponseObject, error) {
	raw, err := o.h.cfg.Buckets.Policy(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	document, err := policyDocumentOf(raw)
	if err != nil {
		return nil, err
	}
	return api.GetBucketPolicy200JSONResponse{Document: document}, nil
}

// PutBucketPolicy implements api.StrictServerInterface. It answers the
// document that was set, without asking to read it: whoever may set a
// policy need not be allowed to read one.
func (o *operations) PutBucketPolicy(ctx context.Context, request api.PutBucketPolicyRequestObject) (api.PutBucketPolicyResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	raw := policyBytes(request.Body.Document)
	if err := o.h.cfg.Buckets.SetPolicy(ctx, who(ctx), request.Bucket, raw); err != nil {
		return nil, err
	}
	document, err := policyDocumentOf(raw)
	if err != nil {
		return nil, err
	}
	return api.PutBucketPolicy200JSONResponse{Document: document}, nil
}

// DeleteBucketPolicy implements api.StrictServerInterface.
func (o *operations) DeleteBucketPolicy(ctx context.Context, request api.DeleteBucketPolicyRequestObject) (api.DeleteBucketPolicyResponseObject, error) {
	if err := o.h.cfg.Buckets.SetPolicy(ctx, who(ctx), request.Bucket, nil); err != nil {
		return nil, err
	}
	return api.DeleteBucketPolicy204Response{}, nil
}

// ListSubBuckets implements api.StrictServerInterface. A listing names the
// sub-buckets and never shows a policy: SubBucketSummary has no field for
// one.
func (o *operations) ListSubBuckets(ctx context.Context, request api.ListSubBucketsRequestObject) (api.ListSubBucketsResponseObject, error) {
	subBuckets, err := o.subBuckets()
	if err != nil {
		return nil, err
	}
	subs, err := subBuckets.List(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	out := make(api.ListSubBuckets200JSONResponse, len(subs))
	for i, sub := range subs {
		out[i] = api.SubBucketSummary{Name: lastSegment(sub.Name), Path: sub.Name, CreatedAt: sub.CreatedAt}
	}
	return out, nil
}

// GetSubBucket implements api.StrictServerInterface.
func (o *operations) GetSubBucket(ctx context.Context, request api.GetSubBucketRequestObject) (api.GetSubBucketResponseObject, error) {
	subBuckets, err := o.subBuckets()
	if err != nil {
		return nil, err
	}
	sub, err := subBuckets.Get(ctx, who(ctx), request.Bucket, request.Name)
	if err != nil {
		return nil, err
	}
	out, err := subBucketOf(sub)
	if err != nil {
		return nil, err
	}
	return api.GetSubBucket200JSONResponse(out), nil
}

// PutSubBucket implements api.StrictServerInterface. Without a policy in
// the body the sub-bucket has none of its own.
func (o *operations) PutSubBucket(ctx context.Context, request api.PutSubBucketRequestObject) (api.PutSubBucketResponseObject, error) {
	subBuckets, err := o.subBuckets()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	var policy []byte
	if request.Body.Policy != nil {
		policy = policyBytes(*request.Body.Policy)
	}
	put := subBuckets.Put
	if m := request.Params.IfNoneMatch; m != nil {
		if *m != "*" {
			return nil, fmt.Errorf("%w: If-None-Match must be *", domain.ErrInvalidArgument)
		}
		// Create only: one that is there is refused, not replaced.
		put = subBuckets.Create
	}
	sub, err := put(ctx, who(ctx), request.Bucket, request.Name, policy)
	if err != nil {
		return nil, err
	}
	out, err := subBucketOf(sub)
	if err != nil {
		return nil, err
	}
	return api.PutSubBucket200JSONResponse(out), nil
}

// DeleteSubBucket implements api.StrictServerInterface.
func (o *operations) DeleteSubBucket(ctx context.Context, request api.DeleteSubBucketRequestObject) (api.DeleteSubBucketResponseObject, error) {
	subBuckets, err := o.subBuckets()
	if err != nil {
		return nil, err
	}
	if err := subBuckets.Delete(ctx, who(ctx), request.Bucket, request.Name); err != nil {
		return nil, err
	}
	return api.DeleteSubBucket204Response{}, nil
}

// RemoveSubBuckets implements api.StrictServerInterface (PLAN Goal AW).
func (o *operations) RemoveSubBuckets(ctx context.Context, request api.RemoveSubBucketsRequestObject) (api.RemoveSubBucketsResponseObject, error) {
	subBuckets, err := o.subBuckets()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: the request has no body", domain.ErrInvalidArgument)
	}
	var paths []string
	if request.Body.Paths != nil {
		paths = *request.Body.Paths
	}
	out, err := subBuckets.RemoveTrees(ctx, who(ctx), request.Bucket, paths, optional(request.Body.All))
	if err != nil {
		return nil, err
	}
	answer := api.RemoveSubBuckets200JSONResponse{
		Results: make([]api.SubBucketRemovalResult, 0, len(out.Results)),
		Removed: out.Removed, Kept: out.Kept, Truncated: out.Truncated,
	}
	for _, result := range out.Results {
		one := api.SubBucketRemovalResult{Path: result.Path, Outcome: string(result.Outcome), Removed: result.Removed}
		if result.Reason != "" {
			reason := string(result.Reason)
			one.Reason = &reason
		}
		answer.Results = append(answer.Results, one)
	}
	return answer, nil
}

// --- tags, tag rules and the catalogue of tags (ADR-0018) ---
//
// What may be tagged by whom, how the bucket's rules keep tags and which
// definitions a rule holds on to are the use cases' to decide
// (BucketService, ObjectService, TagDefinitionService): each asks the
// single authorizer and records what it changes. These carry tags between
// the lists of the contract and the use cases. A list is passed on as it
// was given, a key given twice included, for the domain to refuse
// (object.TagMap); tags are answered in key order (object.TagList).

// tagsIn are the tags of a request, in the order given.
func tagsIn(list []api.Tag) []object.Tag {
	out := make([]object.Tag, len(list))
	for i, tag := range list {
		out[i] = object.Tag{Key: tag.Key, Value: tag.Value}
	}
	return out
}

// tagsOut are tags as the contract answers them: in key order, and an
// empty list - never null - for none.
func tagsOut(tags map[string]string) []api.Tag {
	list := object.TagList(tags)
	out := make([]api.Tag, len(list))
	for i, tag := range list {
		out[i] = api.Tag{Key: tag.Key, Value: tag.Value}
	}
	return out
}

// GetBucketTags implements api.StrictServerInterface.
func (o *operations) GetBucketTags(ctx context.Context, request api.GetBucketTagsRequestObject) (api.GetBucketTagsResponseObject, error) {
	tags, err := o.h.cfg.Buckets.Tags(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketTags200JSONResponse{Tags: tagsOut(tags)}, nil
}

// PutBucketTags implements api.StrictServerInterface. It answers the tags as
// the use case kept them: in lower case where the bucket's rules say so.
func (o *operations) PutBucketTags(ctx context.Context, request api.PutBucketTagsRequestObject) (api.PutBucketTagsResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	kept, err := o.h.cfg.Buckets.SetTags(ctx, who(ctx), request.Bucket, tagsIn(request.Body.Tags))
	if err != nil {
		return nil, err
	}
	return api.PutBucketTags200JSONResponse{Tags: tagsOut(kept)}, nil
}

// DeleteBucketTags implements api.StrictServerInterface: setting no tags, as
// S3's DeleteBucketTagging is.
func (o *operations) DeleteBucketTags(ctx context.Context, request api.DeleteBucketTagsRequestObject) (api.DeleteBucketTagsResponseObject, error) {
	if _, err := o.h.cfg.Buckets.SetTags(ctx, who(ctx), request.Bucket, nil); err != nil {
		return nil, err
	}
	return api.DeleteBucketTags204Response{}, nil
}

// taggedVersion is the version a request about the tags of an object names:
// nil, the current version, without version_id.
func taggedVersion(id *api.TaggedVersion) (*object.VersionRef, error) {
	if id == nil {
		return nil, nil
	}
	ref, err := object.ParseVersionRef(*id)
	if err != nil {
		return nil, err
	}
	return &ref, nil
}

// objectTagsOf is the answer of an operation on the tags of a version.
func objectTagsOf(v object.Version) api.ObjectTags {
	return api.ObjectTags{Tags: tagsOut(v.Tags), VersionId: v.Ref().String()}
}

// GetObjectTags implements api.StrictServerInterface.
func (o *operations) GetObjectTags(ctx context.Context, request api.GetObjectTagsRequestObject) (api.GetObjectTagsResponseObject, error) {
	version, err := taggedVersion(request.Params.VersionId)
	if err != nil {
		return nil, err
	}
	v, err := o.h.cfg.Objects.Tags(ctx, who(ctx), app.LockInput{Bucket: request.Bucket, Key: request.Params.Key, Version: version})
	if err != nil {
		return nil, err
	}
	return api.GetObjectTags200JSONResponse(objectTagsOf(v)), nil
}

// PutObjectTags implements api.StrictServerInterface. An empty list is
// asked as deleteObjectTags is; that is the use case's to say.
func (o *operations) PutObjectTags(ctx context.Context, request api.PutObjectTagsRequestObject) (api.PutObjectTagsResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	version, err := taggedVersion(request.Params.VersionId)
	if err != nil {
		return nil, err
	}
	v, err := o.h.cfg.Objects.SetTags(ctx, who(ctx), app.LockInput{Bucket: request.Bucket, Key: request.Params.Key, Version: version},
		tagsIn(request.Body.Tags))
	if err != nil {
		return nil, err
	}
	return api.PutObjectTags200JSONResponse(objectTagsOf(v)), nil
}

// DeleteObjectTags implements api.StrictServerInterface.
func (o *operations) DeleteObjectTags(ctx context.Context, request api.DeleteObjectTagsRequestObject) (api.DeleteObjectTagsResponseObject, error) {
	version, err := taggedVersion(request.Params.VersionId)
	if err != nil {
		return nil, err
	}
	if _, err := o.h.cfg.Objects.SetTags(ctx, who(ctx), app.LockInput{Bucket: request.Bucket, Key: request.Params.Key, Version: version}, nil); err != nil {
		return nil, err
	}
	return api.DeleteObjectTags204Response{}, nil
}

// tagRulesIn are the rules of a request, the required tags in the order
// given; s3_original_filename left out is off, as the contract says.
func tagRulesIn(body api.TagRulesPut) bucket.TagRules {
	rules := bucket.TagRules{
		Lowercase: body.Lowercase, CatalogueOnly: body.CatalogueOnly, Required: make([]bucket.RequiredTag, len(body.Required)),
		S3OriginalFilename: optional(body.S3OriginalFilename),
	}
	for i, required := range body.Required {
		rules.Required[i] = bucket.RequiredTag{Key: required.Key, SubBucket: optional(required.SubBucket), Values: optional(required.Values)}
	}
	return rules
}

// tagRulesOut are rules as the contract answers them: every field, and
// required an empty list - never null - when there are none.
func tagRulesOut(rules bucket.TagRules) api.TagRules {
	out := api.TagRules{
		Lowercase: rules.Lowercase, CatalogueOnly: rules.CatalogueOnly, Required: make([]api.RequiredTag, len(rules.Required)),
		S3OriginalFilename: rules.S3OriginalFilename,
	}
	for i, required := range rules.Required {
		out.Required[i] = api.RequiredTag{Key: required.Key, SubBucket: stringOrNil(required.SubBucket)}
		if len(required.Values) > 0 {
			values := slices.Clone(required.Values)
			out.Required[i].Values = &values
		}
	}
	return out
}

// GetBucketTagRules implements api.StrictServerInterface.
func (o *operations) GetBucketTagRules(ctx context.Context, request api.GetBucketTagRulesRequestObject) (api.GetBucketTagRulesResponseObject, error) {
	rules, err := o.h.cfg.Buckets.TagRules(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketTagRules200JSONResponse(tagRulesOut(rules)), nil
}

// PutBucketTagRules implements api.StrictServerInterface. It answers the
// rules that were set, without asking to read them, as PutBucketPolicy
// answers its document.
func (o *operations) PutBucketTagRules(ctx context.Context, request api.PutBucketTagRulesRequestObject) (api.PutBucketTagRulesResponseObject, error) {
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	rules := tagRulesIn(*request.Body)
	if err := o.h.cfg.Buckets.SetTagRules(ctx, who(ctx), request.Bucket, rules); err != nil {
		return nil, err
	}
	return api.PutBucketTagRules200JSONResponse(tagRulesOut(rules)), nil
}

// DeleteBucketTagRules implements api.StrictServerInterface.
func (o *operations) DeleteBucketTagRules(ctx context.Context, request api.DeleteBucketTagRulesRequestObject) (api.DeleteBucketTagRulesResponseObject, error) {
	if err := o.h.cfg.Buckets.DeleteTagRules(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucketTagRules204Response{}, nil
}

// tagDefinitions is the use case of the catalogue of tags, or the answer of
// a node that was not given it.
func (o *operations) tagDefinitions() (*app.TagDefinitionService, error) {
	if o.h.cfg.TagDefinitions == nil {
		return nil, notYet("tag catalogue")
	}
	return o.h.cfg.TagDefinitions, nil
}

// tagDefinitionOf maps a definition to the contract: values an empty list,
// never null, when the tag may have any.
func tagDefinitionOf(d tagging.Definition) api.TagDefinition {
	return api.TagDefinition{Key: d.Key, Description: d.Description, Values: stringsOf(d.Values), CreatedAt: d.CreatedAt}
}

// ListTagDefinitions implements api.StrictServerInterface.
func (o *operations) ListTagDefinitions(ctx context.Context, _ api.ListTagDefinitionsRequestObject) (api.ListTagDefinitionsResponseObject, error) {
	definitions, err := o.tagDefinitions()
	if err != nil {
		return nil, err
	}
	list, err := definitions.List(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListTagDefinitions200JSONResponse, len(list))
	for i, d := range list {
		out[i] = tagDefinitionOf(d)
	}
	return out, nil
}

// CreateTagDefinition implements api.StrictServerInterface.
func (o *operations) CreateTagDefinition(ctx context.Context, request api.CreateTagDefinitionRequestObject) (api.CreateTagDefinitionResponseObject, error) {
	definitions, err := o.tagDefinitions()
	if err != nil {
		return nil, err
	}
	b := request.Body
	if b == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	d, err := definitions.Create(ctx, who(ctx), app.TagDefinitionInput{Key: b.Key, Description: optional(b.Description), Values: optional(b.Values)})
	if err != nil {
		return nil, err
	}
	return api.CreateTagDefinition201JSONResponse(tagDefinitionOf(d)), nil
}

// GetTagDefinition implements api.StrictServerInterface.
func (o *operations) GetTagDefinition(ctx context.Context, request api.GetTagDefinitionRequestObject) (api.GetTagDefinitionResponseObject, error) {
	definitions, err := o.tagDefinitions()
	if err != nil {
		return nil, err
	}
	d, err := definitions.Get(ctx, who(ctx), request.Key)
	if err != nil {
		return nil, err
	}
	return api.GetTagDefinition200JSONResponse(tagDefinitionOf(d)), nil
}

// PutTagDefinition implements api.StrictServerInterface.
func (o *operations) PutTagDefinition(ctx context.Context, request api.PutTagDefinitionRequestObject) (api.PutTagDefinitionResponseObject, error) {
	definitions, err := o.tagDefinitions()
	if err != nil {
		return nil, err
	}
	b := request.Body
	if b == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	d, err := definitions.Put(ctx, who(ctx), app.TagDefinitionInput{Key: request.Key, Description: b.Description, Values: b.Values})
	if err != nil {
		return nil, err
	}
	return api.PutTagDefinition200JSONResponse(tagDefinitionOf(d)), nil
}

// DeleteTagDefinition implements api.StrictServerInterface.
func (o *operations) DeleteTagDefinition(ctx context.Context, request api.DeleteTagDefinitionRequestObject) (api.DeleteTagDefinitionResponseObject, error) {
	definitions, err := o.tagDefinitions()
	if err != nil {
		return nil, err
	}
	if err := definitions.Delete(ctx, who(ctx), request.Key); err != nil {
		return nil, err
	}
	return api.DeleteTagDefinition204Response{}, nil
}

// --- targets ---

// targetOf maps a target, as the use case shows it, to the contract. There
// is nothing in a delivery.ShownTarget that is a credential or the path of
// an endpoint to leave out.
func targetOf(t delivery.ShownTarget) api.Target {
	out := api.Target{
		Name: t.Name, Kind: api.TargetKind(t.Kind), Endpoint: t.Origin, EndpointPathSet: t.PathSet,
		Region: stringOrNil(t.Region), Subject: stringOrNil(t.Subject), Buckets: stringsOf(t.Buckets), Audit: t.Audit,
		Auth:      api.TargetAuth{Mode: api.TargetAuthMode(t.Auth.Mode), Id: stringOrNil(t.Auth.ID)},
		SecretSet: t.SecretSet, SigningKeySet: t.SignKeySet, References: t.Refs, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
	if len(t.CAPEM) > 0 {
		ca := string(t.CAPEM)
		out.CaPem = &ca
	}
	return out
}

// targets is the use case of targets, or the answer of a node that was not
// given it.
func (o *operations) targets() (*app.TargetService, error) {
	if o.h.cfg.Targets == nil {
		return nil, notYet("targets")
	}
	return o.h.cfg.Targets, nil
}

// ListTargets implements api.StrictServerInterface.
func (o *operations) ListTargets(ctx context.Context, _ api.ListTargetsRequestObject) (api.ListTargetsResponseObject, error) {
	targets, err := o.targets()
	if err != nil {
		return nil, err
	}
	shown, err := targets.List(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListTargets200JSONResponse, len(shown))
	for i, t := range shown {
		out[i] = targetOf(t)
	}
	return out, nil
}

// GetTarget implements api.StrictServerInterface.
func (o *operations) GetTarget(ctx context.Context, request api.GetTargetRequestObject) (api.GetTargetResponseObject, error) {
	targets, err := o.targets()
	if err != nil {
		return nil, err
	}
	shown, err := targets.Get(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetTarget200JSONResponse(targetOf(shown)), nil
}

// PutTarget implements api.StrictServerInterface. What is kept of a target
// that a change does not name, how the endpoint is judged and what is
// sealed, are the use case's; this carries the fields.
func (o *operations) PutTarget(ctx context.Context, request api.PutTargetRequestObject) (api.PutTargetResponseObject, error) {
	targets, err := o.targets()
	if err != nil {
		return nil, err
	}
	b := request.Body
	if b == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	in := app.TargetInput{
		Name: request.Name, Kind: delivery.Kind(b.Kind), Endpoint: optional(b.Endpoint), Region: optional(b.Region),
		Subject: optional(b.Subject), Buckets: b.Buckets, Audit: optional(b.Audit), RotateSigningKey: optional(b.RotateSigningKey),
	}
	if b.CaPem != nil {
		in.CAPEM = []byte(*b.CaPem)
	}
	if b.Auth != nil {
		in.Auth = delivery.Auth{Mode: delivery.AuthMode(b.Auth.Mode), ID: optional(b.Auth.Id)}
		in.Secret = optional(b.Auth.Secret)
	}
	result, err := targets.Put(ctx, who(ctx), in)
	if err != nil {
		return nil, err
	}
	return api.PutTarget200JSONResponse{Target: targetOf(result.Target), SigningKey: stringOrNil(result.SigningKey)}, nil
}

// DeleteTarget implements api.StrictServerInterface.
func (o *operations) DeleteTarget(ctx context.Context, request api.DeleteTargetRequestObject) (api.DeleteTargetResponseObject, error) {
	targets, err := o.targets()
	if err != nil {
		return nil, err
	}
	if err := targets.Delete(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeleteTarget204Response{}, nil
}

// GetTargetStatus implements api.StrictServerInterface. Who may ask, and
// whom this node asks - the node that leads, which does the delivering - is
// the use case's; this maps what it says to the contract. The figures are
// counts and times, and the words are a state and a class: nothing of an
// endpoint or of the words of an error is in a status to leave out.
func (o *operations) GetTargetStatus(ctx context.Context, request api.GetTargetStatusRequestObject) (api.GetTargetStatusResponseObject, error) {
	targets, err := o.targets()
	if err != nil {
		return nil, err
	}
	status, err := targets.Status(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetTargetStatus200JSONResponse(targetStatusOf(status)), nil
}

// TestTarget implements api.StrictServerInterface. Who may test, whom this
// node asks - the node that leads - and what is audited are the use case's;
// this maps what came of the test to the contract. A test is never answered
// from a kept answer: Idempotency-Key is accepted and changes nothing
// (ADR-0056), which the replay of the handler leaves out for this
// operation.
func (o *operations) TestTarget(ctx context.Context, request api.TestTargetRequestObject) (api.TestTargetResponseObject, error) {
	targets, err := o.targets()
	if err != nil {
		return nil, err
	}
	result, err := targets.Test(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.TestTarget200JSONResponse{
		Result: api.TargetTestResultResult(result.Result), Class: stringOrNil(string(result.Class)), TestId: result.TestID,
		TookMs: result.Took.Milliseconds(),
	}, nil
}

// targetStatusOf maps the status of delivery to a target to the contract:
// a time that is none and a class that is none are left out.
func targetStatusOf(s ports.TargetStatus) api.TargetStatus {
	count := func(n uint64) int64 { return int64(min(n, math.MaxInt64)) }
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		utc := t.UTC()
		return &utc
	}
	return api.TargetStatus{
		Name: s.Name, State: s.State, Pending: count(s.Pending), OldestPendingAt: at(s.OldestPendingAt),
		LastSuccessAt: at(s.LastSuccessAt), LastErrorClass: stringOrNil(string(s.LastErrorClass)), Lost: count(s.Lost),
		Rejected: count(s.Rejected),
	}
}

// --- notification rules of buckets (ADR-0025) ---
//
// Who may read or change a bucket's rules, and which targets they may name,
// is the use case's to decide (NotificationService): it asks the single
// authorizer, judges every target named, and records each change. These
// carry the rules between the contract and the use case.

// notifications is the use case of notification rules, or the answer of a
// node that was not given it.
func (o *operations) notifications() (*app.NotificationService, error) {
	if o.h.cfg.Notifications == nil {
		return nil, notYet("notifications")
	}
	return o.h.cfg.Notifications, nil
}

// bucketNotificationsOf maps the rules of a bucket to the contract, in
// their order; no rules is an empty list. A prefix or a suffix that is
// none is left out.
func bucketNotificationsOf(config bucket.NotificationConfig) api.BucketNotifications {
	rules := make([]api.NotificationRule, len(config.Rules))
	for i, r := range config.Rules {
		events := make([]api.NotificationRuleEvents, len(r.On))
		for n, event := range r.On {
			events[n] = api.NotificationRuleEvents(event)
		}
		rules[i] = api.NotificationRule{
			Id: r.ID, As: api.NotificationRuleAs(r.As), Target: r.Target, Events: events,
			Prefix: stringOrNil(r.Prefix), Suffix: stringOrNil(r.Suffix),
		}
	}
	return api.BucketNotifications{Rules: rules}
}

// notificationRulesOf maps the rules of a request to the use case's. What
// the caller leaves out - the ID, whether it is a queue or a topic - the use
// case fills in; a kind of change or a kind of rule that is none is the use
// case's to refuse.
func notificationRulesOf(body api.BucketNotificationsPut) bucket.NotificationConfig {
	var config bucket.NotificationConfig
	for _, r := range body.Rules {
		on := make([]delivery.Event, len(r.Events))
		for n, event := range r.Events {
			on[n] = delivery.Event(event)
		}
		config.Rules = append(config.Rules, bucket.NotificationRule{
			ID: r.Id, As: string(optional(r.As)), Target: r.Target, On: on, Prefix: optional(r.Prefix), Suffix: optional(r.Suffix),
		})
	}
	return config
}

// GetBucketNotifications implements api.StrictServerInterface.
func (o *operations) GetBucketNotifications(ctx context.Context, request api.GetBucketNotificationsRequestObject) (api.GetBucketNotificationsResponseObject, error) {
	notifications, err := o.notifications()
	if err != nil {
		return nil, err
	}
	config, err := notifications.Get(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketNotifications200JSONResponse(bucketNotificationsOf(config)), nil
}

// PutBucketNotifications implements api.StrictServerInterface. No rules
// removes them.
func (o *operations) PutBucketNotifications(ctx context.Context, request api.PutBucketNotificationsRequestObject) (api.PutBucketNotificationsResponseObject, error) {
	notifications, err := o.notifications()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	kept, err := notifications.Set(ctx, who(ctx), request.Bucket, notificationRulesOf(*request.Body))
	if err != nil {
		return nil, err
	}
	return api.PutBucketNotifications200JSONResponse(bucketNotificationsOf(kept)), nil
}

// DeleteBucketNotifications implements api.StrictServerInterface.
func (o *operations) DeleteBucketNotifications(ctx context.Context, request api.DeleteBucketNotificationsRequestObject) (api.DeleteBucketNotificationsResponseObject, error) {
	notifications, err := o.notifications()
	if err != nil {
		return nil, err
	}
	if err := notifications.Delete(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucketNotifications204Response{}, nil
}

// --- replication configuration of buckets (ADR-0026) ---
//
// Who may read or change a bucket's replication configuration, and which
// target it may name, is the use case's to decide (ReplicationService): it
// asks the single authorizer, judges the bucket and the target, and records
// each change. These carry the configuration between the contract and the
// use case.

// replicationConfigs is the use case of replication configuration, or the
// answer of a node that was not given it.
func (o *operations) replicationConfigs() (*app.ReplicationService, error) {
	if o.h.cfg.Replication == nil {
		return nil, notYet("replication")
	}
	return o.h.cfg.Replication, nil
}

// bucketReplicationOf maps a configuration to the contract, its rules in
// their order; a prefix that is none is left out.
func bucketReplicationOf(config bucket.ReplicationConfig) api.BucketReplication {
	rules := make([]api.ReplicationRule, len(config.Rules))
	for i, r := range config.Rules {
		rules[i] = api.ReplicationRule{
			Id: r.ID, Enabled: r.Enabled, Priority: r.Priority, Prefix: stringOrNil(r.Prefix), DeleteMarkers: r.Markers,
		}
	}
	return api.BucketReplication{Target: config.Target, DestinationBucket: config.Bucket, Rules: rules}
}

// replicationConfigOf maps the configuration of a request to the use
// case's. Whether it can be kept is the use case's to say.
func replicationConfigOf(body api.BucketReplicationPut) bucket.ReplicationConfig {
	config := bucket.ReplicationConfig{Target: body.Target, Bucket: body.DestinationBucket}
	for _, r := range body.Rules {
		config.Rules = append(config.Rules, bucket.ReplicationRule{
			ID: r.Id, Enabled: r.Enabled, Priority: r.Priority, Prefix: optional(r.Prefix), Markers: r.DeleteMarkers,
		})
	}
	return config
}

// GetBucketReplication implements api.StrictServerInterface. A bucket
// without a configuration is answered 404, as the contract says.
func (o *operations) GetBucketReplication(ctx context.Context, request api.GetBucketReplicationRequestObject) (api.GetBucketReplicationResponseObject, error) {
	replication, err := o.replicationConfigs()
	if err != nil {
		return nil, err
	}
	config, err := replication.Configuration(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	if config.Empty() {
		return nil, fmt.Errorf("%w: bucket %s has no replication configuration", domain.ErrEntityNotFound, request.Bucket)
	}
	return api.GetBucketReplication200JSONResponse(bucketReplicationOf(config)), nil
}

// PutBucketReplication implements api.StrictServerInterface.
func (o *operations) PutBucketReplication(ctx context.Context, request api.PutBucketReplicationRequestObject) (api.PutBucketReplicationResponseObject, error) {
	replication, err := o.replicationConfigs()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	kept, err := replication.SetConfiguration(ctx, who(ctx), request.Bucket, replicationConfigOf(*request.Body))
	if err != nil {
		return nil, err
	}
	return api.PutBucketReplication200JSONResponse(bucketReplicationOf(kept)), nil
}

// DeleteBucketReplication implements api.StrictServerInterface.
func (o *operations) DeleteBucketReplication(ctx context.Context, request api.DeleteBucketReplicationRequestObject) (api.DeleteBucketReplicationResponseObject, error) {
	replication, err := o.replicationConfigs()
	if err != nil {
		return nil, err
	}
	if err := replication.DeleteConfiguration(ctx, who(ctx), request.Bucket); err != nil {
		return nil, err
	}
	return api.DeleteBucketReplication204Response{}, nil
}

// GetBucketReplicationStatus implements api.StrictServerInterface (PLAN
// 8.1.7): who may read it, and where each part is read, is the use case's
// (ReplicationService.Status, admin:GetReplicationStatus); this carries the
// answer to the contract.
func (o *operations) GetBucketReplicationStatus(ctx context.Context, request api.GetBucketReplicationStatusRequestObject) (api.GetBucketReplicationStatusResponseObject, error) {
	replication, err := o.replicationConfigs()
	if err != nil {
		return nil, err
	}
	status, err := replication.Status(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketReplicationStatus200JSONResponse(bucketReplicationStatusOf(status)), nil
}

// bucketReplicationStatusOf maps the status of a bucket's replication to the
// contract: a time and a class that are none, and a resync never asked for,
// are left out.
func bucketReplicationStatusOf(s app.ReplicationStatus) api.BucketReplicationStatus {
	out := api.BucketReplicationStatus{
		Target: s.Target, TargetState: s.TargetState, LastErrorClass: stringOrNil(string(s.LastErrorClass)),
		Pending: max(s.Pending, 0), Failed: max(s.Failed, 0), Lost: int64(min(s.Lost, math.MaxInt64)), ResyncNeeded: s.ResyncNeeded,
	}
	if !s.OldestPendingAt.IsZero() {
		at := s.OldestPendingAt.UTC()
		out.OldestPendingAt = &at
	}
	if s.Resync != nil {
		resync := replicationResyncOf(*s.Resync)
		out.Resync = &resync
	}
	return out
}

// ResyncBucketReplication implements api.StrictServerInterface (PLAN 8.1.6):
// who may start a resync, and of what, is the use case's to decide
// (ReplicationService.Resync, admin:ResyncReplication); this carries the
// record it stored to the contract. The walk itself is the leader's.
func (o *operations) ResyncBucketReplication(ctx context.Context, request api.ResyncBucketReplicationRequestObject) (api.ResyncBucketReplicationResponseObject, error) {
	replication, err := o.replicationConfigs()
	if err != nil {
		return nil, err
	}
	record, err := replication.Resync(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.ResyncBucketReplication202JSONResponse(replicationResyncOf(record)), nil
}

// replicationResyncOf maps the record of a resync to the contract.
func replicationResyncOf(r bucket.Resync) api.ReplicationResync {
	count := func(n uint64) int64 { return int64(min(n, math.MaxInt64)) }
	return api.ReplicationResync{State: string(r.State), Scanned: count(r.Scanned), Sent: count(r.Sent)}
}

// --- replica mode (ADR-0026) ---
//
// Who may read whether a bucket is a replica, make it one or promote it, is
// the use case's to decide (ReplicationService): it asks the single
// authorizer with an admin: action on the bucket. These carry the source
// between the contract and the use case.

// replication is the use case of replica mode, or the answer of a node that
// was not given it.
func (o *operations) replication() (*app.ReplicationService, error) {
	if o.h.cfg.Replication == nil {
		return nil, notYet("replica mode")
	}
	return o.h.cfg.Replication, nil
}

// replicaModeOf maps a mode to the contract: source absent when the bucket
// is no replica.
func replicaModeOf(m app.ReplicaMode) api.BucketReplicaMode {
	out := api.BucketReplicaMode{Replica: m.Replica()}
	if m.Replica() {
		out.Source = &m.Source
	}
	return out
}

// GetBucketReplicaMode implements api.StrictServerInterface.
func (o *operations) GetBucketReplicaMode(ctx context.Context, request api.GetBucketReplicaModeRequestObject) (api.GetBucketReplicaModeResponseObject, error) {
	replication, err := o.replication()
	if err != nil {
		return nil, err
	}
	mode, err := replication.ReplicaMode(ctx, who(ctx), request.Bucket)
	if err != nil {
		return nil, err
	}
	return api.GetBucketReplicaMode200JSONResponse(replicaModeOf(mode)), nil
}

// PutBucketReplicaMode implements api.StrictServerInterface. What a source
// may be is the use case's to judge: a body that is none is the decoder's
// to refuse.
func (o *operations) PutBucketReplicaMode(ctx context.Context, request api.PutBucketReplicaModeRequestObject) (api.PutBucketReplicaModeResponseObject, error) {
	replication, err := o.replication()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	mode, err := replication.SetReplicaMode(ctx, who(ctx), request.Bucket, request.Body.Source)
	if err != nil {
		return nil, err
	}
	return api.PutBucketReplicaMode200JSONResponse(replicaModeOf(mode)), nil
}

// --- updates and upgrades (ADR-0029) ---
//
// What may be asked, of whom, and what is installed is the use case's
// (app.UpdateService); these carry the caller, the session's token and the
// password typed again, and turn the answers into the contract's. The
// password is never kept, logged, or put in an answer.

// updatesOf returns the use case of updates, or why there is none.
func (o *operations) updatesOf() (*app.UpdateService, error) {
	if o.h.cfg.Updates == nil {
		return nil, fmt.Errorf("updates: %w", errNotImplemented)
	}
	return o.h.cfg.Updates, nil
}

// GetUpdates implements api.StrictServerInterface.
func (o *operations) GetUpdates(ctx context.Context, _ api.GetUpdatesRequestObject) (api.GetUpdatesResponseObject, error) {
	updates, err := o.updatesOf()
	if err != nil {
		return nil, err
	}
	view, err := updates.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetUpdates200JSONResponse(updatesViewOf(view)), nil
}

// CheckForUpdates implements api.StrictServerInterface. A check asked for
// too soon is a *app.CheckThrottledError, answered 429 with its
// Retry-After (Handler.fail).
func (o *operations) CheckForUpdates(ctx context.Context, _ api.CheckForUpdatesRequestObject) (api.CheckForUpdatesResponseObject, error) {
	updates, err := o.updatesOf()
	if err != nil {
		return nil, err
	}
	view, err := updates.Check(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.CheckForUpdates200JSONResponse(updatesViewOf(view)), nil
}

// StartUpgrade implements api.StrictServerInterface. The password is
// judged by the use case, for the session this request was made with; a
// request made with an API key has no session, and is refused there.
func (o *operations) StartUpgrade(ctx context.Context, request api.StartUpgradeRequestObject) (api.StartUpgradeResponseObject, error) {
	updates, err := o.updatesOf()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	info := infoOf(ctx)
	password := ""
	if request.Body.Password != nil {
		password = *request.Body.Password
	}
	progress, err := updates.Start(ctx, info.principal, info.token, password, request.Body.Version)
	if errors.Is(err, domain.ErrCredentialNotFound) && errors.Is(err, domain.ErrTooManyAttempts) {
		// This request ended the session, for too many wrong passwords:
		// 401, and the browser forgets its cookie, as at /session/unlock.
		info.sessionEnded = true
	}
	if err != nil {
		return nil, err
	}
	location := BasePath + "/upgrade"
	return api.StartUpgrade202JSONResponse{
		Body: upgradeProgressOf(progress), Headers: api.StartUpgrade202ResponseHeaders{Location: &location},
	}, nil
}

// GetUpgrade implements api.StrictServerInterface.
func (o *operations) GetUpgrade(ctx context.Context, _ api.GetUpgradeRequestObject) (api.GetUpgradeResponseObject, error) {
	updates, err := o.updatesOf()
	if err != nil {
		return nil, err
	}
	progress, err := updates.Progress(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetUpgrade200JSONResponse(upgradeProgressOf(progress)), nil
}

// updatesViewOf is what a node knows of releases, as the contract says it.
func updatesViewOf(view app.UpdatesView) api.UpdatesView {
	out := api.UpdatesView{
		Current: api.ServerVersion{
			Version: view.Current.String(), Build: view.Build, Commit: stringOrNil(view.Commit),
		},
		SourceConfigured: view.SourceConfigured, Channel: updateChannelOf(view.Channel), CheckedAt: timeOrNil(view.CheckedAt),
		Available: make([]api.AvailableRelease, len(view.Available)), Mode: upgradeModeOf(view.Mode),
		UpgradeAvailable: view.UpgradeAvailable, UnavailableReason: stringOrNil(view.UnavailableReason),
		Instructions: append([]string{}, view.Instructions...),
	}
	if view.LastError != "" {
		class := updateCheckErrorOf(view.LastError)
		out.LastError = &class
	}
	if !view.NextStep.IsZero() {
		next := view.NextStep.String()
		out.NextStep = &next
	}
	for i, r := range view.Available {
		available := api.AvailableRelease{
			Version: r.Version.String(), Prerelease: r.Prerelease, Allowed: r.Allowed,
			Published: timeOrNil(r.Published), NotesUrl: stringOrNil(r.NotesURL),
		}
		if r.Refusal != "" {
			refusal := upgradeRefusalOf(r.Refusal)
			available.Refusal = &refusal
		}
		out.Available[i] = available
	}
	return out
}

// upgradeProgressOf is where an upgrade stands, as the contract says it.
func upgradeProgressOf(progress release.Progress) api.UpgradeProgress {
	out := api.UpgradeProgress{
		State: upgradeStateOf(progress.State), StartedBy: stringOrNil(progress.StartedBy), StartedAt: timeOrNil(progress.StartedAt),
		Nodes: make([]api.UpgradeNode, len(progress.Nodes)),
	}
	if !progress.Target.IsZero() {
		target := progress.Target.String()
		out.Target = &target
	}
	for i, node := range progress.Nodes {
		out.Nodes[i] = api.UpgradeNode{
			Id: node.ID, Version: stringOrNil(node.Version), Build: stringOrNil(node.Build),
			State: upgradeNodeStateOf(node.State), Reason: stringOrNil(node.Reason),
		}
	}
	return out
}

// The values of the domain as the contract names them. Each is told by the
// contract's own constants, so that a value the contract does not have is
// a failure of the build of these tables, not of a client.

func updateChannelOf(channel release.Channel) api.UpdateChannel {
	if channel == release.ChannelPrerelease {
		return api.Prerelease
	}
	return api.Stable
}

func upgradeModeOf(mode release.Mode) api.UpgradeMode {
	switch mode {
	case release.ModeBinary:
		return api.Binary
	case release.ModeKubernetes:
		return api.Kubernetes
	default:
		return api.Off
	}
}

func updateCheckErrorOf(class string) api.UpdateCheckError {
	switch class {
	case app.CheckErrorRateLimited:
		return api.UpdateCheckErrorRateLimited
	case app.CheckErrorRefused:
		return api.UpdateCheckErrorRefused
	case app.CheckErrorInvalidAnswer:
		return api.UpdateCheckErrorInvalidAnswer
	case app.CheckErrorTimeout:
		return api.UpdateCheckErrorTimeout
	default:
		return api.UpdateCheckErrorUnreachable
	}
}

func upgradeRefusalOf(reason release.Reason) api.UpgradeRefusal {
	return map[release.Reason]api.UpgradeRefusal{
		release.ReasonEqual: api.Equal, release.ReasonOlder: api.Older, release.ReasonPrereleaseOnStable: api.PrereleaseOnStable,
		release.ReasonMajor: api.Major, release.ReasonSkippedMinor: api.SkippedMinor, release.ReasonNotNewestPatch: api.NotNewestPatch,
		release.ReasonUnknownRelease: api.UnknownRelease,
	}[reason]
}

func upgradeStateOf(state release.State) api.UpgradeState {
	return map[release.State]api.UpgradeState{
		release.StateIdle: api.UpgradeStateIdle, release.StateVerifying: api.UpgradeStateVerifying,
		release.StateRunning: api.UpgradeStateRunning, release.StateRestartRequired: api.UpgradeStateRestartRequired,
		release.StateFailed: api.UpgradeStateFailed, release.StateDone: api.UpgradeStateDone,
	}[state]
}

func upgradeNodeStateOf(state release.NodeState) api.UpgradeNodeState {
	return map[release.NodeState]api.UpgradeNodeState{
		release.NodePending: api.UpgradeNodeStatePending, release.NodeUpgrading: api.UpgradeNodeStateUpgrading,
		release.NodeDone: api.UpgradeNodeStateDone, release.NodeFailed: api.UpgradeNodeStateFailed,
		release.NodeRestored: api.UpgradeNodeStateRestored,
	}[state]
}

// --- email and resetting passwords (PLAN Goal W, ADR-0036) ---

func mailSettingsOf(shown app.ShownMailSettings) api.MailSettings {
	s := shown.Settings
	return api.MailSettings{
		Host: s.Host, Port: s.Port, Tls: api.MailTLS(s.TLS), Username: stringOrNil(s.Username), From: s.From,
		ConsoleUrl: s.ConsoleURL, CaPem: stringOrNil(s.CAPEM), PasswordSet: shown.PasswordSet, UpdatedAt: shown.UpdatedAt,
	}
}

// GetMailSettings implements api.StrictServerInterface.
func (o *operations) GetMailSettings(ctx context.Context, _ api.GetMailSettingsRequestObject) (api.GetMailSettingsResponseObject, error) {
	if o.h.cfg.MailSettings == nil {
		return nil, notYet("mail settings")
	}
	shown, err := o.h.cfg.MailSettings.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetMailSettings200JSONResponse(mailSettingsOf(shown)), nil
}

// PutMailSettings implements api.StrictServerInterface.
func (o *operations) PutMailSettings(ctx context.Context, request api.PutMailSettingsRequestObject) (api.PutMailSettingsResponseObject, error) {
	if o.h.cfg.MailSettings == nil {
		return nil, notYet("mail settings")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	b := request.Body
	shown, err := o.h.cfg.MailSettings.Put(ctx, who(ctx), app.MailSettingsInput{
		Settings: mail.Settings{
			Host: b.Host, Port: b.Port, TLS: mail.TLSMode(b.Tls), Username: optional(b.Username), From: b.From,
			ConsoleURL: b.ConsoleUrl, CAPEM: optional(b.CaPem),
		},
		Password: b.Password,
	})
	if err != nil {
		return nil, err
	}
	return api.PutMailSettings200JSONResponse(mailSettingsOf(shown)), nil
}

// DeleteMailSettings implements api.StrictServerInterface.
func (o *operations) DeleteMailSettings(ctx context.Context, _ api.DeleteMailSettingsRequestObject) (api.DeleteMailSettingsResponseObject, error) {
	if o.h.cfg.MailSettings == nil {
		return nil, notYet("mail settings")
	}
	if err := o.h.cfg.MailSettings.Delete(ctx, who(ctx)); err != nil {
		return nil, err
	}
	return api.DeleteMailSettings204Response{}, nil
}

// SendTestMail implements api.StrictServerInterface.
func (o *operations) SendTestMail(ctx context.Context, request api.SendTestMailRequestObject) (api.SendTestMailResponseObject, error) {
	if o.h.cfg.MailSettings == nil {
		return nil, notYet("mail settings")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	if err := o.h.cfg.MailSettings.SendTest(ctx, who(ctx), request.Body.To); err != nil {
		return nil, err
	}
	return api.SendTestMail204Response{}, nil
}

// GetPasswordReset implements api.StrictServerInterface.
func (o *operations) GetPasswordReset(ctx context.Context, _ api.GetPasswordResetRequestObject) (api.GetPasswordResetResponseObject, error) {
	enabled := o.h.cfg.PasswordResets != nil && o.h.cfg.PasswordResets.Enabled(ctx)
	return api.GetPasswordReset200JSONResponse{Enabled: enabled}, nil
}

// RequestPasswordReset implements api.StrictServerInterface.
func (o *operations) RequestPasswordReset(ctx context.Context, request api.RequestPasswordResetRequestObject) (api.RequestPasswordResetResponseObject, error) {
	if o.h.cfg.PasswordResets == nil {
		return nil, notYet("password reset")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	if err := o.h.cfg.PasswordResets.Request(ctx, request.Body.Login, infoOf(ctx).session); err != nil {
		return nil, err
	}
	return api.RequestPasswordReset202Response{}, nil
}

// ConfirmPasswordReset implements api.StrictServerInterface.
func (o *operations) ConfirmPasswordReset(ctx context.Context, request api.ConfirmPasswordResetRequestObject) (api.ConfirmPasswordResetResponseObject, error) {
	if o.h.cfg.PasswordResets == nil {
		return nil, notYet("password reset")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	if err := o.h.cfg.PasswordResets.Confirm(ctx, request.Body.Token, optional(request.Body.Password), infoOf(ctx).session); err != nil {
		return nil, err
	}
	return api.ConfirmPasswordReset204Response{}, nil
}

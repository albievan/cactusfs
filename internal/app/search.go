package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/search"
	"github.com/albievan/cactusfs/internal/ports"
)

// Bounds of one call of SearchService.Search. A search walks the index of
// every bucket it looks into, and a walk holds the metadata store's read
// lock, which a change waiting to be applied waits for (see MaxUsageScan):
// so a call looks at a bounded number of keys, in chunks between which the
// lock is let go, for a bounded time, and says where it stopped.
const (
	// DefaultSearchLimit is how many results a call returns when it is not
	// told.
	DefaultSearchLimit = 100
	// MaxSearchLimit is the most results a call returns.
	MaxSearchLimit = 500
	// MaxSearchExamined is the most keys a call looks at.
	MaxSearchExamined = 50_000
	// MaxSearchBuckets is the most buckets a call looks at or into.
	MaxSearchBuckets = 200
	// MaxSearchTime is how long a call goes on beginning new work.
	MaxSearchTime = 2 * time.Second
	// MaxSearchContinuation is the longest continuation token, in bytes:
	// room for the longest key there is.
	MaxSearchContinuation = 4096
	// MaxSearchPrefix is the longest prefix a search is narrowed to, in
	// bytes: that of the longest key there is.
	MaxSearchPrefix = object.MaxKeyLength

	// searchChunk is the most keys one walk of the index visits: about
	// twenty milliseconds of the read lock at four microseconds a key.
	searchChunk = 5_000
	// searchesAtOnce is how many searches a node runs at a time. Each is
	// one principal's, and holds the read lock of the metadata store for a
	// chunk at a time: eight of them are still a small share of a node, and
	// two principals who search without pause do not shut out everybody
	// else, as they did when there were two places.
	searchesAtOnce = 8
	// searchTokenVersion is the version of the continuation token: 2 since
	// a search finds sub-buckets (PLAN BB.2), whose walk it says where it
	// stopped in. A token of version 1, which an older node gave out, is
	// still read (decodeSearchToken).
	searchTokenVersion = 2
)

// The kinds of search result.
const (
	// SearchResultBucket is a bucket whose name answers to the query.
	SearchResultBucket = "bucket"
	// SearchResultObject is an object whose key answers to the query.
	SearchResultObject = "object"
	// SearchResultSubBucket is a sub-bucket whose bucket and path, joined
	// by a slash, answer to the query.
	SearchResultSubBucket = "sub_bucket"
)

// SearchInput is what a search is asked.
type SearchInput struct {
	// Query is what was typed: a scope ("bucket:" or "obj:") or none, then
	// text, a wildcard or "rx:" and a regular expression (package search).
	Query string
	// Bucket, when not empty, is the only bucket looked into: its objects
	// are searched. Neither its name nor its sub-buckets are results.
	Bucket string
	// Prefix, only with Bucket, narrows the search to the keys that begin
	// with it - a folder - and the query is matched against the key below
	// it: the name the folder shows.
	Prefix string
	// Continuation is the NextContinuation of the call this one goes on
	// from, with the same Query, Bucket and Prefix.
	Continuation string
	// Limit is the most results wanted: 1 to MaxSearchLimit, or zero for
	// DefaultSearchLimit.
	Limit int
}

// SearchResult is a bucket, a sub-bucket or an object that answers to a
// query.
type SearchResult struct {
	// Kind is SearchResultBucket, SearchResultSubBucket or
	// SearchResultObject.
	Kind string
	// Bucket is the bucket, or the bucket of the sub-bucket or the object.
	Bucket string
	// Path is the sub-bucket's whole path, "a/b" for b inside a; a bucket
	// and an object have none.
	Path string
	// Key, Size, ModifiedAt and ETag are the object's; a bucket and a
	// sub-bucket have none.
	Key        string
	Size       int64
	ModifiedAt time.Time
	ETag       string
}

// SearchOutput is one page of a search.
type SearchOutput struct {
	// Results are in the order they were found: buckets by name, each
	// followed by its sub-buckets by path - a sub-bucket before those
	// inside it - and then by its objects by key.
	Results []SearchResult
	// MatchKind says how the query was read.
	MatchKind search.Kind
	// Examined is how many keys this call looked at.
	Examined int
	// Complete is false when a bound stopped the call before it had
	// looked at everything; NextContinuation then goes on from there.
	Complete         bool
	NextContinuation string
}

// SearchServiceConfig lists what a SearchService depends on.
type SearchServiceConfig struct {
	Buckets ports.BucketStore
	Index   ports.ObjectIndex
	// Policies gives the policies of all buckets from this node's state, a
	// page at a time, for the authorizer to decide every bucket from.
	Policies ports.BucketPolicies
	// SubBuckets, when given, lists the sub-buckets of a bucket from this
	// node's state, with their policies: a bucket the caller may not list
	// is then searched in the sub-buckets they may (ADR-0017), and the
	// sub-buckets themselves are found by their paths (PLAN BB.2). Without
	// it such a bucket is left out whole, and no sub-bucket is found.
	SubBuckets ports.SubBucketLister
	Authz      ports.Authorizer
	Clock      ports.Clock
	Logger     *slog.Logger
}

// searchBounds are the bounds of a call; a test makes them small.
type searchBounds struct {
	examined int
	buckets  int
	chunk    int
	time     time.Duration
}

// SearchService finds buckets, sub-buckets and objects by name, for the
// search field of the console.
//
// A search is a read, like a listing, and shows nothing a listing would not:
// the name of a bucket only to who may list the buckets, the keys of a
// bucket only to who may list that bucket - each bucket decided by the
// authorizer, the bucket's own policy included - and, of a bucket the caller
// may not list, the keys of each of its sub-buckets they may list, as a
// listing with the sub-bucket's prefix would show them. A sub-bucket, of
// any level, is shown to who a page of the sub-buckets of its level would
// show it to (SubBucketService.ListPage): who may list the sub-buckets of
// the bucket or the keys of the level, or else who may list the
// sub-bucket's keys. Nothing is written to the audit trail for a search,
// nor for the buckets and sub-buckets it leaves out.
//
// A scope of the query ("bucket:", "obj:") leaves out the other kinds: a
// search for objects looks at no bucket name nor sub-bucket, and one for
// buckets and sub-buckets reads no key.
//
// What a call costs before it looks at a key does not depend on what the
// caller may see nor on the continuation it brings: one consistent listing
// of the buckets, one walk of their policies in this node's state - page by
// page, each policy hashed, and parsed only when the authorizer does not
// remember it from a search before - and one decision of the authorizer for
// every bucket there is. The root identity, bound by no bucket policy, causes
// no walk.
type SearchService struct {
	buckets    ports.BucketStore
	index      ports.ObjectIndex
	policies   ports.BucketPolicies
	subBuckets ports.SubBucketLister
	authz      ports.Authorizer
	clock      ports.Clock
	logger     *slog.Logger
	bounds     searchBounds

	// running holds who is searching on this node right now.
	mu      sync.Mutex
	running map[string]struct{}
}

// NewSearchService returns a SearchService.
func NewSearchService(cfg SearchServiceConfig) (*SearchService, error) {
	if cfg.Buckets == nil || cfg.Index == nil || cfg.Policies == nil || cfg.Authz == nil || cfg.Clock == nil || cfg.Logger == nil {
		return nil, fmt.Errorf("search.New: %w: a dependency is missing", domain.ErrInvalidArgument)
	}
	return &SearchService{
		buckets: cfg.Buckets, index: cfg.Index, policies: cfg.Policies, subBuckets: cfg.SubBuckets,
		authz: cfg.Authz, clock: cfg.Clock, logger: cfg.Logger,
		bounds:  searchBounds{examined: MaxSearchExamined, buckets: MaxSearchBuckets, chunk: searchChunk, time: MaxSearchTime},
		running: map[string]struct{}{},
	}, nil
}

// searchToken is where a search stopped. It travels as base64url of its
// JSON.
type searchToken struct {
	// V is searchTokenVersion.
	V int `json:"v"`
	// Q is the SHA-256 of the query the token belongs to, in hex.
	Q string `json:"q"`
	// B is the bucket to go on with.
	B string `json:"b"`
	// K is the last key of B that was looked at; empty before the first.
	K []byte `json:"k"`
	// N says that the name of B itself has been looked at already.
	N bool `json:"n"`
	// S is the path of the last sub-bucket of B that was looked at, in the
	// order of the walk (a sub-bucket before those inside it); empty
	// before the first. Version 2.
	S string `json:"s,omitempty"`
	// D says that the sub-buckets of B have all been looked at, and its
	// keys are next. Version 2; a token of version 1 is read as having it
	// when K is not empty.
	D bool `json:"d,omitempty"`
}

// queryHash names a query in a token.
func queryHash(query string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(query)))
	return hex.EncodeToString(sum[:])
}

// encodeSearchStop makes the continuation of a search that stopped where
// stop says. A stop that version 1 says as well - not inside the walk of
// the sub-buckets of a bucket - is given out as version 1, which a node of
// an older release reads too; only a stop among the sub-buckets needs
// version 2.
func encodeSearchStop(query string, stop searchStop) (string, error) {
	at := searchToken{
		V: searchTokenVersion, Q: queryHash(query), B: stop.bucket, K: []byte(stop.key), N: stop.named,
		S: stop.sub, D: stop.subsDone,
	}
	if stop.sub == "" && stop.subsDone == (stop.key != "") {
		at.V, at.D = 1, false
	}
	raw, err := json.Marshal(at)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeSearchToken reads a continuation. The token is validated, not
// signed, and it need not be: it says where to go on and grants nothing.
// Every call decides again, bucket by bucket, what the caller may see, and
// only then looks at where the token points - among the buckets that are the
// caller's to see. So a token somebody made up can only skip ahead in what
// that caller would have been shown anyway: a bucket they may not list
// yields nothing whatever the token says of it, and the call does the same
// work before its first key whatever the token says.
func decodeSearchToken(token, query, bucketName string) (searchToken, error) {
	refuse := func(why string) (searchToken, error) {
		return searchToken{}, fmt.Errorf("%w: continuation: %s", domain.ErrInvalidArgument, why)
	}
	if len(token) > MaxSearchContinuation {
		return refuse("it is too long")
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return refuse("it is not one this API gave out")
	}
	var at searchToken
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&at); err != nil || decoder.More() {
		return refuse("it is not one this API gave out")
	}
	switch at.V {
	case 1:
		// An older node walked no sub-buckets: past the name, a token of
		// its walk is before them, and inside the keys after them.
		if at.S != "" || at.D {
			return refuse("it is not one this API gave out")
		}
		at.D = len(at.K) > 0
	case searchTokenVersion:
		if (at.S != "" && (at.D || bucket.ValidateDeepSubBucketPath(at.S) != nil)) || (len(at.K) > 0 && !at.D) || ((at.S != "" || at.D) && !at.N) {
			// The walk of a bucket goes name, sub-buckets, keys: a token
			// this API gave out is at one of them.
			return refuse("it is not one this API gave out")
		}
	default:
		return refuse("it is of a version this node does not know")
	}
	switch {
	case at.Q != queryHash(query):
		return refuse("it belongs to another search")
	case bucket.ValidateName(at.B) != nil || len(at.K) > object.MaxKeyLength:
		// A token this API gave out names a bucket, and a bucket has a
		// valid name.
		return refuse("it is not one this API gave out")
	case bucketName != "" && at.B != bucketName:
		return refuse("it belongs to a search of another bucket")
	}
	return at, nil
}

// admit lets a search begin, or says that there are too many: one at a time
// for a principal, and searchesAtOnce for the node. The returned function
// ends it.
func (s *SearchService) admit(actor string) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.running[actor]; busy {
		return nil, fmt.Errorf("%w: a search of yours is still running", domain.ErrTooManyRequests)
	}
	if len(s.running) >= searchesAtOnce {
		return nil, fmt.Errorf("%w: this node is searching for others", domain.ErrTooManyRequests)
	}
	s.running[actor] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, actor)
	}, nil
}

// Search returns one page of what answers to a query among the buckets and
// objects the principal may list.
//
// The error wraps domain.ErrInvalidArgument for a query, a limit or a
// continuation that is none; domain.ErrTooManyRequests when the principal is
// searching already or the node is busy searching; domain.ErrAccessDenied
// - the one refusal of a search that is audited - when the principal may
// list neither the buckets nor any bucket, or not the bucket it named; and
// domain.ErrUnavailable together with domain.ErrTooManyBuckets when there
// are so many buckets that deciding which of them the principal may see took
// all the time a call has. Such a call can be repeated with some hope while
// the authorizer does not yet remember the policies - after a restart, each
// call parses more of them and the next gets further; when it remembers them
// all and the time is still not enough, the deployment is past what a search
// by anybody but the root identity can do.
func (s *SearchService) Search(ctx context.Context, principal iam.Principal, in SearchInput) (SearchOutput, error) {
	limit := in.Limit
	switch {
	case limit == 0:
		limit = DefaultSearchLimit
	case limit < 0 || limit > MaxSearchLimit:
		return SearchOutput{}, fmt.Errorf("search.Search: %w: limit must be 1 to %d", domain.ErrInvalidArgument, MaxSearchLimit)
	}
	switch {
	case in.Prefix != "" && in.Bucket == "":
		return SearchOutput{}, fmt.Errorf("search.Search: %w: a prefix is searched in a bucket", domain.ErrInvalidArgument)
	case len(in.Prefix) > MaxSearchPrefix || !utf8.ValidString(in.Prefix):
		return SearchOutput{}, fmt.Errorf("search.Search: %w: a prefix is text of at most %d bytes", domain.ErrInvalidArgument, MaxSearchPrefix)
	}
	query, err := search.Parse(in.Query)
	if err != nil {
		return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
	}
	// A continuation belongs to its query, and to its prefix: one of
	// another folder is refused as one of another search.
	bound := boundQuery(in.Query, in.Prefix)
	var at searchToken
	if in.Continuation != "" {
		if at, err = decodeSearchToken(in.Continuation, bound, in.Bucket); err != nil {
			return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
		}
	}
	done, err := s.admit(actorOf(principal))
	if err != nil {
		return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
	}
	defer done()

	// One reading of a bucket's policy serves the whole call.
	ctx = WithRequestScope(ctx)
	w := &searchWalk{
		s: s, principal: principal, query: query, limit: limit, started: s.clock.Now(),
		may: map[string]searchScope{}, out: SearchOutput{MatchKind: query.Kind(), Results: []SearchResult{}},
	}
	var names []string
	if in.Bucket != "" {
		// A bucket the caller names is searched in what they may list of
		// it: all of it, or the sub-buckets they may list. Who may list
		// neither is asked for, not filtered: the gate is the one a
		// listing of the bucket passes, and a refusal is audited. It comes
		// before the look at the bucket, so that who may not list it does
		// not learn whether it is there - a bucket that is not there has
		// no sub-buckets either.
		var into searchScope
		into, err = w.mayList(ctx, in.Bucket)
		switch {
		case errors.Is(err, errSubBucketsOutOfTime):
			// Nothing of the bucket was found the caller's to see in the
			// time of the call: that is nothing seen, and refused below
			// through the gate - fail-closed, audited - unless a listing
			// allows it after all. Failing would tell that the bucket is
			// there.
			into = searchScope{}
		case err != nil:
			return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
		}
		if in.Prefix != "" {
			if into, err = w.mayListUnder(ctx, in.Bucket, in.Prefix, into); err != nil {
				return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
			}
			w.prefix = in.Prefix
		} else if !into.some() {
			if err = s.authz.Authorize(ctx, listRequest(principal, in.Bucket)); err != nil {
				return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
			}
			into = searchScope{whole: true}
		}
		if _, err = s.buckets.GetBucket(ctx, in.Bucket); err != nil {
			return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
		}
		names, w.may[in.Bucket], w.objectsOnly = []string{in.Bucket}, into, true
	} else if names, err = w.visible(ctx); err != nil {
		return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
	}

	// Only now is the token looked at, and only among the buckets that are
	// the caller's to see: nothing done so far depended on it.
	stopped, err := w.walk(ctx, names[sort.SearchStrings(names, at.B):], at)
	if err != nil {
		return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
	}
	if stopped == nil {
		w.out.Complete = true
	} else if w.out.NextContinuation, err = encodeSearchStop(bound, *stopped); err != nil {
		return SearchOutput{}, fmt.Errorf("search.Search: %w", err)
	}
	// What was searched for is not said: a query can be as telling as a
	// key.
	s.logger.DebugContext(ctx, "search",
		slog.String("kind", string(w.out.MatchKind)), slog.Int("examined", w.out.Examined), slog.Int("results", len(w.out.Results)),
		slog.Int("buckets", w.visited), slog.Int("sub_buckets", w.subExamined), slog.Bool("complete", w.out.Complete),
		slog.Duration("took", s.clock.Now().Sub(w.started)))
	return w.out, nil
}

// listRequest is the question a listing of a bucket asks the authorizer
// (ObjectService.List); a search asks the same, so that it sees into exactly
// the buckets a listing would.
func listRequest(principal iam.Principal, bucketName string) iam.Request {
	return iam.Request{Principal: principal, Action: iam.ActionListBucket, Resource: iam.Resource{Bucket: bucketName}}
}

// searchWalk is one call of Search on its way through the buckets.
type searchWalk struct {
	s         *SearchService
	principal iam.Principal
	query     search.Query
	limit     int
	started   time.Time
	out       SearchOutput

	// listAll says that the caller may list the buckets, and so see their
	// names; objectsOnly that one bucket was named and its name is no
	// result.
	listAll     bool
	objectsOnly bool
	// prefix is the folder searched in, cut from each key before it is
	// matched.
	prefix string
	// may remembers what of each bucket the caller may list.
	may map[string]searchScope
	// visited counts the buckets looked at or into, chunks the walks of
	// the index and the pages of sub-buckets read, subExamined the
	// sub-buckets looked at: they count towards the bound of keys.
	visited     int
	chunks      int
	subExamined int
}

// searchScope is what of a bucket a caller may see into: all of it, the keys
// of some of its sub-buckets, or nothing.
type searchScope struct {
	whole bool
	// prefixes are those of the sub-buckets the caller may list, in
	// order, when they may not list the bucket.
	prefixes []string
}

// some reports whether the caller may see into the bucket at all.
func (s searchScope) some() bool { return s.whole || len(s.prefixes) > 0 }

// under narrows a scope to the keys that begin with prefix: of the whole
// bucket, that prefix; of sub-buckets, those inside it, or the prefix
// itself where it lies inside one. Nothing of it may be what is left.
func (s searchScope) under(prefix string) searchScope {
	if s.whole {
		return searchScope{prefixes: []string{prefix}}
	}
	var narrowed []string
	for _, p := range s.prefixes {
		switch {
		case strings.HasPrefix(p, prefix):
			narrowed = append(narrowed, p)
		case strings.HasPrefix(prefix, p):
			// The prefixes of sub-buckets do not overlap: this is the one.
			return searchScope{prefixes: []string{prefix}}
		}
	}
	return searchScope{prefixes: narrowed}
}

// boundQuery is what a continuation is bound to: the query, and the prefix
// searched in when there is one - each whole, the query trimmed as it is
// read.
func boundQuery(query, prefix string) string {
	if prefix == "" {
		return query
	}
	both, err := json.Marshal([2]string{strings.TrimSpace(query), prefix})
	if err != nil {
		// Two strings always marshal.
		return query
	}
	return string(both)
}

// searchStop is where a walk stopped: at a bucket, having looked at its name
// (named), at its sub-buckets up to and including sub or all of them
// (subsDone), and at its keys up to and including key.
type searchStop struct {
	bucket   string
	key      string
	named    bool
	sub      string
	subsDone bool
}

// visibility is the decision of which buckets are a caller's to see, made
// the way the list of buckets makes it (bucketVisibility).
func (s *SearchService) visibility() bucketVisibility {
	return bucketVisibility{
		buckets: s.buckets, policies: s.policies, subBuckets: s.subBuckets, authz: s.authz,
		clock: s.clock, logger: s.logger, limit: s.bounds.time, what: "search", scopes: true,
	}
}

// visible returns, in name order, the buckets that are the caller's to see,
// and remembers what of each they may list (bucketVisibility.visible). It
// refuses, through the gate, who may see none. Every bucket there is gets
// decided, whatever the caller brought: what this costs says nothing of
// which buckets are theirs, and nothing of where a continuation points.
func (w *searchWalk) visible(ctx context.Context) ([]string, error) {
	seen, err := w.s.visibility().visible(ctx, w.principal)
	if err != nil {
		return nil, err
	}
	w.may, w.listAll = seen.may, seen.listAll
	return seen.names(), nil
}

// mayList reports what of a bucket the caller may list: all of it, or the
// sub-buckets they may list, or nothing (bucketVisibility.mayList). It
// filters and does not gate.
func (w *searchWalk) mayList(ctx context.Context, bucketName string) (searchScope, error) {
	return w.s.visibility().mayList(ctx, w.principal, w.may, bucketName, w.started)
}

// mayListUnder decides what of a folder of a bucket the caller may search:
// what a listing of that prefix may list (ObjectService.List asks with the
// prefix, so that a sub-bucket's policy decides, and its Deny wins). Where
// it may not, only the sub-buckets under the prefix the caller may list are
// searched, and who may list none of them is refused through the gate, as
// the listing is, and audited.
func (w *searchWalk) mayListUnder(ctx context.Context, bucketName, prefix string, into searchScope) (searchScope, error) {
	req := listRequest(w.principal, bucketName)
	req.ListPrefix = prefix
	allowed, err := w.s.authz.Allowed(ctx, req)
	if err != nil {
		return searchScope{}, err
	}
	switch {
	case allowed:
		return searchScope{prefixes: []string{prefix}}, nil
	case into.whole:
		// The bucket may be listed, the folder not: a sub-bucket's policy
		// denies it.
		into = searchScope{}
	default:
		into = into.under(prefix)
	}
	if !into.some() {
		if err := w.s.authz.Authorize(ctx, req); err != nil {
			return searchScope{}, err
		}
		// Allowed after all - the store changed between the two questions.
		return searchScope{prefixes: []string{prefix}}, nil
	}
	return into, nil
}

// full reports whether the call has as many results as it was asked for.
func (w *searchWalk) full() bool { return len(w.out.Results) >= w.limit }

// late reports whether the call has gone on for as long as a call may.
func (w *searchWalk) late() bool { return w.s.clock.Now().Sub(w.started) >= w.s.bounds.time }

// walk goes through buckets that are the caller's to see, in name order,
// beginning where the token says. It returns where it stopped, or nil when
// it reached the end.
//
// It is given no other bucket, so a stop - and the token, which anybody can
// read - never names one the caller may not see, and neither the number of
// pages nor what a page says it examined tells of the others. A bound never
// stops the call before it has done something, so that every call gets
// further than the one before.
func (w *searchWalk) walk(ctx context.Context, names []string, token searchToken) (*searchStop, error) {
	for _, name := range names {
		at := searchStop{bucket: name}
		if name == token.B {
			at = searchStop{bucket: name, key: string(token.K), named: token.N, sub: token.S, subsDone: token.D}
		}
		if w.full() || w.visited >= w.s.bounds.buckets || (w.visited > 0 && w.late()) {
			return &at, nil
		}
		w.visited++
		if w.query.Buckets() && w.listAll && !w.objectsOnly && !at.named && w.query.Match(name) {
			w.out.Results = append(w.out.Results, SearchResult{Kind: SearchResultBucket, Bucket: name})
		}
		if !at.subsDone && w.query.Buckets() && !w.objectsOnly {
			last, finished, err := w.subBucketsOf(ctx, name, at.sub)
			if err != nil {
				return nil, err
			}
			if !finished {
				return &searchStop{bucket: name, named: true, sub: last}, nil
			}
		}
		into := w.may[name]
		if !w.query.Objects() || !into.some() {
			continue
		}
		last, finished, err := w.into(ctx, name, at.key, into)
		if err != nil {
			return nil, err
		}
		if !finished {
			return &searchStop{bucket: name, key: last, named: true, subsDone: true}, nil
		}
	}
	return nil, nil
}

// subLevel is one level of the walk of the sub-buckets of a bucket: those
// directly inside parent ("" for the first level), after the path after.
type subLevel struct {
	parent string
	after  string
	// left is what is still to be looked at of the page read last, read
	// the whole page, which the authorizer is told again when the walk
	// comes back to this level from a deeper one; next is what the store
	// said follows it, begun that a page was read at all.
	left  []bucket.SubBucket
	read  []bucket.SubBucket
	next  string
	begun bool
	// decided says that what the caller is shown of the level was
	// decided, as sight.
	decided bool
	sight   levelSight
}

// resumeLevels are the levels of a walk of sub-buckets that goes on after
// the sub-bucket whose path is after, in the order of the walk: those
// inside it first, then those after it beside it, then those after each
// sub-bucket it is in.
func resumeLevels(after string) []subLevel {
	if after == "" {
		return []subLevel{{}}
	}
	var levels []subLevel
	parent := ""
	for _, path := range bucket.SubBucketChain(after + "/") {
		levels = append(levels, subLevel{parent: parent, after: path})
		parent = path
	}
	if bucket.ValidateSubBucketParentPath(after) == nil {
		levels = append(levels, subLevel{parent: after})
	}
	return levels
}

// subBucketsOf looks at the sub-buckets of a bucket, of every level, after
// the path after in the order of the walk - a sub-bucket, then those inside
// it, then the next beside it - a page of one level at a time. A sub-bucket
// whose bucket and path, joined by a slash, answer to the query is a result
// when the caller is shown it (mayShowSubBucket), and the walk goes into a
// sub-bucket only when the caller is shown it - as the pages of sub-buckets
// lead from one level to the next, and as a count (PrefixCountService)
// counts them: nothing inside a sub-bucket the caller is not shown is
// found. A walk that goes on from a token goes back into the sub-buckets
// it names only if they are still shown. It returns the path of the last
// one it looked at and whether it came to the end of them.
//
// The pages are read from the lister the search was given, this node's
// state, and the authorizer is told each page as it was read (and again
// when the walk comes back to its level), never as all there is.
func (w *searchWalk) subBucketsOf(ctx context.Context, bucketName, after string) (last string, finished bool, err error) {
	if w.s.subBuckets == nil {
		return after, true, nil
	}
	last = after
	levels := resumeLevels(after)
	// The levels inside sub-buckets are only those of sub-buckets shown:
	// a token names a place, and grants nothing.
	for i := 1; i < len(levels); i++ {
		shown, err := w.mayShowSubBucket(ctx, bucketName, &levels[i-1], bucket.SubBucket{Name: levels[i].parent})
		if err != nil {
			return last, false, err
		}
		if !shown {
			levels = levels[:i]
			break
		}
	}
	primed := "\x00"
	for len(levels) > 0 {
		if w.full() || (w.chunks > 0 && w.late()) {
			return last, false, nil
		}
		top := &levels[len(levels)-1]
		if len(top.left) == 0 {
			if top.begun && top.next == "" {
				levels = levels[:len(levels)-1]
				continue
			}
			room := min(ports.MaxSubBucketPage, w.s.bounds.chunk, w.s.bounds.examined-w.out.Examined-w.subExamined)
			if room <= 0 {
				return last, false, nil
			}
			subs, more, err := w.s.subBuckets.ListSubBucketsPage(ctx, bucketName, top.parent, top.after, "", room)
			w.chunks++
			switch {
			case errors.Is(err, domain.ErrBucketNotFound):
				// Deleted since the buckets were listed.
				return last, true, nil
			case top.parent != "" && (errors.Is(err, domain.ErrSubBucketNotFound) || errors.Is(err, domain.ErrInvalidArgument) || errors.Is(err, domain.ErrUnavailable)):
				// Removed since its level was read, too deep to hold any
				// at the metadata level of the deployment, or not one
				// that nests: none inside it.
				levels = levels[:len(levels)-1]
				continue
			case errors.Is(err, domain.ErrIntegrity):
				// What is stored of them is damaged: the search goes on
				// without them, as bucketVisibility does.
				w.s.logger.ErrorContext(ctx, "the sub-buckets of a bucket cannot be read; a search leaves them out",
					slog.String("bucket", bucketName), slog.Any("error", err))
				return last, true, nil
			case err != nil:
				return last, false, err
			}
			top.left, top.read, top.next, top.begun = subs, subs, more, true
			primeSubBuckets(ctx, bucketName, top.parent, subs, false)
			primed = top.parent
			continue
		}
		sub := top.left[0]
		top.left, top.after = top.left[1:], sub.Name
		w.subExamined++
		last = sub.Name
		if primed != top.parent {
			primeSubBuckets(ctx, bucketName, top.parent, top.read, false)
			primed = top.parent
		}
		matched := w.query.Match(bucketName + "/" + sub.Name)
		nests := bucket.ValidateSubBucketParentPath(sub.Name) == nil
		if !matched && !nests {
			continue
		}
		shown, err := w.mayShowSubBucket(ctx, bucketName, top, sub)
		if err != nil {
			return last, false, err
		}
		if !shown {
			// Neither it nor what is inside it is found.
			continue
		}
		if matched {
			w.out.Results = append(w.out.Results, SearchResult{Kind: SearchResultSubBucket, Bucket: bucketName, Path: sub.Name})
		}
		if nests {
			levels = append(levels, subLevel{parent: sub.Name})
		}
	}
	return last, true, nil
}

// mayShowSubBucket reports whether the caller is shown a sub-bucket of a
// level, as a page of the sub-buckets of that level would show it
// (SubBucketService.listPage): every one to who may list the sub-buckets
// of the bucket or the keys of the level - decided by the authorizer, so
// that a Deny of s3:ListSubBuckets holds; none to who may list the keys of
// the level and is denied its sub-buckets, whom the page refuses; and
// otherwise each to who may list its keys, as a listing with its prefix
// decides (the policies of the bucket and of the chain of sub-buckets it is
// in, a Deny in any of them winning). It filters and does not gate: what is
// left out leaves no record. A damaged policy shows nothing it decides.
func (w *searchWalk) mayShowSubBucket(ctx context.Context, bucketName string, level *subLevel, sub bucket.SubBucket) (bool, error) {
	if !level.decided {
		sight, err := decideLevelSight(ctx, w.s.authz, w.principal, bucketName, level.parent)
		if err != nil {
			return false, err
		}
		level.decided, level.sight = true, sight
	}
	return level.sight.shows(ctx, w.s.authz, w.principal, bucketName, sub)
}

// searchKey is what a walk of the index keeps of a version.
type searchKey struct {
	key        string
	size       int64
	modifiedAt time.Time
	etag       string
	marker     bool
}

// into looks at the keys of a bucket the caller may see into, after the
// given one: all of them, or those of each sub-bucket they may list, one
// range of keys after the other. It returns the last key it looked at and
// whether it reached the end of what it may look at.
func (w *searchWalk) into(ctx context.Context, bucketName, after string, into searchScope) (last string, finished bool, err error) {
	if into.whole {
		return w.objects(ctx, bucketName, after, "")
	}
	last = after
	for _, prefix := range into.prefixes {
		if end, more := object.PrefixEnd(prefix); more && last >= end {
			// Looked at already.
			continue
		}
		if last, finished, err = w.objects(ctx, bucketName, last, prefix); err != nil || !finished {
			return last, false, err
		}
	}
	return last, true, nil
}

// objects looks at the keys of a bucket that begin with prefix after the
// given one, a chunk at a time. It returns the last key it looked at and
// whether it reached the end of those keys.
func (w *searchWalk) objects(ctx context.Context, bucketName, after, prefix string) (last string, finished bool, err error) {
	last = after
	var chunk []searchKey
	visit := func(room int, more *bool) func(object.Version) ports.ScanControl {
		return func(v object.Version) ports.ScanControl {
			if !strings.HasPrefix(v.Key, prefix) {
				// Keys are ordered: past the prefix nothing can match.
				return ports.ScanControl{Stop: true}
			}
			if len(chunk) == room {
				*more = true
				return ports.ScanControl{Stop: true}
			}
			chunk = append(chunk, searchKey{key: v.Key, size: v.Size, modifiedAt: v.ModifiedAt, etag: v.ETag, marker: v.DeleteMarker})
			return ports.ScanControl{}
		}
	}
	for {
		room := min(w.s.bounds.chunk, w.s.bounds.examined-w.out.Examined-w.subExamined)
		if w.full() || room <= 0 || (w.chunks > 0 && w.late()) {
			return last, false, nil
		}
		start := ""
		if last != "" {
			// The first key after the last one looked at.
			start = last + "\x00"
		}
		if start < prefix {
			start = prefix
		}
		// Each walk is a consistent read of its own, and the store's lock
		// is let go between two of them. The walk only copies what it
		// needs: the matching, which can take longer than the reading, is
		// done after the lock is let go.
		chunk = chunk[:0]
		more := false
		err = w.s.index.ScanObjects(ctx, bucketName, start, visit(room, &more))
		if errors.Is(err, domain.ErrBucketNotFound) {
			// Deleted since the buckets were listed.
			return last, true, nil
		}
		if err != nil {
			return last, false, err
		}
		w.chunks++
		for i, k := range chunk {
			w.out.Examined++
			last = k.key
			// A delete marker says that the object is gone: no result.
			if k.marker || !w.query.Match(strings.TrimPrefix(k.key, w.prefix)) {
				continue
			}
			w.out.Results = append(w.out.Results, SearchResult{
				Kind: SearchResultObject, Bucket: bucketName, Key: k.key, Size: k.size, ModifiedAt: k.modifiedAt, ETag: k.etag,
			})
			if w.full() {
				// The keys of the chunk after this one were not looked
				// at; the next call begins with them.
				return last, !more && i == len(chunk)-1, nil
			}
		}
		if !more {
			return last, true, nil
		}
	}
}

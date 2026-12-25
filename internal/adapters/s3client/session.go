package s3client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// SessionConfig is what a Session needs: one endpoint, region and access
// key, a way to open the secret, and the egress client.
type SessionConfig struct {
	// Endpoint is the https origin of the S3 API, such as
	// https://s3.example:9000; requests are path-style below it.
	Endpoint string
	// Region is the region requests are signed for.
	Region string
	// AccessKeyID is the public half of the credential.
	AccessKeyID string
	// OpenSecret opens the secret for one signature - sealed through the
	// KMS where it is kept - and is called for every request. What it
	// returns is cleared as soon as the signing key of the day is derived.
	OpenSecret func(ctx context.Context) ([]byte, error)
	// Client is the egress client of ADR-0023, made with the CA of the
	// endpoint and the setting egress-allow; it must follow no redirect.
	// It is the only way the session reaches the network, and its
	// MaxResponseBody bounds a body read through Open.
	Client *egress.Client
	// Clock tells the time a request is signed at; nil is the system's.
	Clock ports.Clock
	// UserAgent is sent unsigned with every request; empty is "cactusfs".
	UserAgent string
}

// Session is the request layer of package s3client on its own, for an
// endpoint that is not a replication target: a backup destination
// (ADR-0058 item 7). It signs every request with SigV4 in the
// Authorization header, every header among the signed ones, the payload
// signed by its SHA-256 or as signed chunks - never UNSIGNED-PAYLOAD - and
// sends it through the egress client. It is safe for concurrent use.
//
// Its errors are *delivery.Error with their class (delivery.ClassOf), whose
// text is the operation and the class and nothing else: no endpoint, path,
// bucket, key or secret. Every printed form of a Session is its endpoint's
// host.
type Session struct {
	s *session
}

// Request is one request of a Session. Bucket and Key are the path, never
// in an error.
type Request struct {
	// Op names the request in errors.
	Op string
	// Method is the HTTP method.
	Method string
	// Bucket is the bucket the request is of; Key the object, empty for a
	// request of the bucket.
	Bucket, Key string
	// Query is the query string, its names and values unencoded, in the
	// order they are sent.
	Query [][2]string
	// Header holds headers to send; every one of them is signed.
	Header http.Header
	// Body is the payload of a small request - a document, or an object
	// small enough to hold - signed by its SHA-256.
	Body []byte
	// Stream, when not nil, is the payload of an object: exactly Size
	// bytes of it are sent as signed chunks.
	Stream io.Reader
	// Size is the length of Stream.
	Size int64
}

// Response is an answer of the endpoint to a request of Do.
type Response struct {
	// Status is its HTTP status.
	Status int
	// Header holds its headers.
	Header http.Header
	// Body is what was read of the body of a 2xx, to the bound Do was
	// given; nil otherwise.
	Body []byte
	// Code is the S3 error code of a refusal, "" when it has none.
	Code string
}

// NewSession returns the session of cfg. The error wraps
// domain.ErrInvalidArgument and repeats nothing of the configuration. It
// connects to nothing.
func NewSession(cfg SessionConfig) (*Session, error) {
	origin, err := url.Parse(cfg.Endpoint)
	switch {
	case err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil ||
		(origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "":
		return nil, fmt.Errorf("s3client.NewSession: %w: the endpoint is an https origin", domain.ErrInvalidArgument)
	case cfg.Region == "" || !headerValue(cfg.Region):
		return nil, fmt.Errorf("s3client.NewSession: %w: no region", domain.ErrInvalidArgument)
	case cfg.AccessKeyID == "" || !headerValue(cfg.AccessKeyID):
		return nil, fmt.Errorf("s3client.NewSession: %w: no access key ID", domain.ErrInvalidArgument)
	case cfg.OpenSecret == nil || cfg.Client == nil:
		return nil, fmt.Errorf("s3client.NewSession: %w: no secret or no client", domain.ErrInvalidArgument)
	case cfg.Client.Redirects() != 0:
		return nil, fmt.Errorf("s3client.NewSession: %w: an egress client that follows redirects", domain.ErrInvalidArgument)
	}
	clock := cfg.Clock
	if clock == nil {
		clock = systemClock{}
	}
	userAgent := cfg.UserAgent
	if userAgent == "" || !headerValue(userAgent) {
		userAgent = "cactusfs"
	}
	host := origin.Host
	return &Session{s: &session{
		endpoint: "https://" + host, host: host, region: cfg.Region, keyID: cfg.AccessKeyID,
		open: cfg.OpenSecret, client: cfg.Client, clock: clock, userAgent: userAgent, chunkSize: DefaultChunkSize,
	}}, nil
}

// String returns the host of the session's endpoint.
func (s *Session) String() string {
	return "s3 session of " + s.s.host
}

// Format implements fmt.Formatter: no verb prints more than String does.
func (s *Session) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(s.String()))
}

// call returns r as the request layer takes it, once its path is one a
// request may have.
func (r Request) call() (call, error) {
	if err := bucket.ValidateName(r.Bucket); err != nil {
		return call{}, fmt.Errorf("s3client.%s: %w", r.Op, err)
	}
	if len(r.Key) > object.MaxKeyLength {
		return call{}, fmt.Errorf("s3client.%s: %w: a key too long", r.Op, domain.ErrInvalidObjectKey)
	}
	header := http.Header{}
	for name, values := range r.Header {
		header[name] = slices.Clone(values)
	}
	return call{
		op: r.Op, method: r.Method, bucket: r.Bucket, key: r.Key, query: r.Query, header: header,
		body: r.Body, stream: r.Stream, size: r.Size,
	}, nil
}

// Do sends r and returns the answer, whatever its status: the body of a 2xx
// read to document bytes (none when document is 0, and an error beyond),
// the code of a refusal. An error is a failure to get an answer.
func (s *Session) Do(ctx context.Context, r Request, document int64) (Response, error) {
	rq, err := r.call()
	if err != nil {
		return Response{}, err
	}
	resp, err := s.s.do(ctx, rq, document)
	if err != nil {
		return Response{}, err
	}
	return Response{Status: resp.status, Header: resp.header, Body: resp.body, Code: resp.code}, nil
}

// Open sends r and returns the answer as it arrives, whatever its status,
// its body unread: an object read as it comes. The caller closes the body.
func (s *Session) Open(ctx context.Context, r Request) (*http.Response, error) {
	rq, err := r.call()
	if err != nil {
		return nil, err
	}
	return s.s.send(ctx, rq)
}

// ErrorCode reads the S3 error code of a refusal from at most the first 16
// KiB of body, "" when it has none.
func ErrorCode(body io.Reader) string {
	data, err := readBounded(body, maxErrorBody)
	if err != nil {
		return ""
	}
	return parseErrorCode(data)
}

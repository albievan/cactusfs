package s3client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/sigv4"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// The reader of the exporter (ADR-0050): a client of a deployment's S3 API
// that lists a bucket and reads its objects, with one API key, signed with
// SigV4 by the signer of package sigv4. Unlike Client it is no target's: its
// endpoint is the operator's, named in the exporter's settings, and reached
// over https only, with TLS 1.2 or newer verified against the CA it is given,
// no proxy, and no redirect followed. Its errors name no bucket, key or
// secret, and it logs nothing.

// The bounds of the reader.
const (
	// DefaultReaderRegion is the region a request is signed for when none
	// is given: the server's default.
	DefaultReaderRegion = "us-east-1"
	// readerPage is how many keys a page of a listing asks for.
	readerPage = 1000
	// maxReaderListing bounds the body of a page of a listing: a page of
	// readerPage keys of the longest kind, and room for the rest.
	maxReaderListing = 8 << 20
	// The timeouts of a connection; a body is read for as long as its
	// context allows.
	readerConnectTimeout   = 10 * time.Second
	readerHandshakeTimeout = 10 * time.Second
	readerResponseTimeout  = 60 * time.Second
	readerIdleTimeout      = 90 * time.Second
)

// Errors of the reader.
var (
	// ErrReaderStatus is an answer that refuses a request; its text names
	// the status and the S3 error code, and nothing else.
	ErrReaderStatus = errors.New("s3client: the deployment refused the request")
	// ErrReaderAnswer is an answer that is not the one a request expects.
	ErrReaderAnswer = errors.New("s3client: the answer is not the one expected")
)

// ReaderOptions are what a Reader needs besides its endpoint, key and TLS
// configuration.
type ReaderOptions struct {
	// Region is the region requests are signed for; empty is
	// DefaultReaderRegion.
	Region string
	// Version names the build in the User-Agent, as Options.Version does.
	Version string
	// Clock tells the time a request is signed at; nil is the system's.
	Clock ports.Clock
	// Transport, when not nil, wraps the transport of the reader: the
	// traces of the exporter.
	Transport func(http.RoundTripper) http.RoundTripper
}

// Reader is a ports.ExportSource over a deployment's S3 API. It is safe for
// concurrent use. Every printed form of a Reader is its endpoint.
type Reader struct {
	origin    *url.URL
	keyID     string
	secret    []byte
	region    string
	clock     ports.Clock
	client    *http.Client
	userAgent string
	page      int
}

var _ ports.ExportSource = (*Reader)(nil)

// NewReader returns the reader of the deployment whose S3 API is at
// endpoint, an https origin, with the access key keyID and its secret, which
// it copies and keeps until Close. The endpoint's certificate is verified
// against roots - nil is the system's CAs - with TLS 1.2 or newer; there is
// no way to skip the verification. The error wraps domain.ErrInvalidArgument
// and repeats nothing of the secret. NewReader connects to nothing.
func NewReader(endpoint, keyID string, secret []byte, roots *x509.CertPool, opts ReaderOptions) (*Reader, error) {
	origin, err := url.Parse(endpoint)
	switch {
	case err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil ||
		(origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "":
		return nil, fmt.Errorf("s3client.NewReader: %w: the endpoint is an https origin, such as https://cactusfs.example:9000", domain.ErrInvalidArgument)
	case keyID == "" || len(secret) == 0:
		return nil, fmt.Errorf("s3client.NewReader: %w: no access key ID or no secret", domain.ErrInvalidArgument)
	}
	region := opts.Region
	if region == "" {
		region = DefaultReaderRegion
	}
	clock := opts.Clock
	if clock == nil {
		clock = systemClock{}
	}
	config := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: readerConnectTimeout}
	var transport http.RoundTripper = &http.Transport{
		// No proxy, whatever the environment says: the endpoint is reached
		// as it is named.
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       config,
		TLSHandshakeTimeout:   readerHandshakeTimeout,
		ResponseHeaderTimeout: readerResponseTimeout,
		IdleConnTimeout:       readerIdleTimeout,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     true,
	}
	if opts.Transport != nil {
		transport = opts.Transport(transport)
	}
	userAgent := "cactusfs-export"
	if versionText(opts.Version) {
		userAgent += "/" + opts.Version
	}
	return &Reader{
		origin: &url.URL{Scheme: "https", Host: origin.Host}, keyID: keyID, secret: append([]byte(nil), secret...),
		region: region, clock: clock, userAgent: userAgent, page: readerPage,
		client: &http.Client{
			Transport: transport,
			// A request signed for one host goes to that host and no other.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// String returns the endpoint of the reader.
func (r *Reader) String() string {
	return "s3 reader of " + r.origin.String()
}

// Format implements fmt.Formatter: no verb prints more than String does.
func (r *Reader) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(r.String()))
}

// Close clears the secret and closes idle connections. The reader signs
// nothing afterwards.
func (r *Reader) Close() {
	clear(r.secret)
	r.secret = nil
	r.client.CloseIdleConnections()
}

// listDocument is the answer of ListObjectsV2.
type listDocument struct {
	XMLName      xml.Name `xml:"ListBucketResult"`
	IsTruncated  bool     `xml:"IsTruncated"`
	EncodingType string   `xml:"EncodingType"`
	Contents     []struct {
		Key  string `xml:"Key"`
		Size int64  `xml:"Size"`
		ETag string `xml:"ETag"`
	} `xml:"Contents"`
}

// List implements ports.ExportSource: ListObjectsV2 with the prefix, and
// start-after for every page after the first, the keys URL-encoded in the
// answer so that a key no XML can carry still arrives as it is. A bucket
// that is not there wraps domain.ErrBucketNotFound; a refusal of the key,
// domain.ErrAccessDenied.
func (r *Reader) List(ctx context.Context, bucketName, prefix, after string) ([]ports.ExportObject, string, error) {
	const op = "List"
	if err := bucket.ValidateName(bucketName); err != nil {
		return nil, "", fmt.Errorf("s3client.%s: %w", op, err)
	}
	query := [][2]string{{"encoding-type", "url"}, {"list-type", "2"}, {"max-keys", strconv.Itoa(r.page)}, {"prefix", prefix}}
	if after != "" {
		query = append(query, [2]string{"start-after", after})
	}
	resp, err := r.do(ctx, op, "/"+bucketName, query)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", readerRefused(op, resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReaderListing+1))
	switch {
	case err != nil:
		return nil, "", fmt.Errorf("s3client.%s: read the answer: %w", op, err)
	case len(data) > maxReaderListing:
		return nil, "", fmt.Errorf("s3client.%s: %w: a page longer than %d bytes", op, ErrReaderAnswer, maxReaderListing)
	}
	var doc listDocument
	if decodeXML(data, &doc) != nil {
		return nil, "", fmt.Errorf("s3client.%s: %w: no listing", op, ErrReaderAnswer)
	}
	page := make([]ports.ExportObject, 0, len(doc.Contents))
	for _, entry := range doc.Contents {
		key := entry.Key
		if doc.EncodingType == "url" {
			if key, err = url.QueryUnescape(entry.Key); err != nil {
				return nil, "", fmt.Errorf("s3client.%s: %w: a key that does not decode", op, ErrReaderAnswer)
			}
		}
		if key == "" || len(key) > object.MaxKeyLength || entry.Size < 0 || !strings.HasPrefix(key, prefix) || key <= after {
			return nil, "", fmt.Errorf("s3client.%s: %w: an entry that is not of the page asked for", op, ErrReaderAnswer)
		}
		page = append(page, ports.ExportObject{Key: key, Size: entry.Size, ETag: strings.Trim(entry.ETag, `"`)})
	}
	next := ""
	if doc.IsTruncated && len(page) > 0 {
		next = page[len(page)-1].Key
	}
	return page, next, nil
}

// Get implements ports.ExportSource: GetObject, the body as it arrives. An
// object that is not there wraps domain.ErrObjectNotFound; a bucket that is
// not there, domain.ErrBucketNotFound; a refusal of the key,
// domain.ErrAccessDenied.
func (r *Reader) Get(ctx context.Context, bucketName, key string) (io.ReadCloser, ports.ExportObject, error) {
	const op = "Get"
	if err := bucket.ValidateName(bucketName); err != nil {
		return nil, ports.ExportObject{}, fmt.Errorf("s3client.%s: %w", op, err)
	}
	if key == "" || len(key) > object.MaxKeyLength {
		return nil, ports.ExportObject{}, fmt.Errorf("s3client.%s: %w: no key, or one too long", op, domain.ErrInvalidObjectKey)
	}
	resp, err := r.do(ctx, op, "/"+bucketName+"/"+key, nil)
	if err != nil {
		return nil, ports.ExportObject{}, err
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, ports.ExportObject{}, readerRefused(op, resp)
	}
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	if resp.ContentLength < 0 || etag == "" || !printableWord(etag) {
		_ = resp.Body.Close()
		return nil, ports.ExportObject{}, fmt.Errorf("s3client.%s: %w: no length or no entity tag", op, ErrReaderAnswer)
	}
	return resp.Body, ports.ExportObject{Key: key, Size: resp.ContentLength, ETag: etag}, nil
}

// do sends a signed GET of path with query and returns the answer, whatever
// its status. An error is a failure to get one; its text names the
// operation and the class of the failure, never the URL.
func (r *Reader) do(ctx context.Context, op, path string, query [][2]string) (*http.Response, error) {
	if r.secret == nil {
		return nil, fmt.Errorf("s3client.%s: %w: the reader is closed", op, domain.ErrInvalidArgument)
	}
	target := *r.origin
	target.Path = path
	target.RawQuery = encodeQuery(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("s3client.%s: %w: the request could not be made", op, domain.ErrInvalidArgument)
	}
	// What is signed is what is sent: the path as SigV4 encodes it.
	req.URL.Path, req.URL.RawPath = path, sigv4.URIEncode(path, false)
	req.Header.Set("User-Agent", r.userAgent)
	if err := sigv4.SignRequest(req, r.keyID, r.secret, r.region, sigv4.EmptyPayloadSHA256, r.clock.Now()); err != nil {
		return nil, fmt.Errorf("s3client.%s: %w", op, err)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("s3client.%s: %w", op, ctxErr)
		}
		return nil, fmt.Errorf("s3client.%s: %w: %s", op, domain.ErrUnavailable, transportClass(err))
	}
	return resp, nil
}

// transportClass names what kind of failure err is, in words that hold
// nothing of the request: net/http's own errors quote the URL.
func transportClass(err error) string {
	var timeout interface{ Timeout() bool }
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var dns *net.DNSError
	switch {
	case errors.As(err, &certificate):
		return "the certificate of the endpoint is not trusted"
	case errors.As(err, &record):
		return "the endpoint does not speak TLS"
	case errors.As(err, &dns):
		return "the name of the endpoint does not resolve"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "the endpoint did not answer in time"
	default:
		return "the endpoint could not be reached"
	}
}

// readerRefused returns the error of an answer that is not a 200: its status
// and code, and the sentinel of the domain a caller acts on.
func readerRefused(op string, resp *http.Response) error {
	code := ""
	if data, err := readBounded(resp.Body, maxErrorBody); err == nil {
		code = parseErrorCode(data)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	var kind error
	switch {
	case code == "NoSuchKey" || (resp.StatusCode == http.StatusNotFound && code == ""):
		kind = domain.ErrObjectNotFound
	case code == codeNoSuchBucket:
		kind = domain.ErrBucketNotFound
	case resp.StatusCode == http.StatusForbidden:
		kind = domain.ErrAccessDenied
	case resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests:
		kind = domain.ErrUnavailable
	default:
		kind = domain.ErrInvalidArgument
	}
	return fmt.Errorf("s3client.%s: %w: %w: status %d %s", op, ErrReaderStatus, kind, resp.StatusCode, code)
}

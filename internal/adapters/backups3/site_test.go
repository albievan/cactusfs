package backups3_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/backups3"
	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/sealed"
	"github.com/albievan/cactusfs/internal/adapters/sigv4"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// siteNow is the time of the endpoint's clock, which the repository's is
// too: whole seconds, so that a retention reads back as it was asked.
var siteNow = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

const (
	// testHost is the name the destination gives the endpoint: httptest's
	// certificate is made for it, and the test's resolver gives loopback.
	testHost   = "example.com"
	bucketName = "vault-dest-7"
	destName   = "offsite"
	prefix     = "site-a/prod"
)

// names is a resolver of a test.
type names map[string][]netip.Addr

// LookupNetIP implements egress.Resolver.
func (n names) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := n[host]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// site is an S3 endpoint: the real S3 handler of this deployment over
// in-memory stores, served over TLS, behind a recorder of every request,
// its body included.
type site struct {
	t      *testing.T
	server *httptest.Server
	real   http.Handler
	clock  *porttest.Clock
	keyID  string
	key    []byte

	mu   sync.Mutex
	wire [][]byte
	// script, when set, answers instead of the handler.
	script http.HandlerFunc
}

// newSite starts an endpoint whose bucket has Object Lock when lock is set.
func newSite(t *testing.T, lock bool) *site {
	t.Helper()
	ctx := context.Background()
	kms, err := porttest.NewKMS("endpoint:1")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := porttest.NewClock(siteNow)
	meta := porttest.NewMemMetadata()
	meta.Now = clock.Now
	iamStore := porttest.NewMemIAM()
	meta.Audit = iamStore
	auditor := app.NewAuditor(iamStore, clock, logger)
	authz := app.NewAuthorizer(logger, clock, auditor).WithBucketPolicies(meta).WithSubBuckets(meta)
	identities := app.NewIdentityService(meta, kms, clock, rand.Reader).WithIAM(iamStore, auditor)
	root, err := identities.EnsureRoot(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	drive := porttest.NewMemShardStore("drive-a")
	topology, err := cluster.NewTopology([]string{drive.DriveID()})
	if err != nil {
		t.Fatal(err)
	}
	drives, err := app.FixedDrives(topology, []ports.ShardStore{drive})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := app.NewObjectService(app.ObjectServiceConfig{
		Index: meta, Buckets: meta, Uploads: meta, Drives: drives, Codec: porttest.NewCodec(), KMS: kms,
		Authz: authz, Clock: clock, Entropy: rand.Reader, Logger: logger, Auditor: auditor,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &site{
		t: t, clock: clock, keyID: root.AccessKeyID, key: []byte(root.SecretKey),
		real: s3api.NewHandler(s3api.Config{
			Buckets: app.NewBucketService(meta, authz, clock), Objects: objects, Identities: identities,
			Clock: clock, Logger: logger,
		}),
	}
	s.server = httptest.NewUnstartedServer(s)
	s.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.server.StartTLS()
	t.Cleanup(s.server.Close)
	header := http.Header{}
	if lock {
		header.Set("X-Amz-Bucket-Object-Lock-Enabled", "true")
	}
	if status, body := s.root(http.MethodPut, "/"+bucketName, header, nil); status != http.StatusOK {
		t.Fatalf("create the bucket = %d %s", status, body)
	}
	return s
}

// ServeHTTP records the request and its body, and hands it on.
func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var raw bytes.Buffer
	_ = r.Header.Write(&raw)
	raw.WriteString(r.URL.String())
	body, _ := io.ReadAll(r.Body)
	raw.Write(body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.mu.Lock()
	s.wire = append(s.wire, raw.Bytes())
	script := s.script
	s.mu.Unlock()
	if script != nil {
		script(w, r)
		return
	}
	s.real.ServeHTTP(w, r)
}

// sent returns every request that arrived, as bytes.
func (s *site) sent() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.wire...)
}

// root sends a request as the endpoint's root.
func (s *site) root(method, path string, header http.Header, body []byte) (int, []byte) {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), method, s.server.URL+path, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	sum := sha256.Sum256(body)
	if err := sigv4.SignRequest(req, s.keyID, s.key, s3api.DefaultRegion, hex.EncodeToString(sum[:]), s.clock.Now()); err != nil {
		s.t.Fatal(err)
	}
	resp, err := s.server.Client().Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// endpoint returns the origin the destination names the endpoint by.
func (s *site) endpoint() string {
	_, port, err := net.SplitHostPort(strings.TrimPrefix(s.server.URL, "https://"))
	if err != nil {
		s.t.Fatal(err)
	}
	return "https://" + testHost + ":" + port
}

// egressClient returns an egress client that trusts the endpoint's
// certificate, resolves testHost to loopback and admits loopback, and reads
// bodies of an object's size.
func (s *site) egressClient() *egress.Client {
	s.t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(s.server.Certificate())
	return s.egressTrusting(pool)
}

// egressTrusting is egressClient with the roots given.
func (s *site) egressTrusting(pool *x509.CertPool) *egress.Client {
	s.t.Helper()
	client, _, err := egress.NewClient(egress.Policy{
		Allow:           []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		RootCAs:         pool,
		Resolver:        names{testHost: {netip.MustParseAddr("127.0.0.1")}},
		MaxResponseBody: egress.MaxResponseBodyLimit,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(client.CloseIdleConnections)
	return client
}

// destination returns the destination of the endpoint with secret (the
// root's when nil) sealed through kms, and the lock mode given.
func (s *site) destination(kms ports.KMS, secret []byte, lock backup.LockMode) backup.Destination {
	s.t.Helper()
	if secret == nil {
		secret = s.key
	}
	normal, err := backup.CheckEndpoint(s.endpoint())
	if err != nil {
		s.t.Fatal(err)
	}
	d := backup.Destination{
		Name: destName, Kind: backup.KindS3, Purpose: backup.PurposeData, Endpoint: normal,
		Region: s3api.DefaultRegion, Bucket: bucketName, Prefix: prefix, AccessKeyID: s.keyID,
		Secret: seal(s.t, kms, secret, backup.SecretAAD(destName)), Lock: lock,
	}
	if lock != backup.LockNone {
		d.LockDays = 7
	}
	return d
}

// repository opens the repository of the endpoint.
func (s *site) repository(lock backup.LockMode) *backups3.Repository {
	s.t.Helper()
	kms := newKMS(s.t)
	r, err := backups3.Open(backups3.Config{
		Destination: s.destination(kms, nil, lock), Secrets: sealed.KMS{KMS: kms}, Client: s.egressClient(),
		Clock: s.clock, Version: "1.2.3-test",
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

// seal seals value through kms as the destination use case does.
func seal(t *testing.T, kms ports.KMS, value, aad []byte) iam.SealedSecret {
	t.Helper()
	key, err := kms.GenerateDataKey(t.Context(), aad)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key.Plaintext)
	s, err := iam.Seal(key.Plaintext, rand.Reader, value, aad)
	if err != nil {
		t.Fatal(err)
	}
	s.KMSKeyID, s.WrappedKey = kms.KeyID(), key.Wrapped
	return s
}

func newKMS(t *testing.T) *porttest.KMS {
	t.Helper()
	kms, err := porttest.NewKMS("node-a:1")
	if err != nil {
		t.Fatal(err)
	}
	return kms
}

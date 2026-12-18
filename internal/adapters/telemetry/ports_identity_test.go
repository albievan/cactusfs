package telemetry_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/release"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// instrumentedIAM is the three stores of identities as the composition root
// hands them out: each through its own decorator.
type instrumentedIAM struct {
	ports.IAMStore
	ports.AuditLog
	ports.SessionStore
}

// methodsOf returns the names of the methods of a port.
func methodsOf[T any]() []string {
	port := reflect.TypeFor[T]()
	names := make([]string, port.NumMethod())
	for i := range names {
		names[i] = port.Method(i).Name
	}
	return names
}

// wantEveryMethod fails for every method of a port that the metrics do not
// count under the port's name: the method label is the name of the Go
// method, and no method goes around the decorator.
func wantEveryMethod(t *testing.T, metrics, port string, methods []string) {
	t.Helper()
	if len(methods) == 0 {
		t.Fatalf("port %s has no method", port)
	}
	for _, method := range methods {
		if !strings.Contains(metrics, "cactusfs_port_calls_total method="+method+" port="+port+" result=") {
			t.Errorf("port %s: no call of %s is counted", port, method)
		}
		if !strings.Contains(metrics, "cactusfs_port_call_duration_seconds method="+method+" port="+port+" count=") {
			t.Errorf("port %s: no call of %s is timed", port, method)
		}
	}
}

// TestIdentityStoresAreCountedAndTraced runs the contracts of the stores of
// identities, sessions, the audit trail and repeated requests through their
// decorators: instrumenting them changes nothing of what they do, every one
// of their methods is counted under its own name, and nothing the contracts
// name - users, keys, tokens - is in a metric or a span.
func TestIdentityStoresAreCountedAndTraced(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)

	// The contracts run their cases side by side; the group is done when
	// they all are.
	t.Run("contracts", func(t *testing.T) {
		porttest.IAMContract(t, func(*testing.T) porttest.IAM {
			mem := porttest.NewMemIAM()
			return instrumentedIAM{
				IAMStore: tel.InstrumentIAM(mem), AuditLog: tel.InstrumentAuditLog(mem), SessionStore: tel.InstrumentSessions(mem),
			}
		})
		porttest.IdempotencyContract(t, func(*testing.T) ports.IdempotencyStore {
			return tel.InstrumentIdempotency(porttest.NewMemIAM())
		})
	})

	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "iam", methodsOf[ports.IAMStore]())
	wantEveryMethod(t, metrics, "audit", methodsOf[ports.AuditLog]())
	wantEveryMethod(t, metrics, "sessions", methodsOf[ports.SessionStore]())
	wantEveryMethod(t, metrics, "idempotency", methodsOf[ports.IdempotencyStore]())
	// A user that does not exist is an error of the port, counted as every
	// other port counts what it returns.
	for _, want := range []string{
		"cactusfs_port_calls_total method=GetUser port=iam result=ok",
		"cactusfs_port_calls_total method=GetUser port=iam result=error",
		"cactusfs_port_calls_total method=GetSession port=sessions result=error",
		"cactusfs_port_calls_total method=GetIdempotent port=idempotency result=error",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	for _, want := range []string{"iam.PutUser", "audit.AppendAudit", "sessions.PutSession", "idempotency.BeginIdempotent"} {
		if !contains(spanNames(recorder), want) {
			t.Errorf("no span named %q", want)
		}
	}
	// What the contracts name: a user, a policy, a group.
	wantNothingOf(t, tel, recorder, "alice", "p-read", "viewers", "team")
}

// fixedView is a view of a cluster of one node, or of none.
type fixedView struct{ err error }

func (v fixedView) Topology(context.Context) (cluster.Topology, error) {
	return cluster.Topology{DeploymentID: "dep-sentinel"}, v.err
}

func (v fixedView) Nodes(context.Context) ([]cluster.Node, error) {
	return []cluster.Node{{ID: "node-sentinel"}}, v.err
}

// fixedProvider accepts what one user presents, and nothing else.
type fixedProvider struct{ user, presents string }

func (p fixedProvider) Authenticate(_ context.Context, username, password string) (string, error) {
	if username == p.user && password == p.presents {
		return username, nil
	}
	return "", domain.ErrAccessDenied
}

// fixedHasher hashes by a rule a test can read.
type fixedHasher struct{}

func (fixedHasher) Hash(password string) (string, error) {
	if len(password) == 0 {
		return "", domain.ErrInvalidArgument
	}
	return "hash-of-" + password, nil
}

func (fixedHasher) Verify(encoded, password string) (bool, error) {
	if !strings.HasPrefix(encoded, "hash-of-") {
		return false, domain.ErrUnsupportedFormat
	}
	return encoded == "hash-of-"+password, nil
}

func (fixedHasher) Conceal(_ context.Context, value, salt []byte) ([]byte, error) {
	if len(salt) == 0 {
		return nil, domain.ErrInvalidArgument
	}
	return append(append([]byte("concealed-"), salt...), strconv.Itoa(len(value))...), nil
}

// collecting keeps what was published; refusing delivers nothing.
type collecting struct{ events []ports.Event }

func (c *collecting) Publish(_ context.Context, e ports.Event) error {
	c.events = append(c.events, e)
	return nil
}

type refusing struct{}

func (refusing) Publish(context.Context, ports.Event) error { return domain.ErrUnavailable }

// TestRemainingPortsAreCountedAndTraced: the event publisher, the identity
// provider, the password hasher and the view of the cluster are reached
// through decorators that pass everything through, count a call by the name
// of its method and an error as an error, and record nothing of what was
// passed.
func TestRemainingPortsAreCountedAndTraced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)

	sink := &collecting{}
	event := ports.Event{
		ID: "event-sentinel", Type: ports.EventObjectCreated, Time: time.Unix(1, 0),
		Data: ports.ObjectEvent{Bucket: "bucket-sentinel", Key: "key-sentinel"},
	}
	if err := tel.InstrumentEventPublisher(sink).Publish(ctx, event); err != nil || len(sink.events) != 1 || sink.events[0].ID != "event-sentinel" {
		t.Fatalf("Publish: %v, delivered %+v", err, sink.events)
	}
	if err := tel.InstrumentEventPublisher(refusing{}).Publish(ctx, event); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("error not passed through: %v", err)
	}

	provider := tel.InstrumentIdentityProvider(fixedProvider{user: "user-sentinel", presents: "password-sentinel"})
	if name, err := provider.Authenticate(ctx, "user-sentinel", "password-sentinel"); err != nil || name != "user-sentinel" {
		t.Fatalf("Authenticate = %q, %v", name, err)
	}
	if _, err := provider.Authenticate(ctx, "user-sentinel", "wrong-sentinel"); !errors.Is(err, domain.ErrAccessDenied) {
		t.Fatalf("error not passed through: %v", err)
	}

	hasher := tel.InstrumentPasswords(fixedHasher{})
	encoded, err := hasher.Hash("password-sentinel")
	if err != nil || encoded != "hash-of-password-sentinel" {
		t.Fatalf("Hash = %q, %v", encoded, err)
	}
	if _, err := hasher.Hash(""); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("error not passed through: %v", err)
	}
	if ok, err := hasher.Verify(encoded, "password-sentinel"); err != nil || !ok {
		t.Fatalf("Verify = %v, %v", ok, err)
	}
	// A wrong password is an answer; a hash that cannot be read, an error.
	if ok, err := hasher.Verify(encoded, "wrong-sentinel"); err != nil || ok {
		t.Fatalf("Verify of a wrong password = %v, %v", ok, err)
	}
	if _, err := hasher.Verify("garbage", "password-sentinel"); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Fatalf("error not passed through: %v", err)
	}
	// "password-sentinel" is 17 bytes long: the fake appends the length.
	if concealed, err := hasher.Conceal(ctx, []byte("password-sentinel"), []byte("salt")); err != nil || string(concealed) != "concealed-salt17" {
		t.Fatalf("Conceal = %q, %v", concealed, err)
	}
	if _, err := hasher.Conceal(ctx, []byte("password-sentinel"), nil); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("error not passed through: %v", err)
	}

	mem := porttest.NewMemMetadata()
	if err := mem.CreateBucket(ctx, bucket.Bucket{Name: "bucket-sentinel"}); err != nil {
		t.Fatal(err)
	}
	if err := mem.SetBucketConfig(ctx, "bucket-sentinel", "cors", []byte("rules-sentinel")); err != nil {
		t.Fatal(err)
	}
	local := tel.InstrumentLocalConfig(mem)
	if document, err := local.GetBucketConfig(ctx, "bucket-sentinel", "cors"); err != nil || string(document) != "rules-sentinel" {
		t.Fatalf("GetBucketConfig = %q, %v", document, err)
	}
	if _, err := local.GetBucketConfig(ctx, "absent-sentinel", "cors"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if err := mem.PutSubBucket(ctx, "bucket-sentinel", bucket.SubBucket{Name: "sub-sentinel"}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := mem.SetBucketConfig(ctx, "bucket-sentinel", bucket.ConfigPolicy, []byte("policy-sentinel")); err != nil {
		t.Fatal(err)
	}
	access := tel.InstrumentSubBuckets(mem)
	if read, err := access.GetBucketAccess(ctx, "bucket-sentinel"); err != nil || string(read.Policy) != "policy-sentinel" ||
		len(read.SubBuckets) != 1 || read.SubBuckets[0].Name != "sub-sentinel" {
		t.Fatalf("GetBucketAccess = %+v, %v", read, err)
	}
	if _, err := access.GetBucketAccess(ctx, "absent-sentinel"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if read, err := access.GetSubBucketAccess(ctx, "bucket-sentinel", "sub-sentinel"); err != nil || string(read.Policy) != "policy-sentinel" ||
		len(read.SubBuckets) != 1 || read.SubBuckets[0].Name != "sub-sentinel" {
		t.Fatalf("GetSubBucketAccess = %+v, %v", read, err)
	}
	if _, err := access.GetSubBucketAccess(ctx, "absent-sentinel", "sub-sentinel"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if read, err := access.GetSubBucketChainAccess(ctx, "bucket-sentinel", []string{"sub-sentinel", "sub-sentinel/deeper"}); err != nil || string(read.Policy) != "policy-sentinel" ||
		len(read.SubBuckets) != 1 || read.SubBuckets[0].Name != "sub-sentinel" {
		t.Fatalf("GetSubBucketChainAccess = %+v, %v", read, err)
	}
	if _, err := access.GetSubBucketChainAccess(ctx, "absent-sentinel", []string{"sub-sentinel"}); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	subs := tel.InstrumentLocalSubBuckets(mem)
	if _, ok := subs.(ports.BucketAccessReader); ok {
		t.Fatal("the decorator of this node's sub-buckets reads for the authorizer")
	}
	if listed, err := subs.ListSubBuckets(ctx, "bucket-sentinel"); err != nil || len(listed) != 1 || listed[0].Name != "sub-sentinel" {
		t.Fatalf("ListSubBuckets = %+v, %v", listed, err)
	}
	if _, err := subs.ListSubBuckets(ctx, "absent-sentinel"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if page, next, err := subs.ListSubBucketsPage(ctx, "bucket-sentinel", "", "", "sub-", 1); err != nil || len(page) != 1 || page[0].Name != "sub-sentinel" || next != "" {
		t.Fatalf("ListSubBucketsPage = %+v, %q, %v", page, next, err)
	}
	if _, _, err := subs.ListSubBucketsPage(ctx, "absent-sentinel", "", "", "", 1); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}

	store := tel.InstrumentSubBucketStore(mem)
	if _, ok := store.(ports.BucketAccessReader); ok {
		t.Fatal("the decorator of the store of sub-buckets reads for the authorizer")
	}
	if err := store.PutSubBucket(ctx, "bucket-sentinel", bucket.SubBucket{Name: "put-sentinel", Policy: []byte("doc-sentinel")}, audit.Record{}); err != nil {
		t.Fatalf("PutSubBucket: %v", err)
	}
	if err := store.PutSubBucket(ctx, "absent-sentinel", bucket.SubBucket{Name: "put-sentinel"}, audit.Record{}); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if got, err := store.GetSubBucket(ctx, "bucket-sentinel", "put-sentinel"); err != nil || string(got.Policy) != "doc-sentinel" {
		t.Fatalf("GetSubBucket = %+v, %v", got, err)
	}
	if _, err := store.GetSubBucket(ctx, "bucket-sentinel", "absent-sentinel"); !errors.Is(err, domain.ErrSubBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if listed, err := store.ListSubBuckets(ctx, "bucket-sentinel"); err != nil || len(listed) != 2 {
		t.Fatalf("ListSubBuckets = %+v, %v", listed, err)
	}
	if _, err := store.ListSubBuckets(ctx, "absent-sentinel"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}
	if page, next, err := store.ListSubBucketsPage(ctx, "bucket-sentinel", "", "", "", 1); err != nil || len(page) != 1 || page[0].Name != "put-sentinel" || next != "put-sentinel" {
		t.Fatalf("ListSubBucketsPage = %+v, %q, %v", page, next, err)
	}
	if _, _, err := store.ListSubBucketsPage(ctx, "bucket-sentinel", "", "", "", 0); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("error not passed through: %v", err)
	}
	if err := store.DeleteSubBucket(ctx, "bucket-sentinel", "put-sentinel", audit.Record{}); err != nil {
		t.Fatalf("DeleteSubBucket: %v", err)
	}
	if err := store.DeleteSubBucket(ctx, "bucket-sentinel", "put-sentinel", audit.Record{}); !errors.Is(err, domain.ErrSubBucketNotFound) {
		t.Fatalf("error not passed through: %v", err)
	}

	view := tel.InstrumentClusterView(fixedView{})
	if topology, err := view.Topology(ctx); err != nil || topology.DeploymentID != "dep-sentinel" {
		t.Fatalf("Topology = %+v, %v", topology, err)
	}
	if nodes, err := view.Nodes(ctx); err != nil || len(nodes) != 1 {
		t.Fatalf("Nodes = %+v, %v", nodes, err)
	}
	missing := tel.InstrumentClusterView(fixedView{err: domain.ErrNoTopology})
	if _, err := missing.Topology(ctx); !errors.Is(err, domain.ErrNoTopology) {
		t.Fatalf("error not passed through: %v", err)
	}
	if _, err := missing.Nodes(ctx); !errors.Is(err, domain.ErrNoTopology) {
		t.Fatalf("error not passed through: %v", err)
	}

	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "events", methodsOf[ports.EventPublisher]())
	wantEveryMethod(t, metrics, "identity_provider", methodsOf[ports.IdentityProvider]())
	wantEveryMethod(t, metrics, "passwords", methodsOf[ports.PasswordHasher]())
	wantEveryMethod(t, metrics, "cluster_view", methodsOf[ports.ClusterView]())
	for _, want := range []string{
		"cactusfs_port_calls_total method=Publish port=events result=ok",
		"cactusfs_port_calls_total method=Publish port=events result=error",
		"cactusfs_port_calls_total method=Authenticate port=identity_provider result=ok",
		"cactusfs_port_calls_total method=Authenticate port=identity_provider result=error",
		"cactusfs_port_calls_total method=Hash port=passwords result=error",
		"cactusfs_port_calls_total method=Verify port=passwords result=ok",
		"cactusfs_port_calls_total method=Verify port=passwords result=error",
		"cactusfs_port_calls_total method=Topology port=cluster_view result=error",
		"cactusfs_port_calls_total method=GetBucketConfig port=local_config result=ok",
		"cactusfs_port_calls_total method=GetBucketConfig port=local_config result=error",
		"cactusfs_port_calls_total method=ListSubBuckets port=local_config result=ok",
		"cactusfs_port_calls_total method=ListSubBuckets port=local_config result=error",
		"cactusfs_port_calls_total method=GetBucketAccess port=metadata result=ok",
		"cactusfs_port_calls_total method=GetBucketAccess port=metadata result=error",
		"cactusfs_port_calls_total method=PutSubBucket port=metadata result=ok",
		"cactusfs_port_calls_total method=PutSubBucket port=metadata result=error",
		"cactusfs_port_calls_total method=DeleteSubBucket port=metadata result=ok",
		"cactusfs_port_calls_total method=DeleteSubBucket port=metadata result=error",
		"cactusfs_port_calls_total method=GetSubBucket port=metadata result=ok",
		"cactusfs_port_calls_total method=GetSubBucket port=metadata result=error",
		"cactusfs_port_calls_total method=ListSubBuckets port=metadata result=ok",
		"cactusfs_port_calls_total method=ListSubBuckets port=metadata result=error",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	names := spanNames(recorder)
	for _, want := range []string{
		"events.Publish", "identity_provider.Authenticate", "cluster_view.Topology", "cluster_view.Nodes", "local_config.GetBucketConfig",
		"local_config.ListSubBuckets", "metadata.GetBucketAccess", "metadata.PutSubBucket", "metadata.DeleteSubBucket",
		"metadata.GetSubBucket", "metadata.ListSubBuckets",
	} {
		if !contains(names, want) {
			t.Errorf("no span named %q among %v", want, names)
		}
	}
	// Hash and Verify take no context: their calls are counted and are no
	// spans. Conceal takes one, and is a span of the request that asked.
	for _, name := range names {
		if strings.HasPrefix(name, "passwords.") && name != "passwords.Conceal" {
			t.Errorf("a call of the password hasher is the span %q, which belongs to no trace", name)
		}
	}
	if !contains(names, "passwords.Conceal") {
		t.Errorf("no span named passwords.Conceal among %v", names)
	}
	wantNothingOf(t, tel, recorder, "sentinel", "hash-of-", "garbage")
}

// TestNodeSettingsAreCountedAndTraced: the reader of other nodes' settings
// keeps its contract through the decorator, every question is counted and
// is a span, an error is counted as one - and nothing of an answer, nor the
// node that gave it, is in a metric or a span.
func TestNodeSettingsAreCountedAndTraced(t *testing.T) {
	t.Parallel()
	recorder := tracetest.NewSpanRecorder()
	tel := newTelemetry(t, recorder)
	// The contract opens a reader for each of its cases, side by side; the
	// script is the same for all of them.
	var (
		mu     sync.Mutex
		script porttest.NodeSettingsScript
	)
	t.Run("contract", func(t *testing.T) {
		porttest.NodeSettingsContract(t, func(_ *testing.T, given porttest.NodeSettingsScript) ports.NodeSettingsReader {
			mu.Lock()
			script = given
			mu.Unlock()
			return tel.InstrumentNodeSettings(porttest.ScriptedNodeSettingsReader(given))
		})
	})

	metrics := scrape(t, tel)
	wantEveryMethod(t, metrics, "node_settings", methodsOf[ports.NodeSettingsReader]())
	for _, want := range []string{
		"cactusfs_port_calls_total method=NodeSettings port=node_settings result=ok",
		"cactusfs_port_calls_total method=NodeSettings port=node_settings result=error",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if !contains(spanNames(recorder), "node_settings.NodeSettings") {
		t.Errorf("no span named node_settings.NodeSettings among %v", spanNames(recorder))
	}
	// What the script names: the nodes, the secret, and of the answer the
	// directories, the devices, the labels, the settings and their values,
	// the key, the certificates.
	words := []string{
		porttest.SettingsMark, porttest.SettingsNodeAnswering, porttest.SettingsNodeOld, porttest.SettingsNodeSilent,
		porttest.SettingsNodeFailing, porttest.SettingsNodeGone, script.Settings.KMSKeyID, "CACTUSFS_", "otel.example",
	}
	for _, drive := range script.Settings.Drives {
		words = append(words, drive.Directory)
	}
	for _, setting := range script.Settings.Settings {
		words = append(words, setting.Name)
	}
	for _, certificate := range script.Settings.Certificates {
		words = append(words, certificate.Subject)
	}
	if len(words) < 15 {
		t.Fatalf("the script names only %v", words)
	}
	wantNothingOf(t, tel, recorder, words...)
}

// TestEveryDecoratorIsMarked: the composition root's test knows a decorated
// port by telemetry.Instrumented; every decorator must be one, the writer of
// a decorated shard store included.
func TestEveryDecoratorIsMarked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tel := newTelemetry(t, nil)
	kms, err := porttest.NewKMS("test:1")
	if err != nil {
		t.Fatal(err)
	}
	mem, identities := porttest.NewMemMetadata(), porttest.NewMemIAM()
	shards := tel.InstrumentShardStore(porttest.NewMemShardStore("drive"))
	writer, err := shards.Create(ctx, object.ShardID{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Abort() }()
	decorated := map[string]any{
		"KMS": tel.InstrumentKMS(kms), "ShardStore": shards, "ShardWriter": writer, "Metadata": tel.InstrumentMetadata(mem),
		"BucketPolicies": tel.InstrumentBucketPolicies(mem), "ObjectAccess": tel.InstrumentObjectAccess(mem),
		"BucketActivity": tel.InstrumentBucketActivity(mem), "IAM": tel.InstrumentIAM(identities),
		"Sessions": tel.InstrumentSessions(identities), "Idempotency": tel.InstrumentIdempotency(identities),
		"AuditLog": tel.InstrumentAuditLog(identities), "EventPublisher": tel.InstrumentEventPublisher(refusing{}),
		"IdentityProvider": tel.InstrumentIdentityProvider(fixedProvider{}), "Passwords": tel.InstrumentPasswords(fixedHasher{}),
		"ClusterView": tel.InstrumentClusterView(fixedView{}), "LocalConfig": tel.InstrumentLocalConfig(mem),
		"SubBuckets": tel.InstrumentSubBuckets(mem), "LocalSubBuckets": tel.InstrumentLocalSubBuckets(mem),
		"BucketUsage":     tel.InstrumentBucketUsage(mem),
		"Replication":     tel.InstrumentReplication(mem),
		"Outbox":          tel.InstrumentOutbox(mem),
		"SiteClient":      tel.InstrumentSiteClient(porttest.NewMemSite(mem)),
		"DeliveryStatus":  tel.InstrumentDeliveryStatus(porttest.ScriptedDeliveryStatusReader(porttest.DeliveryStatusScript{})),
		"NodeSettings":    tel.InstrumentNodeSettings(porttest.NewNodeSettingsReader(nil)),
		"ReleaseSource":   tel.InstrumentReleaseSource(porttest.NewReleaseSource(nil, nil)),
		"ReleaseVerifier": tel.InstrumentReleaseVerifier(&porttest.ReleaseVerifier{}),
		"Upgrader":        tel.InstrumentUpgrader(porttest.NewUpgrader(porttest.UpgraderConfig{Mode: release.ModeOff})),
	}
	for name, value := range decorated {
		if _, ok := value.(telemetry.Instrumented); !ok {
			t.Errorf("the decorator of %s is not telemetry.Instrumented", name)
		}
	}
	// What is not decorated is not marked.
	for name, value := range map[string]any{"KMS": kms, "Metadata": mem, "IAM": identities} {
		if _, ok := value.(telemetry.Instrumented); ok {
			t.Errorf("an undecorated %s is telemetry.Instrumented", name)
		}
	}
}

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/backupfs"
	"github.com/albievan/cactusfs/internal/adapters/nodetls"
	"github.com/albievan/cactusfs/internal/adapters/passwords"
	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/internal/adapters/releases/github"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/release"
)

// Environment variables read by "cactusfs server". Each has a matching flag,
// and a flag given on the command line wins over the variable.
const (
	envAdminAddr       = "CACTUSFS_ADMIN_ADDR"
	envS3Addr          = "CACTUSFS_S3_ADDR"
	envS3Domain        = "CACTUSFS_S3_DOMAIN"
	envRegion          = "CACTUSFS_REGION"
	envData            = "CACTUSFS_DATA"
	envDriveLabels     = "CACTUSFS_DRIVE_LABELS"
	envMetaDir         = "CACTUSFS_META_DIR"
	envBackupDir       = "CACTUSFS_BACKUP_DIR"
	envHostLocations   = "CACTUSFS_HOST_LOCATIONS_FILE"
	envKMS             = "CACTUSFS_KMS"
	envKMSKeyFile      = "CACTUSFS_KMS_KEY_FILE"
	envKMSPhraseFile   = "CACTUSFS_KMS_PASSPHRASE_FILE"
	envVaultAddr       = "CACTUSFS_VAULT_ADDR"
	envVaultMount      = "CACTUSFS_VAULT_TRANSIT_MOUNT"
	envVaultKey        = "CACTUSFS_VAULT_KEY"
	envVaultAuthFile   = "CACTUSFS_VAULT_TOKEN_FILE"
	envVaultCACert     = "CACTUSFS_VAULT_CA_CERT"
	envVaultServerName = "CACTUSFS_VAULT_SERVER_NAME"
	envVaultNamespace  = "CACTUSFS_VAULT_NAMESPACE"
	envAuditExport     = "CACTUSFS_AUDIT_EXPORT"
	envThrottleEnforce = "CACTUSFS_THROTTLE_ENFORCE"
	envTLSCert         = "CACTUSFS_TLS_CERT"
	envTLSKey          = "CACTUSFS_TLS_KEY"
	envTLSReload       = "CACTUSFS_TLS_RELOAD_INTERVAL"
	envDevPlaintext    = "CACTUSFS_DEV_PLAINTEXT"
	envLogLevel        = "CACTUSFS_LOG_LEVEL"
	envOTLPEndpoint    = "CACTUSFS_OTLP_ENDPOINT"
	envScrubInterval   = "CACTUSFS_SCRUB_INTERVAL"
	envScrubRate       = "CACTUSFS_SCRUB_RATE_MIB"
	envGCInterval      = "CACTUSFS_GC_INTERVAL"
	envLifecycle       = "CACTUSFS_LIFECYCLE_INTERVAL"
	envGCGrace         = "CACTUSFS_GC_GRACE"
	envAccessFlush     = "CACTUSFS_ACCESS_FLUSH_INTERVAL"
	envSessionLifetime = "CACTUSFS_SESSION_LIFETIME"
	envSessionGrace    = "CACTUSFS_SESSION_UPLOAD_GRACE"
	envSessionLockMax  = "CACTUSFS_SESSION_LOCK_MAX"
	envEgressAllow     = "CACTUSFS_EGRESS_ALLOW"
	envTrustedProxies  = "CACTUSFS_TRUSTED_PROXIES"
	envClientIPHeader  = "CACTUSFS_CLIENT_IP_HEADER"
	envDeliveryTimeout = "CACTUSFS_DELIVERY_TIMEOUT"
	envNotifyAudit     = "CACTUSFS_NOTIFICATION_AUDIT"
	envReplWorkers     = "CACTUSFS_REPLICATION_WORKERS"
	envReplRate        = "CACTUSFS_REPLICATION_RATE_MIB"
	envPreviewMaxSize  = "CACTUSFS_PREVIEW_MAX_SIZE"
	envBackground      = "CACTUSFS_BACKGROUND_WORKERS"
	envAllowReplace    = "CACTUSFS_ALLOW_DRIVE_REPLACEMENT"
	envNodeID          = "CACTUSFS_NODE_ID"
	envRoles           = "CACTUSFS_ROLES"
	envPeers           = "CACTUSFS_PEERS"
	envRPCAddr         = "CACTUSFS_RPC_ADDR"
	envRaftAddr        = "CACTUSFS_RAFT_ADDR"
	envAdvertiseRPC    = "CACTUSFS_ADVERTISE_RPC"
	envAdvertiseRaft   = "CACTUSFS_ADVERTISE_RAFT"
	envRaftHeartbeat   = "CACTUSFS_RAFT_HEARTBEAT_TIMEOUT"
	envRaftElection    = "CACTUSFS_RAFT_ELECTION_TIMEOUT"
	envRaftLease       = "CACTUSFS_RAFT_LEADER_LEASE_TIMEOUT"
	envNodeTLSCert     = "CACTUSFS_NODE_TLS_CERT"
	envNodeTLSKey      = "CACTUSFS_NODE_TLS_KEY"
	envNodeTLSCA       = "CACTUSFS_NODE_TLS_CA"
	envTopologyRegion  = "CACTUSFS_TOPOLOGY_REGION"
	envTopologyZone    = "CACTUSFS_TOPOLOGY_ZONE"
	envTopologyRack    = "CACTUSFS_TOPOLOGY_RACK"
	envTopologyHost    = "CACTUSFS_TOPOLOGY_HOST"
	envDrainDelay      = "CACTUSFS_DRAIN_DELAY"
	envShutdownTimeout = "CACTUSFS_SHUTDOWN_TIMEOUT"
	envUpdateSource    = "CACTUSFS_UPDATE_SOURCE"
	envUpdateInterval  = "CACTUSFS_UPDATE_CHECK_INTERVAL"
	envUpdateChannel   = "CACTUSFS_UPDATE_CHANNEL"
	envUpdateCA        = "CACTUSFS_UPDATE_CA"
	envUpdateRoot      = "CACTUSFS_UPDATE_TRUSTED_ROOT"
	envUpgradeMode     = "CACTUSFS_UPGRADE_MODE"
	envRootKeyIDFile   = "CACTUSFS_ROOT_ACCESS_KEY_FILE"
	envRootKeyFile     = "CACTUSFS_ROOT_SECRET_KEY_FILE"
)

// Secrets are read from the environment only. They have no flag, because a
// command line is visible to every user of the machine.
const (
	envKMSPhrase    = "CACTUSFS_KMS_PASSPHRASE"
	envRootKeyID    = "CACTUSFS_ROOT_ACCESS_KEY"
	envRootKeyValue = "CACTUSFS_ROOT_SECRET_KEY"
)

const (
	defaultAdminAddr       = ":9001"
	defaultS3Addr          = ":9000"
	defaultRPCAddr         = ":9002"
	defaultRaftAddr        = ":9003"
	defaultLogLevel        = "info"
	defaultShutdownTimeout = 30 * time.Second
	defaultScrubInterval   = 24 * time.Hour
	defaultScrubRateMiB    = 64
	defaultGCInterval      = time.Hour
	defaultLifecycle       = time.Hour
	defaultGCGrace         = 24 * time.Hour
	// minGCGrace is the shortest grace period accepted. Writes in progress
	// are protected from the collector by other means; the grace period is
	// what remains when those do not apply, so it is kept generous.
	minGCGrace = time.Hour
	// The bounds of the three settings of console sessions (ADR-0027). A
	// session shorter than ten seconds cannot be worked with, and one longer
	// than half a day is no short-lived session; a grace shorter than five
	// seconds does not outlast the pause between two uploads, and one longer
	// than ten minutes keeps a session whose uploads are long done; a
	// session is locked for a day at the most.
	minSessionLifetime = 10 * time.Second
	maxSessionLifetime = 12 * time.Hour
	minSessionGrace    = 5 * time.Second
	maxSessionGrace    = 10 * time.Minute
	maxSessionLockMax  = 24 * time.Hour
	loopbackHost       = "127.0.0.1"
	metaDirName        = "meta"
	kmsKeyFileName     = "kms-local.json"
	kmsLocal           = "local"
	kmsVault           = "vault"
)

// The bounds of the settings of delivery to targets (ADR-0023, ADR-0026). A
// target has the delivery timeout to answer one request: a second at the
// least, five minutes at the most. From 1 to 32 versions are replicated at
// once. A rate is at most a TiB a second, so that it is a number of bytes
// nothing overflows.
const (
	minDeliveryTimeout        = time.Second
	maxDeliveryTimeout        = 5 * time.Minute
	defaultReplicationWorkers = 4
	minReplicationWorkers     = 1
	maxReplicationWorkers     = 32
	maxReplicationRateMiB     = 1 << 20
)

// The bounds of the cap of previews (ADR-0028), in MiB: the setting is
// written in MiB, and the use case keeps it in bytes.
const (
	defaultPreviewMaxSizeMiB = app.DefaultPreviewMaxSize >> 20
	minPreviewMaxSizeMiB     = app.MinPreviewMaxSize >> 20
	maxPreviewMaxSizeMiB     = app.MaxPreviewMaxSize >> 20
)

// The defaults of checking for releases and of installing one (ADR-0029):
// once a day, stable releases only, and nothing installed from the console.
const (
	defaultUpdateInterval = 24 * time.Hour
	defaultUpdateChannel  = string(release.ChannelStable)
	defaultUpgradeMode    = string(release.ModeOff)
)

// errFlagParse marks a command line the flag package rejected and has already
// reported to the user.
var errFlagParse = errors.New("invalid command line")

// serverConfig is the validated configuration of "cactusfs server".
type serverConfig struct {
	// AdminAddr is the listen address of the admin listener: probes and
	// metrics.
	AdminAddr string
	// S3Addr is the listen address of the S3 API.
	S3Addr string
	// S3Domain enables virtual-hosted-style requests under that domain.
	S3Domain string
	// Region is the region name reported to S3 clients.
	Region string
	// Data lists the drive directories.
	Data []string
	// DriveLabels says what the deployment calls the volume behind each
	// drive directory, by position: one for each entry of Data, or none.
	// They are shown with the node's settings and used for nothing else.
	DriveLabels []string
	// HostLocationsFile names the file in which the deployment tells where
	// the node's directories are on its server (ADR-0042); read at every
	// question of the settings, so that it can be written after the node
	// started. Empty: nothing is told.
	HostLocationsFile string
	// MetaDir is the metadata directory.
	MetaDir string
	// BackupDirs are the directories a filesystem backup destination may
	// name on this node, each "name=/path" (ADR-0058 item 7), checked by
	// backupfs.ParseDirs.
	BackupDirs []string
	// KMS names the key management service; KMSKeyFile and
	// KMSPassphraseFile configure the local one.
	KMS               string
	KMSKeyFile        string
	KMSPassphraseFile string
	// Vault configures the Vault Transit KMS.
	VaultAddr       string
	VaultMount      string
	VaultKey        string
	VaultTokenFile  string
	VaultCACert     string
	VaultServerName string
	VaultNamespace  string
	// RootAccessKeyFile and RootSecretKeyFile name files that hold the root
	// credentials a new deployment begins with, instead of the variables
	// $CACTUSFS_ROOT_ACCESS_KEY and $CACTUSFS_ROOT_SECRET_KEY: a file
	// mounted from a secret store is not in the environment of the process.
	RootAccessKeyFile string
	RootSecretKeyFile string
	// AuditExport writes every audit record to standard output as a JSON
	// line, next to the log.
	AuditExport bool
	// ThrottleNotEnforced is set on a node started with
	// --throttle-enforce=false (break glass, ADR-0059 item 26): every
	// request is let through. The zero value enforces, so that no
	// configuration made without the flag turns throttling off.
	ThrottleNotEnforced bool
	// TLSCert and TLSKey are the paths of the PEM certificate chain and
	// private key of the listeners.
	TLSCert string
	TLSKey  string
	// TLSReloadInterval is how often the certificate files - these and the
	// node's - are read again, so that a certificate is replaced without a
	// restart (ADR-0020); zero never reads them again.
	TLSReloadInterval time.Duration
	// tlsReloadTick, when not nil, replaces the timer between two readings;
	// tests set it.
	tlsReloadTick func(time.Duration) <-chan time.Time
	// DevPlaintext serves HTTP without TLS, on loopback only.
	DevPlaintext bool
	// LogLevel is the minimum level written to the log.
	LogLevel slog.Level
	// ScrubInterval is the pause between two passes of the scrubber; zero
	// disables scrubbing. ScrubRateMiB limits how fast it reads, in MiB per
	// second; zero is no limit.
	ScrubInterval time.Duration
	ScrubRateMiB  int
	// LifecycleInterval is the pause between two passes of the worker
	// that carries out lifecycle rules; zero disables it.
	LifecycleInterval time.Duration
	// GCInterval is the pause between two passes of the garbage collector;
	// zero disables it. GCGrace is the minimum age of an unreferenced shard
	// before it is removed.
	GCInterval time.Duration
	GCGrace    time.Duration
	// AccessFlushInterval is how often the reads of objects this node
	// counted are handed to the metadata store.
	AccessFlushInterval time.Duration
	// SessionLifetime is how long a console session lasts, from sign-in or
	// from its last unlock, before it reaches its timeout.
	SessionLifetime time.Duration
	// SessionUploadGrace is how long after its last upload a session that
	// is locked ends. SessionLockMax is the longest a session stays locked,
	// counted from its timeout; zero means that sessions never lock
	// (ADR-0027).
	SessionUploadGrace time.Duration
	SessionLockMax     time.Duration
	// EgressAllow is where loopback, link-local and the IPv6 ranges that
	// stand for IPv4 by a gateway's rule are connected to on behalf of a
	// target; never the addresses of the metadata services of clouds
	// (delivery.AllowedAddress, ADR-0023). Empty, the default, admits none
	// of them.
	EgressAllow []netip.Prefix
	// TrustedProxies are the ranges of the proxies in front of the admin
	// listener; ClientIPHeader is the header they name the client in
	// (PLAN AT.10a, ADR-0051). Empty, the default, believes no header: a
	// request's address is its TCP peer's.
	TrustedProxies []netip.Prefix
	ClientIPHeader string
	// DeliveryTimeout is how long a target has to answer one request of a
	// delivery, once it is sent (ADR-0023).
	DeliveryTimeout time.Duration
	// NotificationAudit is which notifications sent are written to the
	// audit trail (ADR-0057): delivery.ReportEach, every one, or
	// delivery.ReportFailures, only those not delivered.
	NotificationAudit string
	// ReplicationWorkers is how many versions are replicated at once, and
	// ReplicationRateMiB bounds the bytes replication sends, in MiB per
	// second; zero is no limit (ADR-0026).
	ReplicationWorkers int
	ReplicationRateMiB int
	// PreviewMaxSizeMiB is the largest object the console is sent to
	// preview, in MiB, but for text, CSV and JSON, of which the first MiB
	// is sent whatever their size (ADR-0028). Zero, in a configuration
	// that was not parsed, is the default.
	PreviewMaxSizeMiB int
	// BackgroundWorkers is the most workers this node gives background
	// work - bulk deletions - when it serves nothing else; uploads, then
	// downloads, take them away (PLAN Goal AG). Zero is four for each
	// processor.
	BackgroundWorkers int
	// AllowDriveReplacement confirms that one empty drive may take the place
	// of one missing drive at this start.
	AllowDriveReplacement bool
	// OTLPEndpoint is the URL of an OTLP/HTTP trace collector. Empty, the
	// default, exports nothing.
	OTLPEndpoint string
	// DrainDelay is how long the node keeps serving after a shutdown signal,
	// with /readyz answering 503, before it closes its listeners. Zero closes
	// them at once.
	DrainDelay time.Duration
	// ShutdownTimeout bounds the wait for in-flight requests once the
	// listeners have closed.
	ShutdownTimeout time.Duration

	// UpdateSource is the address of the releases JSON (ADR-0029): https,
	// with no user information, query or fragment. Empty, the default,
	// asks nothing of anyone.
	UpdateSource string
	// UpdateCheckInterval is how often the node asks the source by itself;
	// zero only when asked.
	UpdateCheckInterval time.Duration
	// UpdateChannel is which releases are offered: stable or prerelease.
	UpdateChannel string
	// UpdateCA is the path of a PEM file of the roots the source's
	// certificate is verified against; empty for the system's.
	UpdateCA string
	// UpdateTrustedRoot is the path of a Sigstore trusted_root.json that
	// replaces the one embedded in the binary.
	UpdateTrustedRoot string
	// UpgradeMode is how a release is installed from the console: off,
	// binary or kubernetes.
	UpgradeMode string
	// kubernetesAPIDir is where the token of the Kubernetes API is mounted
	// for upgrade-mode kubernetes. It has no flag: the chart mounts it at
	// kubernetes.DefaultAPIDir, and tests point it elsewhere. Empty is that
	// default.
	kubernetesAPIDir string

	// NodeID names the node. A node of a cluster must be given one; a node
	// on its own generates one.
	NodeID string
	// Roles are the jobs this node does.
	Roles cluster.Roles
	// Peers lists every node of the cluster, this one included, by ID with
	// the address of its node RPC. It is what makes a node a member of a
	// cluster; empty, the node runs on its own.
	Peers map[string]string
	// RPCAddr and RaftAddr are the listen addresses of node RPC and Raft;
	// AdvertiseRPC and AdvertiseRaft are the addresses at which the other
	// nodes reach them.
	RPCAddr       string
	RaftAddr      string
	AdvertiseRPC  string
	AdvertiseRaft string
	// NodeTLSCert, NodeTLSKey and NodeTLSCA are the node's certificate and
	// key and the CA of the cluster's nodes, for mutual TLS between nodes.
	NodeTLSCert string
	NodeTLSKey  string
	NodeTLSCA   string
	// Labels say where the node is, for placement.
	Labels cluster.Labels
	// RaftHeartbeatTimeout, RaftElectionTimeout and RaftLeaderLeaseTimeout
	// are the Raft timers of the metadata group (ADR-0060): how long a
	// follower waits to hear from the leader, how long a candidate waits
	// for votes, and how long a leader leads without hearing from a
	// quorum. Zero, in a configuration that was not parsed, is raftmeta's
	// default.
	RaftHeartbeatTimeout   time.Duration
	RaftElectionTimeout    time.Duration
	RaftLeaderLeaseTimeout time.Duration
	// secrets come from the environment and are never logged or printed.
	secrets secrets
	// sources says where the value of each setting came from. It has no
	// flag: the command sets it to what parsing the settings recorded. It is
	// nil in a configuration that was not parsed.
	sources settingSources
	// auditOut is where exported audit records go. It has no flag: the
	// server sets it to its log stream when AuditExport is on.
	auditOut io.Writer
	// executable is the path of the running executable, symbolic links
	// resolved, as main read it at start; empty when unknown. It has no
	// flag: the binary upgrader replaces the file there (PLAN P.7).
	executable string
	// restart asks the node to stop gracefully and main to execute the
	// executable again; nil when it cannot (Windows, an unknown path, or a
	// node run by tests). It has no flag.
	restart func()
	// passwordParams overrides the cost of console password hashes. It has
	// no flag: tests lower it, production keeps the default.
	passwordParams passwords.Params
	// raftTiming overrides Raft's timeouts, each field that is not zero on
	// its own, over the settings above (metaTiming). It has no flag: tests
	// shorten the timeouts below what an operator may set.
	raftTiming raftmeta.Timing
	// backupInterval overrides how often the backup scheduler passes
	// (app.BackupSchedulerInterval when zero). It has no flag: tests
	// shorten it.
	backupInterval time.Duration
}

// secrets holds the secret inputs of a node.
type secrets struct {
	kmsPassphrase string
	rootAccessKey string
	rootSecretKey string
}

// stringList is a flag that may be given several times or as a
// comma-separated list.
type stringList []string

// String implements flag.Value.
func (l *stringList) String() string { return strings.Join(*l, ",") }

// Set implements flag.Value.
func (l *stringList) Set(value string) error {
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			*l = append(*l, item)
		}
	}
	return nil
}

// parseServerConfig builds the server configuration from, in order of
// precedence, command-line flags, CACTUSFS_* variables and defaults. Usage and
// flag errors are written to stderr. It is parseServerSettings without the
// record of where each value came from.
func parseServerConfig(args []string, getenv func(string) string, stderr io.Writer) (serverConfig, error) {
	cfg, _, err := parseServerSettings(args, getenv, stderr)
	return cfg, err
}

// parseServerSettings builds the server configuration from the settings of
// serverSettings: each has its default, then what its CACTUSFS_* variable
// says, then what its flag says. It returns the configuration and, by the
// name of the setting, where each value came from. Usage and flag errors are
// written to stderr.
func parseServerSettings(args []string, getenv func(string) string, stderr io.Writer) (serverConfig, settingSources, error) {
	var cfg serverConfig
	targets := settingTargets{cfg: &cfg}
	specs := serverSettings()
	sources := make(settingSources, len(specs))

	fs := flag.NewFlagSet("cactusfs server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	for _, spec := range specs {
		source, err := spec.declare(fs, &targets, getenv)
		if err != nil {
			return cfg, nil, err
		}
		sources[spec.Name] = source
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cfg, nil, err
		}
		return cfg, nil, errFlagParse
	}
	if fs.NArg() > 0 {
		return cfg, nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	fs.Visit(func(given *flag.Flag) { sources[given.Name] = cluster.SourceFlag })
	for _, spec := range specs {
		list, isList := spec.bind(&targets).(*stringList)
		if !isList || len(*list) > 0 {
			continue
		}
		// The flag was not given, or named nothing: fall back to the
		// variable.
		sources[spec.Name] = cluster.SourceDefault
		if err := list.Set(getenv(spec.Env)); err != nil {
			return cfg, nil, err
		}
		if len(*list) > 0 {
			sources[spec.Name] = cluster.SourceEnvironment
		}
	}
	cfg.Data, cfg.DriveLabels, cfg.BackupDirs = targets.data, targets.driveLabels, targets.backupDirs
	var err error
	if _, err = backupfs.ParseDirs(cfg.BackupDirs); err != nil {
		return cfg, nil, fmt.Errorf("backup-dir: %w", err)
	}
	if cfg.Roles, err = cluster.ParseRoles(targets.roles); err != nil {
		return cfg, nil, err
	}
	if cfg.Peers, err = parsePeers(targets.peers); err != nil {
		return cfg, nil, err
	}
	if cfg.EgressAllow, err = parseEgressAllow(targets.egressAllow); err != nil {
		return cfg, nil, err
	}
	if cfg.TrustedProxies, err = parseTrustedProxies(targets.trustedProxies); err != nil {
		return cfg, nil, err
	}
	cfg.ClientIPHeader = strings.ToLower(strings.TrimSpace(cfg.ClientIPHeader))
	if err := cfg.clientAddresses().Validate(); err != nil {
		return cfg, nil, fmt.Errorf("client-ip-header %q: want %s or %s", cfg.ClientIPHeader,
			adminapi.ClientIPHeaderForwardedFor, adminapi.ClientIPHeaderCFConnectingIP)
	}
	if err := cfg.LogLevel.UnmarshalText([]byte(targets.logLevel)); err != nil {
		return cfg, nil, fmt.Errorf("log level %q: want debug, info, warn or error", targets.logLevel)
	}
	cfg.ThrottleNotEnforced = !targets.throttleEnforce

	// What validate fills in for a setting nobody gave is derived: the
	// metadata directory inside the first drive, the addresses a node
	// advertises, the loopback address of a development listener.
	given := settingTexts(cfg, specs)
	if err := cfg.validate(); err != nil {
		return cfg, nil, err
	}
	for name, text := range settingTexts(cfg, specs) {
		if text != given[name] && sources[name] == cluster.SourceDefault {
			sources[name] = cluster.SourceDerived
		}
	}
	return cfg, sources, nil
}

// validateSessions rejects a lifetime, a grace or a cap of console sessions
// that is out of its range, naming the setting.
func (c *serverConfig) validateSessions() error {
	if c.SessionLifetime < minSessionLifetime || c.SessionLifetime > maxSessionLifetime {
		return fmt.Errorf("session-lifetime %s: must be between %s and %s",
			durationText(c.SessionLifetime), durationText(minSessionLifetime), durationText(maxSessionLifetime))
	}
	if c.SessionUploadGrace < minSessionGrace || c.SessionUploadGrace > maxSessionGrace {
		return fmt.Errorf("session-upload-grace %s: must be between %s and %s",
			durationText(c.SessionUploadGrace), durationText(minSessionGrace), durationText(maxSessionGrace))
	}
	if c.SessionLockMax < 0 || c.SessionLockMax > maxSessionLockMax {
		return fmt.Errorf("session-lock-max %s: must be between 0, which means that a session never locks, and %s",
			durationText(c.SessionLockMax), durationText(maxSessionLockMax))
	}
	return nil
}

// parseTrustedProxies parses the ranges of --trusted-proxies: each written
// from its first address, IPv4 as IPv4. A range of every address is
// refused: it would believe a header from anyone, which is what the
// setting exists to prevent.
func parseTrustedProxies(items []string) ([]netip.Prefix, error) {
	if len(items) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(items))
	for _, item := range items {
		prefix, err := netip.ParsePrefix(item)
		switch {
		case err != nil:
			return nil, fmt.Errorf("trusted-proxies %q: want ranges such as 10.0.0.0/8 or fd00::/8, separated by commas", item)
		case prefix != prefix.Masked():
			return nil, fmt.Errorf("trusted-proxies %q: write the range from its first address, %s", item, prefix.Masked())
		case prefix.Addr().Is4In6():
			return nil, fmt.Errorf("trusted-proxies %q: write a range of IPv4 addresses as IPv4", item)
		case prefix.Bits() == 0:
			return nil, fmt.Errorf("trusted-proxies %q: a range of every address would believe anyone; name the proxies' ranges", item)
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

// clientAddresses is how the admin listener decides the address a request
// comes from.
func (c serverConfig) clientAddresses() adminapi.ClientAddresses {
	return adminapi.ClientAddresses{TrustedProxies: slices.Clone(c.TrustedProxies), Header: c.ClientIPHeader}
}

// parseEgressAllow parses the ranges of --egress-allow. A range is written
// as its first address and its length - "10.0.0.0/8", not "10.1.2.3/8" - and
// a range of IPv4 addresses as IPv4: an IPv4 address written as IPv6 is
// judged as IPv4, and no IPv6 range admits it. A range of everything
// (0.0.0.0/0, ::/0) is refused: it opens loopback and link-local of every
// host at once. So is a range that could admit nothing
// (delivery.AllowAdmits) - 0.0.0.0/8, multicast, a metadata address - rather
// than taken for one that does something.
func parseEgressAllow(items []string) ([]netip.Prefix, error) {
	if len(items) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(items))
	for _, item := range items {
		prefix, err := netip.ParsePrefix(item)
		switch {
		case err != nil:
			return nil, fmt.Errorf("egress-allow %q: want ranges such as 127.0.0.1/32 or fe80::/10, separated by commas", item)
		case prefix != prefix.Masked():
			return nil, fmt.Errorf("egress-allow %q: write the range from its first address, %s", item, prefix.Masked())
		case prefix.Addr().Is4In6():
			return nil, fmt.Errorf("egress-allow %q: write a range of IPv4 addresses as IPv4", item)
		case prefix.Bits() == 0:
			return nil, fmt.Errorf("egress-allow %q: a range of every address is not allowed; name the ranges a receiver is in", item)
		case !delivery.AllowAdmits(prefix):
			return nil, fmt.Errorf("egress-allow %q: addresses that are never connected to, whatever is allowed", item)
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

// validateDelivery rejects a delivery timeout, a number of replication
// workers or a replication rate that is out of its range, naming the
// setting.
func (c *serverConfig) validateDelivery() error {
	if c.DeliveryTimeout < minDeliveryTimeout || c.DeliveryTimeout > maxDeliveryTimeout {
		return fmt.Errorf("delivery-timeout %s: must be between %s and %s",
			durationText(c.DeliveryTimeout), durationText(minDeliveryTimeout), durationText(maxDeliveryTimeout))
	}
	if c.NotificationAudit != delivery.ReportEach && c.NotificationAudit != delivery.ReportFailures {
		return fmt.Errorf("notification-audit %q: must be %s or %s", c.NotificationAudit, delivery.ReportEach, delivery.ReportFailures)
	}
	if c.BackgroundWorkers != 0 && (c.BackgroundWorkers < app.MinBackgroundWorkers || c.BackgroundWorkers > app.MaxBackgroundWorkers) {
		return fmt.Errorf("background-workers %d: must be 0 or between %d and %d",
			c.BackgroundWorkers, app.MinBackgroundWorkers, app.MaxBackgroundWorkers)
	}
	if c.ReplicationWorkers < minReplicationWorkers || c.ReplicationWorkers > maxReplicationWorkers {
		return fmt.Errorf("replication-workers %d: must be between %d and %d",
			c.ReplicationWorkers, minReplicationWorkers, maxReplicationWorkers)
	}
	if c.ReplicationRateMiB < 0 || c.ReplicationRateMiB > maxReplicationRateMiB {
		return fmt.Errorf("replication-rate-mib %d: must be between 0, which is no limit, and %d",
			c.ReplicationRateMiB, maxReplicationRateMiB)
	}
	return nil
}

// validateRaftTiming rejects Raft timers out of the bounds of ADR-0060 item
// 3, naming every variable a rule involves: the heartbeat from 100 ms to
// 2 s; the election from the heartbeat to 2 s; the leader lease from half the
// heartbeat, and at least 50 ms, to the heartbeat. A heartbeat raised on its
// own above the election is refused until the election is raised with it.
func (c *serverConfig) validateRaftTiming() error {
	heartbeat := fmt.Sprintf("raft-heartbeat-timeout (%s) %s", envRaftHeartbeat, durationText(c.RaftHeartbeatTimeout))
	election := fmt.Sprintf("raft-election-timeout (%s) %s", envRaftElection, durationText(c.RaftElectionTimeout))
	lease := fmt.Sprintf("raft-leader-lease-timeout (%s) %s", envRaftLease, durationText(c.RaftLeaderLeaseTimeout))
	floor := max(raftmeta.MinLeaderLease, c.RaftHeartbeatTimeout/2)
	switch {
	case c.RaftHeartbeatTimeout < raftmeta.MinHeartbeat || c.RaftHeartbeatTimeout > raftmeta.MaxTiming:
		return fmt.Errorf("%s: must be between %s and %s", heartbeat,
			durationText(raftmeta.MinHeartbeat), durationText(raftmeta.MaxTiming))
	case c.RaftElectionTimeout > raftmeta.MaxTiming:
		return fmt.Errorf("%s: must be at most %s", election, durationText(raftmeta.MaxTiming))
	case c.RaftElectionTimeout < c.RaftHeartbeatTimeout:
		return fmt.Errorf("%s is shorter than %s: the election must be at least the heartbeat; raise %s with %s",
			election, heartbeat, envRaftElection, envRaftHeartbeat)
	case c.RaftLeaderLeaseTimeout > c.RaftHeartbeatTimeout:
		return fmt.Errorf("%s is longer than %s: the lease must be at most the heartbeat; lower %s or raise %s",
			lease, heartbeat, envRaftLease, envRaftHeartbeat)
	case c.RaftLeaderLeaseTimeout < floor:
		return fmt.Errorf("%s is shorter than %s, half of %s and at least %s: a leader would step down while it is healthy; raise %s",
			lease, durationText(floor), heartbeat, durationText(raftmeta.MinLeaderLease), envRaftLease)
	}
	return nil
}

// metaTiming is the timing the metadata store is opened with: the settings,
// with each field of raftTiming that is not zero over its setting, and
// raftTiming's commit timeout, leader wait and trailing logs. A field that is
// zero in both keeps raftmeta's default.
func (c *serverConfig) metaTiming() raftmeta.Timing {
	t := c.raftTiming
	if t.Heartbeat == 0 {
		t.Heartbeat = c.RaftHeartbeatTimeout
	}
	if t.Election == 0 {
		t.Election = c.RaftElectionTimeout
	}
	if t.LeaderLease == 0 {
		t.LeaderLease = c.RaftLeaderLeaseTimeout
	}
	return t
}

// validate rejects configurations that would break a data-security rule and
// fills in the settings that derive from others.
func (c *serverConfig) validate() error {
	if c.DrainDelay < 0 {
		return fmt.Errorf("drain delay %s: must not be negative", c.DrainDelay)
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("shutdown timeout %s: must be positive", c.ShutdownTimeout)
	}
	if c.ScrubInterval < 0 || c.GCInterval < 0 || c.ScrubRateMiB < 0 || c.LifecycleInterval < 0 {
		return errors.New("scrub interval, scrub rate, lifecycle interval and garbage collection interval must not be negative")
	}
	if c.TLSReloadInterval < 0 || (c.TLSReloadInterval > 0 && c.TLSReloadInterval < nodetls.MinReloadInterval) {
		return fmt.Errorf("TLS reload interval %s: must be at least %s, or 0 to never reload",
			c.TLSReloadInterval, nodetls.MinReloadInterval)
	}
	if c.AccessFlushInterval < app.MinAccessFlushInterval {
		return fmt.Errorf("access flush interval %s: must be at least %s", c.AccessFlushInterval, app.MinAccessFlushInterval)
	}
	if c.GCGrace < minGCGrace {
		return fmt.Errorf("garbage collection grace period %s: must be at least %s", c.GCGrace, minGCGrace)
	}
	if err := c.validateSessions(); err != nil {
		return err
	}
	if c.PreviewMaxSizeMiB < minPreviewMaxSizeMiB || c.PreviewMaxSizeMiB > maxPreviewMaxSizeMiB {
		return fmt.Errorf("preview-max-size %d: must be between %d and %d (MiB)", c.PreviewMaxSizeMiB, minPreviewMaxSizeMiB, maxPreviewMaxSizeMiB)
	}
	if err := c.validateDelivery(); err != nil {
		return err
	}
	if err := c.validateRaftTiming(); err != nil {
		return err
	}
	if err := c.validateUpdates(buildinfo.Packaging()); err != nil {
		return err
	}
	if err := c.validateTransport(); err != nil {
		return err
	}
	if err := c.validateCluster(); err != nil {
		return err
	}
	if err := c.validateStorage(); err != nil {
		return err
	}
	if err := c.validateBackupDirs(); err != nil {
		return err
	}
	return c.validateSecrets()
}

// validateBackupDirs refuses a backup directory that is a drive or the
// metadata directory, or inside or around one. It runs after
// validateStorage, which settles both.
func (c *serverConfig) validateBackupDirs() error {
	dirs, err := backupfs.ParseDirs(c.BackupDirs)
	if err != nil {
		return fmt.Errorf("backup-dir: %w", err)
	}
	if err := dirs.Apart(append(slices.Clone(c.Data), c.MetaDir)); err != nil {
		return fmt.Errorf("backup-dir: %w", err)
	}
	return nil
}

// validateUpdates rejects settings of checking for releases and of
// installing one that cannot be honoured (ADR-0029). No error repeats the
// update source, which may hold what its owner keeps to themselves.
// packaging is how this binary was shipped (buildinfo.Packaging): the binary
// of an image never replaces itself.
func (c *serverConfig) validateUpdates(packaging string) error {
	if c.UpdateSource != "" {
		if err := github.CheckSourceURL(c.UpdateSource); err != nil {
			return fmt.Errorf("update-source: %w (the address of the releases JSON, such as %s)", err, defaultUpdateSourceExample)
		}
	} else if c.UpdateCA != "" || c.UpdateTrustedRoot != "" {
		return errors.New("update-ca and update-trusted-root are for update-source: set --update-source, or neither")
	}
	if c.UpdateCheckInterval < 0 || (c.UpdateCheckInterval > 0 && c.UpdateCheckInterval < app.MinUpdateCheckInterval) {
		return fmt.Errorf("update-check-interval %s: must be at least %s, or 0 to ask only when asked to",
			durationText(c.UpdateCheckInterval), durationText(app.MinUpdateCheckInterval))
	}
	if _, err := release.ParseChannel(c.UpdateChannel); err != nil {
		return fmt.Errorf("update-channel %q: want %s or %s", c.UpdateChannel, release.ChannelStable, release.ChannelPrerelease)
	}
	switch release.Mode(c.UpgradeMode) {
	case release.ModeOff, release.ModeKubernetes:
	case release.ModeBinary:
		if packaging == buildinfo.PackagingImage {
			return errors.New("upgrade-mode binary: this binary is the one of a container image, which is upgraded by " +
				"moving its nodes to another image, never by replacing itself: set upgrade-mode to off, or to kubernetes in a chart")
		}
		if c.UpdateSource == "" {
			return errors.New("upgrade-mode binary needs update-source: the binary installed is fetched from it")
		}
	default:
		return fmt.Errorf("upgrade-mode %q: want %s, %s or %s", c.UpgradeMode, release.ModeOff, release.ModeBinary, release.ModeKubernetes)
	}
	return nil
}

// defaultUpdateSourceExample is the update source of the product's own
// releases, as the documents name it. It is never a default: nothing is
// asked of anyone until an operator sets one.
const defaultUpdateSourceExample = "https://api.github.com/repos/albievan/cactusfs/releases"

// parsePeers parses the --peers list.
func parsePeers(list string) (map[string]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	peers := map[string]string{}
	for item := range strings.SplitSeq(list, ",") {
		id, address, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			return nil, fmt.Errorf("peer %q: want id=host:port", item)
		}
		if err := cluster.ValidateNodeID(id); err != nil {
			return nil, fmt.Errorf("peer %q: %w", item, err)
		}
		if host, _, err := net.SplitHostPort(address); err != nil || host == "" {
			return nil, fmt.Errorf("peer %q: address %q: want host:port", item, address)
		}
		if _, dup := peers[id]; dup {
			return nil, fmt.Errorf("peer %s is listed twice", id)
		}
		peers[id] = address
	}
	return peers, nil
}

// clustered reports whether the node is a member of a cluster.
func (c *serverConfig) clustered() bool {
	return len(c.Peers) > 0
}

// validateCluster checks what a member of a cluster needs: a name, its place
// in the list of peers, and a certificate - there is no node RPC and no Raft
// transport without mutual TLS, in development mode either.
func (c *serverConfig) validateCluster() error {
	if c.NodeID != "" {
		if err := cluster.ValidateNodeID(c.NodeID); err != nil {
			return err
		}
	}
	if !c.clustered() {
		if c.NodeTLSCert != "" || c.NodeTLSKey != "" || c.NodeTLSCA != "" || c.AdvertiseRPC != "" || c.AdvertiseRaft != "" {
			return errors.New("node certificates and advertised addresses are for members of a cluster: set --peers")
		}
		if !slices.Equal(c.Roles, cluster.AllRoles()) {
			return errors.New("a node on its own has every role: --roles is for members of a cluster (set --peers)")
		}
		return nil
	}
	if c.NodeID == "" {
		return errors.New("a member of a cluster needs a name: set --node-id")
	}
	own, listed := c.Peers[c.NodeID]
	if !listed {
		return fmt.Errorf("--peers must list every node of the cluster, this one (%s) included", c.NodeID)
	}
	if c.NodeTLSCert == "" || c.NodeTLSKey == "" || c.NodeTLSCA == "" {
		return errors.New("nodes of a cluster talk to each other over mutual TLS only: " +
			"set --node-tls-cert, --node-tls-key and --node-tls-ca")
	}
	if c.AdvertiseRPC == "" {
		c.AdvertiseRPC = own
	}
	host, _, err := net.SplitHostPort(c.AdvertiseRPC)
	if err != nil || host == "" {
		return fmt.Errorf("advertised RPC address %q: want host:port", c.AdvertiseRPC)
	}
	for name, addr := range map[string]string{"RPC": c.RPCAddr, "Raft": c.RaftAddr} {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return fmt.Errorf("%s address %q: %w", name, addr, err)
		}
	}
	if c.AdvertiseRaft == "" {
		_, port, _ := net.SplitHostPort(c.RaftAddr)
		c.AdvertiseRaft = net.JoinHostPort(host, port)
	}
	if h, _, err := net.SplitHostPort(c.AdvertiseRaft); err != nil || h == "" {
		return fmt.Errorf("advertised Raft address %q: want host:port", c.AdvertiseRaft)
	}
	return nil
}

// validateTransport enforces encryption in transit: TLS, or development
// plaintext on a loopback address only.
func (c *serverConfig) validateTransport() error {
	if !c.DevPlaintext && (c.TLSCert == "" || c.TLSKey == "") {
		return errors.New("TLS is required: set --tls-cert and --tls-key " +
			"(--dev-plaintext serves HTTP on loopback for development only)")
	}
	if c.DevPlaintext && (c.TLSCert != "" || c.TLSKey != "") {
		return errors.New("--dev-plaintext cannot be combined with --tls-cert or --tls-key")
	}
	for name, addr := range map[string]*string{"admin": &c.AdminAddr, "S3": &c.S3Addr} {
		host, port, err := net.SplitHostPort(*addr)
		if err != nil {
			return fmt.Errorf("%s address %q: %w", name, *addr, err)
		}
		if !c.DevPlaintext {
			continue
		}
		if host == "" {
			host = loopbackHost
			*addr = net.JoinHostPort(host, port)
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("%s address %q: --dev-plaintext listens on a loopback IP address only "+
				"(127.0.0.1 or ::1)", name, *addr)
		}
	}
	return nil
}

// validateStorage requires drives and an explicitly chosen KMS: there is no
// mode that stores data unencrypted.
func (c *serverConfig) validateStorage() error {
	switch storage := c.Roles.Has(cluster.RoleStorage); {
	case storage && len(c.Data) == 0:
		return errors.New("at least one drive is required: set --data <directory>")
	case !storage && len(c.Data) > 0:
		return errors.New("--data is for nodes with the storage role")
	case !storage && c.MetaDir == "":
		return errors.New("a node without drives needs a metadata directory: set --meta-dir")
	}
	seen := map[string]bool{}
	for i, dir := range c.Data {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("data directory %q: %w", dir, err)
		}
		if seen[abs] {
			return fmt.Errorf("data directory %q is listed twice", dir)
		}
		seen[abs] = true
		c.Data[i] = abs
	}
	if err := c.validateDriveLabels(); err != nil {
		return err
	}
	if c.MetaDir == "" {
		c.MetaDir = filepath.Join(c.Data[0], metaDirName)
	}
	switch c.KMS {
	case kmsLocal:
		if c.VaultAddr != "" || c.VaultKey != "" || c.VaultTokenFile != "" {
			return errors.New("the --vault-* settings are for --kms " + kmsVault)
		}
	case kmsVault:
		if c.VaultAddr == "" || c.VaultKey == "" || c.VaultTokenFile == "" {
			return errors.New("--kms " + kmsVault + " needs --vault-addr, --vault-key and --vault-token-file")
		}
		if c.KMSKeyFile != "" || c.KMSPassphraseFile != "" || c.secrets.kmsPassphrase != "" {
			return errors.New("the key file and passphrase settings are for --kms " + kmsLocal)
		}
		return nil
	case "":
		return errors.New("a key management service must be chosen: set --kms " + kmsVault + " for HashiCorp Vault Transit or --kms " +
			kmsLocal + " for a sealed local key file (there is no unencrypted mode)")
	default:
		return fmt.Errorf("unknown key management service %q: want %q or %q", c.KMS, kmsVault, kmsLocal)
	}
	if c.KMSKeyFile == "" {
		if c.clustered() {
			// Every node must open the same key; one made here would be
			// this node's alone.
			return errors.New("the nodes of a cluster share one KMS key: set --kms-key-file to the key file " +
				"they all have (\"cactusfs dev-init\" writes one for development)")
		}
		c.KMSKeyFile = filepath.Join(c.MetaDir, kmsKeyFileName)
	}
	return nil
}

// validateDriveLabels checks the labels of the drives: none, or one for each
// data directory, each a name and nothing else.
func (c *serverConfig) validateDriveLabels() error {
	if len(c.DriveLabels) == 0 {
		return nil
	}
	if len(c.DriveLabels) != len(c.Data) {
		return fmt.Errorf("--drive-labels names %d volumes for %d data directories: give one label for each --data entry, "+
			"in the same order, or none", len(c.DriveLabels), len(c.Data))
	}
	for i, label := range c.DriveLabels {
		if !validDriveLabel(label) {
			return fmt.Errorf("drive label %d (%q): want 1 to %d letters, digits, dots, underscores, slashes and hyphens",
				i+1, label, maxDriveLabel)
		}
	}
	return nil
}

func (c *serverConfig) validateSecrets() error {
	if err := c.validateRootSecrets(); err != nil {
		return err
	}
	if c.KMS == kmsVault {
		return nil
	}
	if c.secrets.kmsPassphrase != "" && c.KMSPassphraseFile != "" {
		return errors.New("set either $" + envKMSPhrase + " or --kms-passphrase-file, not both")
	}
	if c.secrets.kmsPassphrase == "" && c.KMSPassphraseFile == "" {
		return errors.New("the local KMS needs a passphrase: set $" + envKMSPhrase + " or --kms-passphrase-file")
	}
	return nil
}

// validateRootSecrets checks how the root credentials are given: each part
// from its variable or from its file, not both, and both parts or neither.
func (c *serverConfig) validateRootSecrets() error {
	if c.secrets.rootAccessKey != "" && c.RootAccessKeyFile != "" {
		return errors.New("set either $" + envRootKeyID + " or --root-access-key-file, not both")
	}
	if c.secrets.rootSecretKey != "" && c.RootSecretKeyFile != "" {
		return errors.New("set either $" + envRootKeyValue + " or --root-secret-key-file, not both")
	}
	id := c.secrets.rootAccessKey != "" || c.RootAccessKeyFile != ""
	secret := c.secrets.rootSecretKey != "" || c.RootSecretKeyFile != ""
	if id != secret {
		return errors.New("set both the root access key ($" + envRootKeyID + " or --root-access-key-file) and the root secret key ($" +
			envRootKeyValue + " or --root-secret-key-file), or neither")
	}
	return nil
}

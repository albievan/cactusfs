package main

import (
	"flag"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/adapters/nodetls"
	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/release"
)

// The groups settings are listed under, in the order the documents print
// them.
const (
	groupListeners     = "listeners"
	groupStorage       = "storage"
	groupCluster       = "cluster"
	groupTLS           = "tls"
	groupKMS           = "kms"
	groupBootstrap     = "bootstrap"
	groupSessions      = "sessions"
	groupPreviews      = "previews"
	groupDelivery      = "delivery"
	groupMaintenance   = "maintenance"
	groupUpdates       = "updates"
	groupThrottling    = "throttling"
	groupObservability = "observability"
)

// settingGroup is one heading of the settings documents.
type settingGroup struct {
	// Name is the group as a setting names it; Title is the heading.
	Name, Title string
}

// settingGroups returns the groups in the order they are printed in.
func settingGroups() []settingGroup {
	return []settingGroup{
		{Name: groupListeners, Title: "Listeners: where clients reach the node"},
		{Name: groupStorage, Title: "Storage: drives and the metadata directory"},
		{Name: groupCluster, Title: "Cluster: the node among its peers"},
		{Name: groupTLS, Title: "TLS: certificates of the listeners and of the node"},
		{Name: groupKMS, Title: "KMS: the key that wraps data keys"},
		{Name: groupBootstrap, Title: "Bootstrap: the root credentials of a new deployment"},
		{Name: groupSessions, Title: "Console sessions: how long one lasts, and what becomes of it while it uploads"},
		{Name: groupPreviews, Title: "Previews: how much of an object the console is sent to show"},
		{Name: groupDelivery, Title: "Delivery: outbound connections to notification targets and other sites"},
		{Name: groupMaintenance, Title: "Maintenance: background work"},
		{Name: groupUpdates, Title: "Updates: checking for releases, and installing one from the console"},
		{Name: groupThrottling, Title: "Throttling: limits on how fast callers send requests"},
		{Name: groupObservability, Title: "Observability: log, audit export and traces"},
	}
}

// settingTargets is where the settings are parsed into: the configuration,
// and the text of the few that are parsed further once the command line has
// been read.
type settingTargets struct {
	cfg *serverConfig
	// export is the configuration of "cactusfs export", whose settings are
	// declared as the server's are (exportSettings).
	export *exportConfig
	// cli is the configuration of the admin API client of "cactusfs
	// backup" (cliSettings).
	cli *cliConfig
	// data, driveLabels, egressAllow, trustedProxies and backupDirs are
	// lists; a list
	// is taken from the variable when its flag names nothing.
	data, driveLabels, egressAllow, trustedProxies, backupDirs stringList
	// roles, peers and logLevel are parsed after the flags, so that what is
	// wrong with one is reported as every other error of the configuration
	// is and not as a mistake of the command line.
	roles, peers, logLevel string
	// throttleEnforce is --throttle-enforce; the configuration holds its
	// opposite (ThrottleNotEnforced), whose zero value enforces.
	throttleEnforce bool
}

// settingSpec declares one setting of "cactusfs server": its flag, its
// variable, its default, what it is for and how much of it may be shown.
// serverSettings lists every one of them, once; the command line, the
// documents and what a node says of its settings are all made from that list.
type settingSpec struct {
	// Name is the name of the setting, which is that of its flag.
	Name string
	// Env is the variable: "CACTUSFS_" and the name in upper case, with
	// underscores.
	Env string
	// Flag reports whether the setting has a flag. A secret has none,
	// because a command line is visible to every user of the machine.
	Flag bool
	// Default is the value the binary has when it is told nothing, as text;
	// empty for a setting without one.
	Default string
	// Usage is what --help says, without the variable. A word in backquotes
	// names the value, as the flag package has it.
	Usage string
	// Doc is what the documents say where they say more than --help; empty,
	// they say Usage.
	Doc string
	// DefaultNote is what the documents say of a setting whose value, when
	// none is given, is worked out or required rather than fixed.
	DefaultNote string
	// Group is the heading the setting is listed under.
	Group string
	Kind  cluster.SettingKind
	Scope cluster.SettingScope
	// bind returns where the setting is kept: a *string, *bool,
	// *time.Duration, *int or *stringList.
	bind func(*settingTargets) any
}

// settingSources records how the value of each setting arrived, by name.
type settingSources map[string]cluster.SettingSource

// durationText writes a duration as it is typed: "24h", not "24h0m0s".
func durationText(d time.Duration) string {
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}

// serverSettings returns every setting of "cactusfs server", in the order
// the documents list them. --help sorts them by name.
func serverSettings() []settingSpec {
	plain, path, url := cluster.SettingPlain, cluster.SettingPath, cluster.SettingURL
	secret, secretFile := cluster.SettingSecret, cluster.SettingSecretFile
	node, all := cluster.ScopeNode, cluster.ScopeCluster
	return []settingSpec{
		// Listeners.
		{
			Name: "s3-addr", Env: envS3Addr, Flag: true, Default: defaultS3Addr, Group: groupListeners, Kind: plain, Scope: node,
			Usage: "listen `address` of the S3 API",
			bind:  func(t *settingTargets) any { return &t.cfg.S3Addr },
		},
		{
			Name: "admin-addr", Env: envAdminAddr, Flag: true, Default: defaultAdminAddr, Group: groupListeners, Kind: plain, Scope: node,
			Usage: "listen `address` of the admin listener",
			Doc:   "listen address of the admin listener: probes, `/metrics`, the management API, Swagger UI and the console",
			bind:  func(t *settingTargets) any { return &t.cfg.AdminAddr },
		},
		{
			Name: "s3-domain", Env: envS3Domain, Flag: true, Group: groupListeners, Kind: plain, Scope: all,
			Usage: "`domain` for virtual-hosted-style requests, <bucket>.<domain>",
			bind:  func(t *settingTargets) any { return &t.cfg.S3Domain },
		},
		{
			Name: "region", Env: envRegion, Flag: true, Group: groupListeners, Kind: plain, Scope: all, DefaultNote: "`us-east-1`",
			Usage: "`region` name reported to S3 clients; default us-east-1",
			bind:  func(t *settingTargets) any { return &t.cfg.Region },
		},
		{
			Name: "trusted-proxies", Env: envTrustedProxies, Flag: true, Group: groupListeners, Kind: plain, Scope: node,
			DefaultNote: "none: the address of a request is its TCP peer's",
			Usage: "`ranges` (CIDRs, separated by commas) of the proxies in front of the admin listener - Cloudflare, Traefik, " +
				"a load balancer - from which --client-ip-header is believed; none by default",
			Doc: "ranges (CIDRs, separated by commas, such as `10.0.0.0/8`) of the proxies in front of the admin listener - " +
				"Cloudflare, Traefik, a load balancer. Only from a TCP peer in one of them is the header `client-ip-header` names " +
				"read, so that the audit trail, the per-address limits of sign-in and password reset, the `aws:SourceIp` " +
				"condition and the IP address recorded of a download name the client and not the proxy. Empty, the default, reads " +
				"no header. Name only proxies that set or overwrite the header: a client that reaches the listener through any other " +
				"path can write it. `0.0.0.0/0` and `::/0` are refused. The S3 listener always takes the TCP peer",
			bind: func(t *settingTargets) any { return &t.trustedProxies },
		},
		{
			Name: "client-ip-header", Env: envClientIPHeader, Flag: true, Default: adminapi.ClientIPHeaderForwardedFor,
			Group: groupListeners, Kind: plain, Scope: node,
			Usage: "the `header` a trusted proxy names the client in: x-forwarded-for or cf-connecting-ip; read only from " +
				"--trusted-proxies",
			Doc: "the header a trusted proxy (`trusted-proxies`) names the client in: `x-forwarded-for`, read from the right - " +
				"the first address that is not a trusted proxy is the client, so that what a client writes at the left is never " +
				"believed - or `cf-connecting-ip`, Cloudflare's one address. Read only from a TCP peer in `trusted-proxies`",
			bind: func(t *settingTargets) any { return &t.cfg.ClientIPHeader },
		},
		{
			Name: "drain-delay", Env: envDrainDelay, Flag: true, Default: "0s", Group: groupListeners, Kind: plain, Scope: node,
			Usage: "on shutdown, keep serving this long with /readyz answering 503 before closing the listeners",
			bind:  func(t *settingTargets) any { return &t.cfg.DrainDelay },
		},
		{
			Name: "shutdown-timeout", Env: envShutdownTimeout, Flag: true, Default: durationText(defaultShutdownTimeout),
			Group: groupListeners, Kind: plain, Scope: node,
			Usage: "time allowed for in-flight requests to finish once the listeners have closed",
			bind:  func(t *settingTargets) any { return &t.cfg.ShutdownTimeout },
		},

		// Storage.
		{
			Name: "data", Env: envData, Flag: true, Group: groupStorage, Kind: path, Scope: node,
			DefaultNote: "required on a node that stores",
			Usage:       "drive `directory`; repeat the flag or separate directories with commas",
			bind:        func(t *settingTargets) any { return &t.data },
		},
		{
			Name: "drive-labels", Env: envDriveLabels, Flag: true, Group: groupStorage, Kind: plain, Scope: node,
			Usage: "what the deployment calls the volume behind each drive directory - a compose volume, a claim - as " +
				"`labels` separated by commas, one for each --data entry in the same order, or none; shown with the " +
				"node's settings and used for nothing else",
			bind: func(t *settingTargets) any { return &t.driveLabels },
		},
		{
			Name: "meta-dir", Env: envMetaDir, Flag: true, Group: groupStorage, Kind: path, Scope: node,
			DefaultNote: "`<first data directory>/" + metaDirName + "`",
			Usage:       "metadata `directory`; default <first data directory>/" + metaDirName,
			bind:        func(t *settingTargets) any { return &t.cfg.MetaDir },
		},
		{
			Name: "backup-dir", Env: envBackupDir, Flag: true, Group: groupStorage, Kind: path, Scope: node,
			DefaultNote: "none",
			Usage: "a directory a filesystem backup destination may name, as `name=/path`; repeat the flag or separate " +
				"them with commas",
			Doc: "the directories a filesystem backup destination may name on this node, each `name=/path`: the name " +
				"(1 to 63 lowercase letters, digits and hyphens) is what the destination says, and the absolute path " +
				"stays here (ADR-0058). Repeat the flag or separate them with commas. The directory must exist - a share " +
				"that is not mounted is not written into. A destination is reached from the nodes that declare its " +
				"name; another node asks one of them",
			bind: func(t *settingTargets) any { return &t.backupDirs },
		},
		{
			Name: "host-locations-file", Env: envHostLocations, Flag: true, Group: groupStorage, Kind: path, Scope: node,
			Usage: "`file` in which the deployment tells where this node's directories are on its server - lines of " +
				"directory, server and path, separated by tabs - read whenever the settings are asked for; " +
				"deploy/deploy.sh writes it",
			bind: func(t *settingTargets) any { return &t.cfg.HostLocationsFile },
		},
		{
			Name: "allow-drive-replacement", Env: envAllowReplace, Flag: true, Default: "false", Group: groupStorage, Kind: plain, Scope: node,
			Usage: "confirm that one empty drive replaces one missing drive at this start; permanent: the missing drive is " +
				"refused afterwards",
			bind: func(t *settingTargets) any { return &t.cfg.AllowDriveReplacement },
		},

		// Cluster.
		{
			Name: "node-id", Env: envNodeID, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			DefaultNote: "generated on a node on its own",
			Usage: "`name` of this node: lowercase letters, digits and hyphens; required in a cluster, where it must be " +
				"the name in the node certificate",
			bind: func(t *settingTargets) any { return &t.cfg.NodeID },
		},
		{
			Name: "roles", Env: envRoles, Flag: true, Group: groupCluster, Kind: plain, Scope: node, DefaultNote: "all",
			Usage: "`roles` of this node: gateway, meta, storage, console; default all",
			Doc:   "roles of this node: gateway, meta, storage, console; default all. For members of a cluster only: a node on its own has every role",
			bind:  func(t *settingTargets) any { return &t.roles },
		},
		{
			Name: "peers", Env: envPeers, Flag: true, Group: groupCluster, Kind: plain, Scope: all,
			Usage: "every node of the cluster, this one included, as `id=host:port` of its node RPC, separated by commas; " +
				"makes the node a member of a cluster",
			bind: func(t *settingTargets) any { return &t.peers },
		},
		{
			Name: "rpc-addr", Env: envRPCAddr, Flag: true, Default: defaultRPCAddr, Group: groupCluster, Kind: plain, Scope: node,
			Usage: "listen `address` of node RPC",
			bind:  func(t *settingTargets) any { return &t.cfg.RPCAddr },
		},
		{
			Name: "raft-addr", Env: envRaftAddr, Flag: true, Default: defaultRaftAddr, Group: groupCluster, Kind: plain, Scope: node,
			Usage: "listen `address` of the Raft transport",
			bind:  func(t *settingTargets) any { return &t.cfg.RaftAddr },
		},
		{
			Name: "advertise-rpc", Env: envAdvertiseRPC, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			DefaultNote: "the node's entry in `--peers`",
			Usage:       "`host:port` at which other nodes reach this node's RPC; default its entry in --peers",
			bind:        func(t *settingTargets) any { return &t.cfg.AdvertiseRPC },
		},
		{
			Name: "advertise-raft", Env: envAdvertiseRaft, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			DefaultNote: "the host of `--advertise-rpc`, the port of `--raft-addr`",
			Usage: "`host:port` at which other nodes reach this node's Raft transport; default the host of " +
				"--advertise-rpc with the port of --raft-addr",
			bind: func(t *settingTargets) any { return &t.cfg.AdvertiseRaft },
		},
		{
			Name: "topology-region", Env: envTopologyRegion, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			Usage: "`region` this node is in, for placement",
			bind:  func(t *settingTargets) any { return &t.cfg.Labels.Region },
		},
		{
			Name: "topology-zone", Env: envTopologyZone, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			Usage: "`zone` this node is in, for placement",
			bind:  func(t *settingTargets) any { return &t.cfg.Labels.Zone },
		},
		{
			Name: "topology-rack", Env: envTopologyRack, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			Usage: "`rack` this node is in, for placement",
			bind:  func(t *settingTargets) any { return &t.cfg.Labels.Rack },
		},
		{
			Name: "topology-host", Env: envTopologyHost, Flag: true, Group: groupCluster, Kind: plain, Scope: node,
			Usage: "`host` this node runs on, for placement",
			bind:  func(t *settingTargets) any { return &t.cfg.Labels.Host },
		},
		{
			Name: "raft-heartbeat-timeout", Env: envRaftHeartbeat, Flag: true, Default: durationText(raftmeta.DefaultTiming().Heartbeat),
			Group: groupCluster, Kind: plain, Scope: all,
			Usage: "how long a follower goes without hearing from the metadata leader before it stands for election, " +
				"from 100ms to 2s; change it with the election and the lease, alike on every node",
			Doc: "how long a follower of the metadata group goes without hearing from the leader before it stands for " +
				"election, from `100ms` to `2s` (ADR-0060). A dead leader is noticed within about three times this; at the cap " +
				"a failover can take up to about 10s, during which operations may fail as unavailable. On a loaded or " +
				"virtualised host whose leaders step down without cause, change it together with `raft-election-timeout` and " +
				"`raft-leader-lease-timeout`, in one rolling restart, one node at a time, keeping every node's lease at most " +
				"every node's heartbeat: one roll at most doubles or halves the heartbeat, with the lease half of it (`1s`/`1s`/" +
				"`500ms` to `2s`/`2s`/`1s`)",
			bind: func(t *settingTargets) any { return &t.cfg.RaftHeartbeatTimeout },
		},
		{
			Name: "raft-election-timeout", Env: envRaftElection, Flag: true, Default: durationText(raftmeta.DefaultTiming().Election),
			Group: groupCluster, Kind: plain, Scope: all,
			Usage: "how long a candidate for metadata leader waits for votes, and the limit of a hand-over; from the " +
				"heartbeat timeout to 2s",
			Doc: "how long a candidate for leader of the metadata group waits for votes, and how long a hand-over of the " +
				"leadership may take; from `raft-heartbeat-timeout` to `2s` (ADR-0060). Changed with the heartbeat and the lease",
			bind: func(t *settingTargets) any { return &t.cfg.RaftElectionTimeout },
		},
		{
			Name: "raft-leader-lease-timeout", Env: envRaftLease, Flag: true, Default: durationText(raftmeta.DefaultTiming().LeaderLease),
			Group: groupCluster, Kind: plain, Scope: all,
			Usage: "how long the metadata leader keeps leading without hearing from a quorum; from half the heartbeat " +
				"timeout, and at least 50ms, to the heartbeat timeout",
			Doc: "how long the leader of the metadata group keeps leading without hearing from a quorum before it steps " +
				"down; from half of `raft-heartbeat-timeout`, and at least `50ms`, to the heartbeat (ADR-0060). Every node's " +
				"lease must be at most the smallest heartbeat of any node, or two nodes may both run the leader's background " +
				"work for a moment: in a rolling change the new lease is at most the old heartbeat when raising, and the old " +
				"lease at most the new heartbeat when lowering",
			bind: func(t *settingTargets) any { return &t.cfg.RaftLeaderLeaseTimeout },
		},

		// TLS.
		{
			Name: "tls-cert", Env: envTLSCert, Flag: true, Group: groupTLS, Kind: path, Scope: node,
			DefaultNote: "required, unless `--dev-plaintext`",
			Usage:       "`path` of the PEM certificate chain",
			Doc:         "path of the PEM certificate chain of the S3 and admin listeners",
			bind:        func(t *settingTargets) any { return &t.cfg.TLSCert },
		},
		{
			Name: "tls-key", Env: envTLSKey, Flag: true, Group: groupTLS, Kind: secretFile, Scope: node,
			DefaultNote: "required, unless `--dev-plaintext`",
			Usage:       "`path` of the PEM private key",
			Doc:         "path of the PEM private key of that certificate",
			bind:        func(t *settingTargets) any { return &t.cfg.TLSKey },
		},
		{
			Name: "tls-reload-interval", Env: envTLSReload, Flag: true, Default: durationText(nodetls.DefaultReloadInterval),
			Group: groupTLS, Kind: plain, Scope: node,
			Usage: "how often the certificate and key files, the node's too, are read again, so that a certificate is replaced " +
				"without a restart; at least " + nodetls.MinReloadInterval.String() + ", 0 never reads them again; " +
				"the node CA is read at start only",
			Doc: "how often the certificate and key files, the node's too, are read again (at least `" +
				durationText(nodetls.MinReloadInterval) + "`; `0` never reads them again). A new pair that is valid is used for " +
				"new connections without a restart; one that is not is refused and logged, and the old one stays " +
				"(`cactusfs_tls_reload_pending` in `/metrics` is 1 while it does). The node CA is read at start only: a new CA " +
				"needs a restart. Rotation is not revocation: a replaced certificate and its key remain accepted by peers until " +
				"that certificate expires; for a compromised key, replace the node CA (a node that leaves the cluster is " +
				"revoked, ADR-0030, but only the node itself can ask to leave). The files must be regular " +
				"files (not pipes)",
			bind: func(t *settingTargets) any { return &t.cfg.TLSReloadInterval },
		},
		{
			Name: "dev-plaintext", Env: envDevPlaintext, Flag: true, Default: "false", Group: groupTLS, Kind: plain, Scope: node,
			Usage: "DEVELOPMENT ONLY: serve HTTP without TLS, on a loopback IP address only",
			bind:  func(t *settingTargets) any { return &t.cfg.DevPlaintext },
		},
		{
			Name: "node-tls-cert", Env: envNodeTLSCert, Flag: true, Group: groupTLS, Kind: path, Scope: node,
			DefaultNote: "required in a cluster",
			Usage:       "`path` of the node certificate for mutual TLS between nodes",
			bind:        func(t *settingTargets) any { return &t.cfg.NodeTLSCert },
		},
		{
			Name: "node-tls-key", Env: envNodeTLSKey, Flag: true, Group: groupTLS, Kind: secretFile, Scope: node,
			DefaultNote: "required in a cluster",
			Usage:       "`path` of the node certificate's private key",
			bind:        func(t *settingTargets) any { return &t.cfg.NodeTLSKey },
		},
		{
			Name: "node-tls-ca", Env: envNodeTLSCA, Flag: true, Group: groupTLS, Kind: path, Scope: node,
			DefaultNote: "required in a cluster",
			Usage:       "`path` of the CA certificate that issues the cluster's node certificates, and nothing else",
			bind:        func(t *settingTargets) any { return &t.cfg.NodeTLSCA },
		},

		// KMS.
		{
			Name: "kms", Env: envKMS, Flag: true, Group: groupKMS, Kind: plain, Scope: all, DefaultNote: "required",
			Usage: "key management `service`: \"" + kmsVault + "\" for HashiCorp Vault Transit, \"" + kmsLocal +
				"\" for a sealed local key file; there is no default",
			Doc: "key management service: `" + kmsVault + "` for HashiCorp Vault Transit, `" + kmsLocal +
				"` for a sealed local key file. There is no default and no unencrypted mode",
			bind: func(t *settingTargets) any { return &t.cfg.KMS },
		},
		{
			Name: "kms-key-file", Env: envKMSKeyFile, Flag: true, Group: groupKMS, Kind: secretFile, Scope: node,
			DefaultNote: "`<metadata directory>/" + kmsKeyFileName + "`; required in a cluster",
			Usage:       "`path` of the local KMS key file; default <metadata directory>/" + kmsKeyFileName,
			bind:        func(t *settingTargets) any { return &t.cfg.KMSKeyFile },
		},
		{
			Name: "kms-passphrase", Env: envKMSPhrase, Group: groupKMS, Kind: secret, Scope: node,
			DefaultNote: "required with the local KMS, or `--kms-passphrase-file`",
			Usage:       "passphrase that opens the local KMS key file",
			bind:        func(t *settingTargets) any { return &t.cfg.secrets.kmsPassphrase },
		},
		{
			Name: "kms-passphrase-file", Env: envKMSPhraseFile, Flag: true, Group: groupKMS, Kind: secretFile, Scope: node,
			Usage: "`path` of a file holding the local KMS passphrase, instead of $" + envKMSPhrase,
			bind:  func(t *settingTargets) any { return &t.cfg.KMSPassphraseFile },
		},
		{
			Name: "vault-addr", Env: envVaultAddr, Flag: true, Group: groupKMS, Kind: url, Scope: all,
			DefaultNote: "required with `--kms " + kmsVault + "`",
			Usage:       "`URL` of Vault, https://host:port",
			bind:        func(t *settingTargets) any { return &t.cfg.VaultAddr },
		},
		{
			Name: "vault-transit-mount", Env: envVaultMount, Flag: true, Group: groupKMS, Kind: plain, Scope: all,
			DefaultNote: "`transit`",
			Usage:       "`path` of Vault's Transit engine; default transit",
			bind:        func(t *settingTargets) any { return &t.cfg.VaultMount },
		},
		{
			Name: "vault-key", Env: envVaultKey, Flag: true, Group: groupKMS, Kind: plain, Scope: all,
			DefaultNote: "required with `--kms " + kmsVault + "`",
			Usage:       "`name` of the Transit key, of an AEAD type such as aes256-gcm96",
			bind:        func(t *settingTargets) any { return &t.cfg.VaultKey },
		},
		{
			Name: "vault-token-file", Env: envVaultAuthFile, Flag: true, Group: groupKMS, Kind: secretFile, Scope: node,
			DefaultNote: "required with `--kms " + kmsVault + "`",
			Usage:       "`path` of a file holding the Vault token; read at every use, so it can be renewed in place",
			bind:        func(t *settingTargets) any { return &t.cfg.VaultTokenFile },
		},
		{
			Name: "vault-ca-cert", Env: envVaultCACert, Flag: true, Group: groupKMS, Kind: path, Scope: node,
			DefaultNote: "the system's CAs",
			Usage:       "`path` of the CA certificate that issued Vault's certificate; default the system's CAs",
			bind:        func(t *settingTargets) any { return &t.cfg.VaultCACert },
		},
		{
			Name: "vault-server-name", Env: envVaultServerName, Flag: true, Group: groupKMS, Kind: plain, Scope: node,
			Usage: "`name` expected in Vault's certificate, when Vault is reached under another",
			bind:  func(t *settingTargets) any { return &t.cfg.VaultServerName },
		},
		{
			Name: "vault-namespace", Env: envVaultNamespace, Flag: true, Group: groupKMS, Kind: plain, Scope: all,
			Usage: "Vault Enterprise `namespace`",
			bind:  func(t *settingTargets) any { return &t.cfg.VaultNamespace },
		},

		// Bootstrap.
		{
			Name: "root-access-key", Env: envRootKeyID, Group: groupBootstrap, Kind: secret, Scope: node,
			DefaultNote: "generated, and shown once, by a new deployment",
			Usage:       "access key ID of the root credentials a new deployment begins with; set it together with $" + envRootKeyValue,
			bind:        func(t *settingTargets) any { return &t.cfg.secrets.rootAccessKey },
		},
		{
			Name: "root-secret-key", Env: envRootKeyValue, Group: groupBootstrap, Kind: secret, Scope: node,
			DefaultNote: "generated, and shown once, by a new deployment",
			Usage:       "secret key of the root credentials a new deployment begins with; set it together with $" + envRootKeyID,
			bind:        func(t *settingTargets) any { return &t.cfg.secrets.rootSecretKey },
		},
		{
			Name: "root-access-key-file", Env: envRootKeyIDFile, Flag: true, Group: groupBootstrap, Kind: secretFile, Scope: node,
			Usage: "`path` of a file holding the access key ID of the root credentials, instead of $" + envRootKeyID,
			bind:  func(t *settingTargets) any { return &t.cfg.RootAccessKeyFile },
		},
		{
			Name: "root-secret-key-file", Env: envRootKeyFile, Flag: true, Group: groupBootstrap, Kind: secretFile, Scope: node,
			Usage: "`path` of a file holding the secret key of the root credentials, instead of $" + envRootKeyValue,
			bind:  func(t *settingTargets) any { return &t.cfg.RootSecretKeyFile },
		},

		// Console sessions (ADR-0027). The same on every node: any gateway
		// may be asked what a session is.
		{
			Name: "session-lifetime", Env: envSessionLifetime, Flag: true, Default: durationText(app.DefaultSessionLifetime),
			Group: groupSessions, Kind: plain, Scope: all,
			Usage: "how long a console session lasts, from sign-in or from its last unlock, before it reaches its timeout",
			Doc: "how long a console session lasts, from sign-in or from its last unlock, before it reaches its timeout (`" +
				durationText(minSessionLifetime) + "` to `" + durationText(maxSessionLifetime) + "`). Nothing extends it: at the timeout " +
				"the user signs in again, or - while objects are being uploaded with the session - it is locked until the user's password unlocks it. " +
				"It must be the same on every node: any gateway may be asked what a session is",
			bind: func(t *settingTargets) any { return &t.cfg.SessionLifetime },
		},
		{
			Name: "session-upload-grace", Env: envSessionGrace, Flag: true, Default: durationText(app.DefaultSessionUploadGrace),
			Group: groupSessions, Kind: plain, Scope: all,
			Usage: "how long after its last upload a console session that is locked ends",
			Doc: "how long after its last upload a console session that is locked ends (`" + durationText(minSessionGrace) + "` to `" +
				durationText(maxSessionGrace) + "`). While a session uploads, each node it uploads through writes one entry to the metadata log in a third of this time. " +
				"It must be the same on every node",
			bind: func(t *settingTargets) any { return &t.cfg.SessionUploadGrace },
		},
		{
			Name: "session-lock-max", Env: envSessionLockMax, Flag: true, Default: durationText(app.DefaultSessionLockMax),
			Group: groupSessions, Kind: plain, Scope: all,
			Usage: "the longest a console session stays locked, counted from its timeout, whatever is being uploaded; 0: a session never locks",
			Doc: "the longest a console session that reached its timeout while it uploads stays locked - able to store objects and nothing else - " +
				"counted from the timeout, whatever is still being uploaded (at most `" + durationText(maxSessionLockMax) +
				"`); `0`: a session never locks, and ends at its timeout. It must be the same on every node: a gateway with a smaller value " +
				"takes for ended what another takes for locked, and the node that leads the metadata group removes session records by its own",
			bind: func(t *settingTargets) any { return &t.cfg.SessionLockMax },
		},

		// Previews (ADR-0028). The same on every node: a console behind a
		// load balancer may ask any gateway.
		{
			Name: "preview-max-size", Env: envPreviewMaxSize, Flag: true, Default: strconv.Itoa(defaultPreviewMaxSizeMiB),
			Group: groupPreviews, Kind: plain, Scope: all,
			Usage: "the largest object the console is sent to preview, in MiB, " + strconv.Itoa(minPreviewMaxSizeMiB) + " to " +
				strconv.Itoa(maxPreviewMaxSizeMiB) + "; of text, CSV and JSON the first MiB is sent whatever their size",
			Doc: "the largest object the console is sent to preview, in MiB (`" + strconv.Itoa(minPreviewMaxSizeMiB) + "` to `" +
				strconv.Itoa(maxPreviewMaxSizeMiB) + "`); a larger one is refused (413) before any of it is read, and can be downloaded. " +
				"Of text, CSV and JSON the first MiB is sent whatever their size. Every preview is a read of up to this much " +
				"from the drives; a caller has at most " + strconv.Itoa(app.PreviewsPerPrincipal) + " running at once and a node " +
				strconv.Itoa(app.PreviewsPerNode) + ". A console may ask any gateway",
			bind: func(t *settingTargets) any { return &t.cfg.PreviewMaxSizeMiB },
		},

		// Delivery (ADR-0023, ADR-0026). The same on every node: the node
		// that leads the metadata group delivers, and any node may lead.
		{
			Name: "egress-allow", Env: envEgressAllow, Flag: true, Group: groupDelivery, Kind: plain, Scope: all,
			DefaultNote: "none",
			Usage: "`ranges` (CIDRs, separated by commas) where the update source, a target or another site may be at a loopback or " +
				"link-local address - a mirror or a receiver on the node itself; never the metadata services of clouds; not 0.0.0.0/0 or ::/0",
			Doc: "ranges (CIDRs, separated by commas, such as `127.0.0.1/32`) where the update source (`update-source`, and every " +
				"address its downloads are redirected to), a notification target or another site may be at " +
				"an address that is otherwise never connected to: loopback, link-local, and the IPv6 ranges that stand for IPv4 " +
				"addresses by a gateway's rule (`::/96`, `64:ff9b:1::/48`, `2002::/16`, `::ffff:0:0:0/96`). Private ranges need no entry. " +
				"A range of every address (`0.0.0.0/0`, `::/0`) and one that could admit nothing (`0.0.0.0/8`, multicast) are refused. The addresses " +
				"of the metadata services of clouds (169.254.169.254, `fd00:ec2::254`, `fd20:ce::254`, 100.100.100.200) are never " +
				"connected to, whatever this holds; a range that is allowed is open with everything else in it, so allow the one " +
				"address a receiver has. The address a name resolves to is judged at every connect. It is read by the update source " +
				"(ADR-0029), by notification targets, the export of the audit trail included (ADR-0025), and by " +
				"replication to other sites (ADR-0026)",
			bind: func(t *settingTargets) any { return &t.egressAllow },
		},
		{
			Name: "delivery-timeout", Env: envDeliveryTimeout, Flag: true, Default: durationText(egress.DefaultResponseTimeout),
			Group: groupDelivery, Kind: plain, Scope: all,
			Usage: "how long a notification target or another site has to answer one request, once it is sent, and to make " +
				"progress reading or writing; read by notification targets and by replication",
			Doc: "how long a notification target or another site has to answer one request, once it is sent, and to make " +
				"progress reading or writing (`" +
				durationText(minDeliveryTimeout) + "` to `" + durationText(maxDeliveryTimeout) + "`); one that does not is tried " +
				"again later. Connecting and the TLS handshake have 5 seconds each besides. It is read by notification targets, the " +
				"export of the audit trail included (ADR-0025), and by replication to other sites (ADR-0026), where it bounds " +
				"each request of a version, not the whole version: a version may take as long as its size and replication-rate-mib need",
			bind: func(t *settingTargets) any { return &t.cfg.DeliveryTimeout },
		},
		{
			Name: "notification-audit", Env: envNotifyAudit, Flag: true, Default: delivery.ReportEach,
			Group: groupDelivery, Kind: plain, Scope: all,
			Usage: "which notifications sent to webhook and NATS targets are written to the audit trail: each, or failures",
			Doc: "which notifications sent to webhook and NATS targets are written to the audit trail (ADR-0057): `each` writes a " +
				"record of every notification a target took (`notification:Delivered`) or refused (`notification:Refused`), " +
				"`failures` only of those not delivered. Each record names the target, the origin of its endpoint and whether a " +
				"path is set - never the path, the subject, a secret or the body - and the bucket, key and version of the change; " +
				"it is written in the entry that acknowledges the notification, once. Where a run of failures begins " +
				"(`notification:Failed`) and a target stalls (`notification:Stalled`) is written either way, at most once a minute " +
				"a target. It is read by the node that leads, and written into what it acknowledges: set it alike on every node",
			bind: func(t *settingTargets) any { return &t.cfg.NotificationAudit },
		},
		{
			Name: "replication-workers", Env: envReplWorkers, Flag: true, Default: strconv.Itoa(defaultReplicationWorkers),
			Group: groupDelivery, Kind: plain, Scope: all,
			Usage: "how many versions are replicated to other sites at once, " + strconv.Itoa(minReplicationWorkers) + " to " +
				strconv.Itoa(maxReplicationWorkers) + "; never two versions of one object",
			Doc: "how many versions are replicated to other sites at once (`" + strconv.Itoa(minReplicationWorkers) + "` to `" +
				strconv.Itoa(maxReplicationWorkers) + "`), by the node that leads the metadata group; two versions of one object, " +
				"or a version and a later change of it, are never sent at once (ADR-0026)",
			bind: func(t *settingTargets) any { return &t.cfg.ReplicationWorkers },
		},
		{
			Name: "replication-rate-mib", Env: envReplRate, Flag: true, Default: "0",
			Group: groupDelivery, Kind: plain, Scope: all,
			Usage: "limit on the bytes replication sends to other sites, in MiB per second averaged over 10 seconds; 0 is no limit",
			Doc: "limit on the bytes replication sends to other sites, in MiB per second averaged over 10 seconds (at most `" +
				strconv.Itoa(maxReplicationRateMiB) + "`); `0` is no limit. It is held to over every 10 seconds, with no burst above " +
				"it: what all the versions being sent read together, by the node that leads (ADR-0026). An attempt at a version is given " +
				"a day, or the time its size takes at 64 KiB/s when that is longer - or at this rate shared by `replication-workers` " +
				"to each of the 256 targets a deployment can have, when that is slower still; a transfer that stops moving is ended by " +
				"`delivery-timeout`. A version that cannot be sent is tried again - one of parts from the parts that arrived, one sent " +
				"in one request from its start - and holds its target meanwhile",
			bind: func(t *settingTargets) any { return &t.cfg.ReplicationRateMiB },
		},

		// Maintenance.
		{
			Name: "scrub-interval", Env: envScrubInterval, Flag: true, Default: durationText(defaultScrubInterval),
			Group: groupMaintenance, Kind: plain, Scope: all,
			Usage: "pause between two passes of the scrubber, which verifies and heals every object; 0 disables it",
			bind:  func(t *settingTargets) any { return &t.cfg.ScrubInterval },
		},
		{
			Name: "scrub-rate-mib", Env: envScrubRate, Flag: true, Default: strconv.Itoa(defaultScrubRateMiB),
			Group: groupMaintenance, Kind: plain, Scope: all,
			Usage: "limit on how fast the scrubber reads, in MiB per second; 0 is no limit",
			bind:  func(t *settingTargets) any { return &t.cfg.ScrubRateMiB },
		},
		{
			Name: "lifecycle-interval", Env: envLifecycle, Flag: true, Default: durationText(defaultLifecycle),
			Group: groupMaintenance, Kind: plain, Scope: all,
			Usage: "pause between two passes of the worker that carries out the lifecycle rules of buckets; 0 disables it",
			bind:  func(t *settingTargets) any { return &t.cfg.LifecycleInterval },
		},
		{
			Name: "background-workers", Env: envBackground, Flag: true, Default: "0",
			Group: groupMaintenance, Kind: plain, Scope: node,
			Usage: "the most workers this node gives background work - bulk deletions - while it serves nothing else; " +
				"each upload in flight takes 4 of them and each download 2, down to one per activity; 0: four for each processor",
			Doc: "the most workers this node gives background work - bulk deletions, which go on after the browser is closed - " +
				"while it serves nothing else (`" + strconv.Itoa(app.MinBackgroundWorkers) + "` to `" + strconv.Itoa(app.MaxBackgroundWorkers) +
				"`, or `0` for four for each processor). Uploads come first and downloads next: each upload in flight takes 4 of them and each " +
				"download 2, and an activity always keeps one (PLAN Goal AG)",
			bind: func(t *settingTargets) any { return &t.cfg.BackgroundWorkers },
		},
		{
			Name: "gc-interval", Env: envGCInterval, Flag: true, Default: durationText(defaultGCInterval),
			Group: groupMaintenance, Kind: plain, Scope: node,
			Usage: "pause between two passes of the garbage collector for unreferenced shards; 0 disables it",
			bind:  func(t *settingTargets) any { return &t.cfg.GCInterval },
		},
		{
			Name: "gc-grace", Env: envGCGrace, Flag: true, Default: durationText(defaultGCGrace),
			Group: groupMaintenance, Kind: plain, Scope: all,
			Usage: "minimum age of an unreferenced shard before it is removed",
			Doc:   "minimum age of an unreferenced shard before it is removed (at least `" + durationText(minGCGrace) + "`)",
			bind:  func(t *settingTargets) any { return &t.cfg.GCGrace },
		},
		{
			Name: "access-flush-interval", Env: envAccessFlush, Flag: true, Default: durationText(app.DefaultAccessFlushInterval),
			Group: groupMaintenance, Kind: plain, Scope: node,
			Usage: "how often the downloads this node counted are recorded with the objects, at least " + app.MinAccessFlushInterval.String() +
				"; a node that crashes loses up to this much of the count",
			bind: func(t *settingTargets) any { return &t.cfg.AccessFlushInterval },
		},

		// Updates (ADR-0029). Off until an operator names a source: the
		// deployment asks nobody anything until then.
		{
			Name: "update-source", Env: envUpdateSource, Flag: true, Group: groupUpdates, Kind: url, Scope: all,
			DefaultNote: "none: nothing is asked",
			Usage: "`URL` of the releases JSON, https only, such as " + defaultUpdateSourceExample + " or a mirror; " +
				"releases are not checked for when empty",
			Doc: "address of the releases JSON - `" + defaultUpdateSourceExample + "`, or a mirror of it that answers as it does - " +
				"which the node asks what releases exist. `https` only, with no user information, query or fragment. " +
				"Nothing is asked of anyone while it is empty, the default. Who answers it decides what is offered, never what is " +
				"installed: a release is installed only when its signed lists verify against the trusted root, for its version",
			bind: func(t *settingTargets) any { return &t.cfg.UpdateSource },
		},
		{
			Name: "update-check-interval", Env: envUpdateInterval, Flag: true, Default: durationText(defaultUpdateInterval),
			Group: groupUpdates, Kind: plain, Scope: all,
			Usage: "how often the node asks the update source by itself, give or take a tenth; at least " +
				durationText(app.MinUpdateCheckInterval) + ", 0 only when asked to from the console",
			Doc: "how often the node asks the update source by itself, give or take a tenth, the first time within " +
				"5 minutes of its start (at least `" + durationText(app.MinUpdateCheckInterval) + "`; `0` only when asked to from the console). " +
				"A node asks at most once a minute, however it is asked",
			bind: func(t *settingTargets) any { return &t.cfg.UpdateCheckInterval },
		},
		{
			Name: "update-channel", Env: envUpdateChannel, Flag: true, Default: defaultUpdateChannel,
			Group: groupUpdates, Kind: plain, Scope: all,
			Usage: "which releases are offered: " + string(release.ChannelStable) + ", or " + string(release.ChannelPrerelease) +
				" for pre-releases too",
			bind: func(t *settingTargets) any { return &t.cfg.UpdateChannel },
		},
		{
			Name: "update-ca", Env: envUpdateCA, Flag: true, Group: groupUpdates, Kind: path, Scope: node,
			DefaultNote: "the system's CAs",
			Usage:       "`path` of a PEM file of the CA certificates the update source's certificate is verified against; default the system's CAs",
			bind:        func(t *settingTargets) any { return &t.cfg.UpdateCA },
		},
		{
			Name: "update-trusted-root", Env: envUpdateRoot, Flag: true, Group: groupUpdates, Kind: path, Scope: node,
			DefaultNote: "the root embedded in the binary",
			Usage:       "`path` of a Sigstore trusted_root.json that releases are verified against, instead of the one embedded in the binary",
			Doc: "path of a Sigstore `trusted_root.json` that the signatures of releases are verified against, instead of " +
				"the one embedded in the binary: for a node that has been offline across a rotation of Sigstore's keys. " +
				"A file that does not parse stops the node at start",
			bind: func(t *settingTargets) any { return &t.cfg.UpdateTrustedRoot },
		},
		{
			Name: "upgrade-mode", Env: envUpgradeMode, Flag: true, Default: defaultUpgradeMode,
			Group: groupUpdates, Kind: plain, Scope: node,
			Usage: "how a release is installed from the console: off (never; instructions are shown instead), binary " +
				"(the binary of a node on its own replaces itself) or kubernetes (the chart's nodes are moved to the release's image)",
			Doc: "how a release is installed from the console: `off` installs nothing and shows the commands to run instead; " +
				"`binary` replaces the binary of a node on its own and restarts it (needs `--update-source`; refused by the " +
				"binary of the container image); `kubernetes` moves the nodes of a chart to the release's image one at a " +
				"time, this node last (set by the chart's `upgrade.fromConsole.enabled`, which mounts the token it needs; " +
				"refused without it)",
			bind: func(t *settingTargets) any { return &t.cfg.UpgradeMode },
		},

		// Throttling (ADR-0059).
		{
			Name: "throttle-enforce", Env: envThrottleEnforce, Flag: true, Default: "true", Group: groupThrottling, Kind: plain, Scope: node,
			Usage: "enforce the deployment's throttling settings on this node; false lets every request through (break glass)",
			Doc: "enforce the deployment's throttling settings (Settings > Throttling, ADR-0059) on this node. `false` is break " +
				"glass: this node lets every request through whatever the settings say, says so in its log when it starts and " +
				"in the throttling status, and the other nodes go on enforcing",
			bind: func(t *settingTargets) any { return &t.throttleEnforce },
		},

		// Observability.
		{
			Name: "log-level", Env: envLogLevel, Flag: true, Default: defaultLogLevel, Group: groupObservability, Kind: plain, Scope: node,
			Usage: "minimum log `level`: debug, info, warn or error",
			bind:  func(t *settingTargets) any { return &t.logLevel },
		},
		{
			Name: "audit-export", Env: envAuditExport, Flag: true, Default: "false", Group: groupObservability, Kind: plain, Scope: node,
			Usage: "write every audit record to standard output as a JSON line with \"stream\":\"audit\"",
			bind:  func(t *settingTargets) any { return &t.cfg.AuditExport },
		},
		{
			Name: "otlp-endpoint", Env: envOTLPEndpoint, Flag: true, Group: groupObservability, Kind: url, Scope: node,
			Usage: "`URL` of an OTLP/HTTP trace collector; traces are not exported when empty",
			Doc: "URL of an OTLP/HTTP trace collector, `https` unless the host is a loopback IP address; traces are not exported " +
				"when empty. A URL with userinfo, a query or a fragment is refused: a credential does not belong in it, and a " +
				"credential for the collector is not a setting of CactusFS",
			bind: func(t *settingTargets) any { return &t.cfg.OTLPEndpoint },
		},
	}
}

// declare gives the setting its value from the variable, or else its
// default, and declares its flag, which wins over both when it is given. It
// returns where the value came from so far. A variable that is set to
// nothing counts as not set. A list is not read from its variable here: the
// variable is its value only when the flag names nothing, which is known
// once the command line has been read (see parseServerSettings).
func (s settingSpec) declare(fs *flag.FlagSet, targets *settingTargets, getenv func(string) string) (cluster.SettingSource, error) {
	raw, source := s.Default, cluster.SourceDefault
	if value := getenv(s.Env); value != "" {
		raw, source = value, cluster.SourceEnvironment
	}
	usage := s.Usage + " ($" + s.Env + ")"
	switch target := s.bind(targets).(type) {
	case *string:
		*target = raw
		if s.Flag {
			fs.StringVar(target, s.Name, raw, usage)
		}
	case *bool:
		value := false
		if raw != "" {
			parsed, err := strconv.ParseBool(raw)
			if err != nil {
				return "", fmt.Errorf("%s=%q: want true or false", s.Env, raw)
			}
			value = parsed
		}
		fs.BoolVar(target, s.Name, value, usage)
	case *time.Duration:
		var value time.Duration
		if raw != "" {
			parsed, err := time.ParseDuration(raw)
			if err != nil {
				return "", fmt.Errorf("%s=%q: want a duration such as 30s", s.Env, raw)
			}
			value = parsed
		}
		fs.DurationVar(target, s.Name, value, usage)
	case *int:
		value := 0
		if raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				return "", fmt.Errorf("%s=%q: want a whole number", s.Env, raw)
			}
			value = parsed
		}
		fs.IntVar(target, s.Name, value, usage)
	case *stringList:
		fs.Var(target, s.Name, usage)
		return cluster.SourceDefault, nil
	default:
		return "", fmt.Errorf("setting %s: nothing to keep a %T in", s.Name, target)
	}
	return source, nil
}

// secretPlaceholder stands for the value of a secret wherever settings are
// handled as text: what is known of a secret outside the configuration is
// whether it is set.
const secretPlaceholder = "(set)"

// text returns the value the setting has in targets, as it is typed. Of a
// secret, and of the path of a file that holds one, it returns
// secretPlaceholder when there is a value and never the value.
func (s settingSpec) text(targets *settingTargets) string {
	var text string
	switch target := s.bind(targets).(type) {
	case *string:
		text = *target
	case *bool:
		text = strconv.FormatBool(*target)
	case *time.Duration:
		text = durationText(*target)
	case *int:
		text = strconv.Itoa(*target)
	case *stringList:
		text = target.String()
	}
	if text != "" && (s.Kind == cluster.SettingSecret || s.Kind == cluster.SettingSecretFile) {
		return secretPlaceholder
	}
	return text
}

// settingTexts returns the value of every setting of a configuration, by
// name, as settingSpec.text gives it.
func settingTexts(cfg serverConfig, specs []settingSpec) map[string]string {
	targets := settingTargets{
		cfg: &cfg, data: cfg.Data, driveLabels: cfg.DriveLabels, backupDirs: cfg.BackupDirs, egressAllow: prefixesText(cfg.EgressAllow),
		trustedProxies: prefixesText(cfg.TrustedProxies),
		roles:          cfg.Roles.String(), peers: peersText(cfg.Peers), logLevel: strings.ToLower(cfg.LogLevel.String()),
		throttleEnforce: !cfg.ThrottleNotEnforced,
	}
	texts := make(map[string]string, len(specs))
	for _, spec := range specs {
		texts[spec.Name] = spec.text(&targets)
	}
	return texts
}

// prefixesText writes ranges as --egress-allow and --trusted-proxies take them, sorted and each
// once: the same ranges in another order are the same setting, and two
// nodes that list them differently do not differ.
func prefixesText(prefixes []netip.Prefix) stringList {
	if len(prefixes) == 0 {
		return nil
	}
	sorted := slices.Clone(prefixes)
	slices.SortFunc(sorted, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	sorted = slices.Compact(sorted)
	items := make(stringList, 0, len(sorted))
	for _, prefix := range sorted {
		items = append(items, prefix.String())
	}
	return items
}

// peersText writes the peers as --peers takes them, by node ID.
func peersText(peers map[string]string) string {
	items := make([]string, 0, len(peers))
	for _, id := range slices.Sorted(maps.Keys(peers)) {
		items = append(items, id+"="+peers[id])
	}
	return strings.Join(items, ",")
}

// shownSettings returns the settings of a configuration as they may be
// shown, each through cluster.NewSetting, which redacts it by its kind. The
// value of a secret, and the path of a file that holds one, never reach it:
// what it is given for those is secretPlaceholder (settingSpec.text).
//
// A configuration that was not parsed - one a test built by hand - has no
// record of where its values came from; they are then said to be defaults.
func shownSettings(cfg serverConfig) []cluster.Setting {
	specs := serverSettings()
	texts := settingTexts(cfg, specs)
	shown := make([]cluster.Setting, 0, len(specs))
	for _, spec := range specs {
		source := cfg.sources[spec.Name]
		if !source.Valid() {
			source = cluster.SourceDefault
		}
		flagName := ""
		if spec.Flag {
			flagName = spec.Name
		}
		shown = append(shown, cluster.NewSetting(spec.Name, spec.Env, flagName, spec.Group, spec.Kind, spec.Scope, source, texts[spec.Name]))
	}
	return shown
}

// maxDriveLabel bounds the label of a drive, in bytes.
const maxDriveLabel = 128

// validDriveLabel reports whether label can name a volume: 1 to 128 letters,
// digits, dots, underscores, slashes and hyphens - what the names of compose
// volumes and of claims are made of, and nothing a table or a log could be
// misled by.
func validDriveLabel(label string) bool {
	if label == "" || len(label) > maxDriveLabel {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !letter && c != '.' && c != '_' && c != '/' && c != '-' {
			return false
		}
	}
	return true
}

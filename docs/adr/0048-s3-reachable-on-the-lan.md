# ADR-0048: S3 reachable from the LAN by default, on every deployment target

- **Status:** proposed (2026-12-18, PLAN Goal AR). The defaults below are built; Albie
  confirms them or names stricter ones (threat-model open questions 93 and 94).
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0014 (the default console user), ADR-0015 (the Helm chart), ADR-0020
  (certificate rotation), ADR-0033 (the deployment script).
- **Amends:** ADR-0033 section 8 ("Reaching a deployment"): the S3 allow-list on
  Kubernetes has the default `any`, and the Docker targets publish S3 on every address;
  the admin port is unchanged.

## Context

Albie (2026-12-18): "make sure that the internal s3 ... is accessible from any remote
server on the LAN for any deployment on K8s, K3s, Docker CE, Docker Desktop etc."

A product may install this chart in a namespace of its own and use CactusFS as its S3
store at `https://<release>.<namespace>.svc.cluster.local:9000`; other servers of the
same LAN should reach the same S3 without extra steps. What each target did before this
ADR (the audit of Goal AR):

| Target | Listen | Published | Admitted | Certificate |
|---|---|---|---|---|
| Single binary | `:9000`, every address | the host's own | the host firewall | the operator's (`--tls-cert`); dev-init names localhost, loopback, node IDs, `--hosts` |
| `deploy/compose` by hand | `:9000` | `9000:9000`, every address | - | dev-init without `--hosts`: localhost, loopback, node1..4 only |
| `deploy.sh` dd, podman, ce, rancher (standalone) | `:9000` | `BIND` = `127.0.0.1` | - | dev-init with `TLS_HOSTS` |
| `deploy.sh` compose cluster | `:9000` | every address | - | dev-init with `TLS_HOSTS` |
| `deploy.sh` k8s, k3s | `:9000` | NodePort (cluster picks), `Local` | `K8S_S3_ALLOW_FROM` required, no default: an install with defaults was refused | dev-init with `TLS_HOSTS` |
| Helm chart, default values | `:9000` | ClusterIP | `clientsFrom: []`, nobody - not even pods of the cluster | `secrets.tls`, the operator's |

So S3 was on the LAN by default only in the single binary and the compose cluster;
the Docker targets kept it on the loopback, the deployment script refused a Kubernetes
install that did not name an allow-list, and the chart admitted nobody. Where S3 was
published, the development certificate named only localhost and the loopback unless
the operator had set `TLS_HOSTS` before the first install, so a LAN client could not
verify it.

## Decision

1. **S3 is reachable from the LAN by default; the admin port is not.** On every target S3
   listens and is published on every address. The admin API and console (port 9001,
   the user `admin`/`admin` of ADR-0014) keep their closed defaults: loopback on Docker
   targets and compose, a ClusterIP that nobody is admitted to on Kubernetes.
2. **Helm chart.** `service.type` defaults to `NodePort` with `service.nodePort: 30900`
   (used nowhere else in the chart; the deployment script and the `test/k8s` bench
   already use it). `networkPolicy.clientsFrom` defaults to every address, written as
   the halves `0.0.0.0/1`, `128.0.0.0/1`, `::/1`, `8000::/1` (a policy controller that
   keeps blocks in kernel sets cannot hold one of length 0; `docs/load-balancing.md`),
   and every pod of the cluster, `namespaceSelector: {}` (some controllers do not match
   pod addresses against `ipBlock`). `externalTrafficPolicy` stays unset - the cluster's
   `Cluster`: every node answers, and the client is seen with a node's address after
   source NAT, which the default ranges hold. The chart refuses `service.nodePort` and
   `adminService.nodePort` given the same port.
3. **Opt-out.** `service.type=ClusterIP`, `service.nodePort=null` and
   `networkPolicy.clientsFrom=[]` (or the peers of the operator's clients) is the
   chart's former posture. A product that installs the chart in its own namespace keeps
   its in-cluster name either way.
4. **Deployment script.** `K8S_SERVICE_TYPE` stays `NodePort` and `K8S_S3_ALLOW_FROM`
   defaults to `any`, rendered as the halves and, for S3 only, every pod. Because an
   empty setting is "not set", `none` is added (for `K8S_S3_ALLOW_FROM` only) to say
   nobody; a NodePort or LoadBalancer with `none` is refused as an empty list was. The
   `any` default is for a published Service only: with `K8S_SERVICE_TYPE=ClusterIP` a
   `K8S_S3_ALLOW_FROM` that is not said is `none`, as an empty one was before, and the
   run says so (consequences). The
   Docker targets' `BIND` defaults to `0.0.0.0`; in cluster mode, where `BIND` cannot be
   set, the default now says what compose does. `ADMIN_BIND` stays `127.0.0.1`.
   `K8S_NODE_PORT` stays empty (the cluster picks; `--status` lists it): a fixed port
   would collide on a shared cluster, which the chart's own default leaves to the
   operator.
5. **TLS names.** No plaintext S3 on the LAN, no verification turned off. The names a
   LAN client verifies are the operator's to give, and the tooling adds what it knows:
   - `cactusfs dev-init` reads `CACTUSFS_TLS_HOSTS` when `--hosts` is not given (the
     flag wins, as the server's flags do), refuses an entry that is neither an IP
     address nor a DNS name (a leading `*.` allowed over two labels or more, such as
     `*.s3.example.test`; never over one, such as `*.com`), and lists each name once.
   - `deploy/compose/compose.yaml` hands `CACTUSFS_TLS_HOSTS` from the shell or `.env`
     to its `init` service.
   - The deployment script's `TLS_HOSTS` is unchanged; with `CE_HOST` the server's
     HostName (`ssh -G`) is added to it, since a LAN client reaches the server by it.
     For this machine and for a cluster's nodes the script names nothing itself: their
     LAN addresses are not knowable without asking the operating system or the cluster
     in a way that differs per platform, and a wrong guess would be fixed in a
     certificate that cannot be reissued. The warning of an install that publishes S3
     with `TLS_HOSTS` empty stays.
   - The chart makes no certificate (`secrets.tls` is the operator's): its README says
     to name the node addresses there. No chart value lists names, because nothing in
     the chart would read it.
   - Every target says where the CA is (`s3-ca.pem`): the README, "Reaching S3 from the
     LAN".

## Consequences

- An install with default settings exposes S3 to the LAN, and on Kubernetes to every
  pod of the cluster. Every request is authenticated by SigV4 over TLS, anonymous access
  exists only where a bucket policy grants it, and authentication failures and denials
  are audited (threat model, "S3 published on the LAN by default").
- A release of the chart upgraded with default values changes its S3 Service from
  ClusterIP to NodePort 30900 and opens its NetworkPolicy; one that set `service` and
  `networkPolicy.clientsFrom` itself is unchanged. A second release in one cluster must
  name another `service.nodePort` or `null`, or the API server refuses its Service.
- A Kubernetes install of the deployment script whose env file says
  `K8S_SERVICE_TYPE=ClusterIP` and nothing for `K8S_S3_ALLOW_FROM` meant "nobody". With
  a plain `any` default the next `--install` would have opened it, silently, to every
  address and every pod of the cluster. So on a ClusterIP the unset value stays `none`,
  and the run prints that S3 admits no client from outside the deployment and how to
  open it. A warning on an existing deployment was the alternative; it was rejected as
  less safe (the change would still be made, only announced) and more complex (it needs
  the state of the deployment before the values are written). Fresh installs are
  unaffected: their type is `NodePort`, where `any` applies, and an install that already
  named a NodePort or LoadBalancer had to name its ranges, so none of them changes.
- A Docker deployment installed before keeps its published address until the next
  `--install`, which publishes S3 on every address unless the env file says
  `BIND=127.0.0.1`.
- A development certificate made before keeps its names: a LAN client verifies it only
  by a name it holds. Without a CA key it cannot be reissued; a certificate of the
  operator's own (`TLS_CERT_FILE`, `secrets.tls`) replaces it (ADR-0020).
- Some platforms put their own step between a published port and the LAN, which no
  setting of ours removes: a host firewall; Rancher Desktop and Podman machines that
  forward ports to the host's loopback unless configured otherwise; WSL 2 networking on
  Windows. The README names them.

## Alternatives

- **Keep S3 closed and document how to open it.** Rejected: the goal is "no extra
  steps", and the deployment script already refused a Kubernetes install without an
  allow-list, which is the opposite.
- **`externalTrafficPolicy: Local` in the chart's default.** Rejected for the chart:
  only nodes that run a ready gateway pod would answer the NodePort, so a LAN client
  pointed at another node would time out. The deployment script keeps `Local`, and its
  `--status` lists only the nodes that answer.
- **Discovering this machine's LAN addresses in the script.** Rejected for now: it
  needs `ip`, `ifconfig` or `ipconfig` per platform and guesses between interfaces
  (Docker's bridges, VPNs); open question 94.
- **A `LoadBalancer` default.** Rejected: it needs a load-balancer implementation that
  many on-prem clusters lack, and k3s's ServiceLB takes host ports of its own.

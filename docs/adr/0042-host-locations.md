# ADR-0042: Where a node's data is on its server

- **Status:** accepted (2026-12-14, PLAN Goal AI).
- **Deciders:** Albie (the goal), Claude (the design).

## Context

Albie asked for "the actual location on the server" of each node's data, so that a backup
job can be set up: `/var/lib/cactusfs/data1` mapped to `/data/xyz`. A node sees its
directories as its container shows them. Its table of mounts (`/proc/self/mountinfo`) says
what is mounted - the device - and where that directory lies *on that device* (the root of
the mount), but not where the device is mounted on the server. On the k3s server of
`cactusfs-only`, `/data` is a disk of its own (`/dev/sdb1`): the pod sees
`/k3s/local.volumes/pvc-…` on `/dev/sdb1`; the server has the directory at
`/data/k3s/local.volumes/pvc-…`. Only whoever made the volume knows that: Kubernetes (the
PersistentVolume's `hostPath` or `local` path), or the container engine (the volume's
`Mountpoint`).

## Decision

1. **Told by the deployment.** A node reads a file named by `--host-locations-file`
   (`CACTUSFS_HOST_LOCATIONS_FILE`) of lines `directory<TAB>server<TAB>path`, `#` comments
   and blank lines skipped; at most 64 KiB and 256 lines, every path absolute (POSIX or
   Windows), no control character; a line that is none is passed over and logged by its
   number, never its text. It is read again whenever it changed, at every question of the
   settings, so that it can be written after the node started.
2. **What a node says** for each drive and its metadata directory, `host` with its
   `source`: `deployment` (told: the path on `server`); else `mount` (the device and the
   path on it, from the table of mounts); `container-layer` (a directory on no volume);
   `directory` (a process on Windows or macOS, which runs in no container of ours: the
   directory itself). A Linux node does not claim its own directory as the server's path:
   whether it is in a container cannot be told reliably, and a wrong path for a backup job
   is worse than an honest "on /dev/sdb1 at …".
3. **Kubernetes.** The chart mounts the ConfigMap `<name>-host-locations` (a key a node)
   optional, and renders none. `deploy/deploy.sh` writes it once the pods are Ready, from
   the claims' PersistentVolumes (`spec.hostPath.path`, `spec.local.path`) and the node each
   pod runs on; a claim on a CSI volume has no directory on a server and is said instead.
   Only the PersistentVolumes bound to the claims are read, by name (`get`, never a list of
   the cluster's); a path that holds a byte that is not printable ASCII - a control
   character, which kubectl's JSON carries as an escape, or a byte of UTF-8 - is said and
   left out, never written altered; a volume not found (deleted meanwhile, a Lost claim) is
   said for its claim alone (`--ignore-not-found`). `--status` prints the mapping; `--uninstall` deletes
   the ConfigMap. A user who may not read those PersistentVolumes is told what to grant
   (`get` on `persistentvolumes`, in the ClusterRole of `--print-namespace`), and the
   install goes on.
4. **Docker, CE, Podman, Rancher Desktop, and compose clusters on them.**
   `deploy/deploy.sh` prints each volume's `Mountpoint` after an install and in `--status`
   - for a compose cluster each node's three volumes, by one listing by the deployment's
   label - and that on Docker Desktop, Podman machine and Rancher Desktop it is inside the
   engine's virtual machine. A `Mountpoint` that holds a byte that is not printable ASCII
   is not shown. It does not tell the nodes (putting a file into the config volume changes
   the custody of ADR-0033 §3): a node says what its mounts tell - for a named volume, the
   device and `…/volumes/<name>/_data` on it.
5. **Shown** in Settings > Platform > CactusFS Nodes, a Mapping section below Storage, and
   at `GET /api/v1/settings`, to a caller allowed `admin:GetSettings`. Never in a metric, a
   span or a log line. The node never opens a told path.
6. **Contracts** grow by one optional field each (`SettingsHostLocation`, `Volume.host = 6`
   in node RPC); a node of an older release is shown as not reporting a location. No Raft
   entry, no on-disk change.

## Consequences

- On `cactusfs-only` the Mapping shows `/var/lib/cactusfs/data1 → <k3s node>:/data/k3s/local.volumes/pvc-…`.
- A file copy of those directories is a backup only as a whole and at one moment: see
  README, Backing up.
- The kubelet brings a changed ConfigMap into a pod within about a minute.
- Whoever can write the ConfigMap can point a backup job at the wrong place: the source is
  shown, and every install writes it again.

## Alternatives considered

- **A pod annotation, or a value in the pod template**: an annotation dies with the pod
  (upgrades delete pods); a template value changes the revision and rolls every node.
- **The node reads PersistentVolumes itself**: cluster-scoped RBAC and a token in every pod.
- **An inline variable**: Kubernetes knows the paths only after the claims are bound,
  after the pods started.

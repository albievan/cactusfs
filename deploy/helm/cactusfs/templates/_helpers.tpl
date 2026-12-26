{{/* The release name, as it is: node IDs, Secrets and Services are named by it. */}}
{{- define "cactusfs.fullname" -}}
{{- .Release.Name -}}
{{- end -}}

{{/* The version that is deployed: the tag of the image - <version>-<build> -
     or the chart's appVersion when no tag is given; as a label value, so what
     a label may not hold is replaced and it is at most 63 characters. */}}
{{- define "cactusfs.version" -}}
{{- regexReplaceAll "[^A-Za-z0-9_.-]+" (.Values.image.tag | default .Chart.AppVersion | toString) "_" | trunc 63 | trimAll "-_." -}}
{{- end -}}

{{- define "cactusfs.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ include "cactusfs.version" . | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{/* Labels of pods: nothing that changes when only the chart does, or every
     node would be restarted by an upgrade that changes nothing of theirs.
     These select the pods; a pod also says the version it runs (see the
     StatefulSet), which changes when its image does and never selects. */}}
{{- define "cactusfs.selector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Whether a pool's roles include one; empty roles are all of them. */}}
{{- define "cactusfs.hasRole" -}}
{{- if or (not .roles) (has .role (splitList "," (.roles | replace " " ""))) -}}true{{- end -}}
{{- end -}}

{{/* The nodes of the cluster, as a JSON list of {id, pool index}. */}}
{{- define "cactusfs.nodes" -}}
{{- $full := include "cactusfs.fullname" . -}}
{{- $nodes := list -}}
{{- range $p, $pool := .Values.pools -}}
{{- range $i := until (int $pool.replicas) -}}
{{- $nodes = append $nodes (dict "id" (printf "%s-%s-%d" $full $pool.name $i) "pool" $p) -}}
{{- end -}}
{{- end -}}
{{- toJson $nodes -}}
{{- end -}}

{{/* The address of a node's pod inside the cluster. */}}
{{- define "cactusfs.host" -}}
{{- printf "%s-0.%s-nodes.%s.svc.%s" .id (include "cactusfs.fullname" .root) .root.Release.Namespace .root.Values.clusterDomain -}}
{{- end -}}

{{/* What must hold before anything is rendered. */}}
{{- define "cactusfs.validate" -}}
{{- $root := . -}}
{{- if or (gt (len .Release.Name) 40) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" .Release.Name)) -}}{{- fail (printf "the release name %q names every node: lower-case letters, digits and hyphens, at most 40 characters" .Release.Name) -}}{{- end -}}
{{- $voters := 0 -}}{{- $stores := 0 -}}{{- $gateways := 0 -}}{{- $total := 0 -}}{{- $names := dict -}}
{{- range .Values.pools -}}
{{- if not (kindIs "string" (.roles | default "")) -}}{{- fail (printf "pools: roles of pool %q is a string of names separated by commas" .name) -}}{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" (.name | default "")) -}}{{- fail (printf "pools: the name %q is not lower-case letters, digits and hyphens" (.name | default "")) -}}{{- end -}}
{{- if hasKey $names .name -}}{{- fail (printf "pools: two pools are named %q" .name) -}}{{- end -}}
{{- $_ := set $names .name true -}}
{{- if lt (int .replicas) 0 -}}{{- fail (printf "pools: pool %q has a negative number of replicas" .name) -}}{{- end -}}
{{- if gt (len (printf "%s-%s-%d" $root.Release.Name .name (int .replicas))) 52 -}}{{- fail (printf "pools: the node names of pool %q are longer than 52 characters" .name) -}}{{- end -}}
{{- range (splitList "," ((.roles | default "") | replace " " "")) -}}
{{- if and . (not (has . (list "gateway" "meta" "storage" "console"))) -}}{{- fail (printf "pools: %q is not a role (gateway, meta, storage, console)" .) -}}{{- end -}}
{{- end -}}
{{- $total = add $total (int .replicas) -}}
{{- if include "cactusfs.hasRole" (dict "roles" .roles "role" "meta") -}}{{- $voters = add $voters (int .replicas) -}}{{- end -}}
{{- if include "cactusfs.hasRole" (dict "roles" .roles "role" "storage") -}}{{- $stores = add $stores (int .replicas) -}}{{- end -}}
{{- if include "cactusfs.hasRole" (dict "roles" .roles "role" "gateway") -}}{{- $gateways = add $gateways (int .replicas) -}}{{- end -}}
{{- end -}}
{{- if lt (int $total) 1 -}}{{- fail "pools: the cluster has no node" -}}{{- end -}}
{{- /* Only a gateway serves S3 and the admin API: a cluster without one renders, starts and can be reached by nobody. */ -}}
{{- if lt (int $gateways) 1 -}}{{- fail "pools: no node has the role gateway; a cluster needs at least one to serve S3 and the admin API" -}}{{- end -}}
{{- if eq (int $total) 1 -}}
{{- range .Values.pools -}}{{- if and (gt (int .replicas) 0) .roles -}}{{- fail "pools: a node on its own has every role; leave its roles empty" -}}{{- end -}}{{- end -}}
{{- else -}}
{{- if not (or (eq (int $voters) 3) (eq (int $voters) 5)) -}}{{- fail (printf "pools: %d nodes vote in the metadata group; a cluster has 3 or 5" $voters) -}}{{- end -}}
{{- if lt (int $stores) 4 -}}{{- fail (printf "pools: %d nodes store; a cluster has at least 4" $stores) -}}{{- end -}}
{{- if and (eq .Values.kms.type "local") (not .Values.dev.localKMS) -}}{{- fail "kms.type=local on more than one node shares one key file between them: use Vault, or say dev.localKMS=true for a development cluster" -}}{{- end -}}
{{- end -}}
{{- if not (has .Values.kms.type (list "vault" "local")) -}}{{- fail "kms.type is vault or local" -}}{{- end -}}
{{- if not .Values.secrets.root -}}{{- fail "secrets.root: name the Secret with the root credentials (keys access-key, secret-key)" -}}{{- end -}}
{{- if not .Values.secrets.tls -}}{{- fail "secrets.tls: name the kubernetes.io/tls Secret of the S3 and admin listeners" -}}{{- end -}}
{{- if and (gt (int $total) 1) (not .Values.secrets.nodeCA) -}}{{- fail "secrets.nodeCA: name the Secret with the CA of node certificates (key ca.crt)" -}}{{- end -}}
{{- if eq .Values.kms.type "vault" -}}
{{- if or (not .Values.kms.vault.addr) (not .Values.kms.vault.key) (not .Values.kms.vault.tokenSecret) -}}{{- fail "kms.vault: addr, key and tokenSecret are required" -}}{{- end -}}
{{- if and .Values.networkPolicy.enabled (not .Values.networkPolicy.egressTo) -}}{{- fail "networkPolicy.egressTo: the nodes keep their keys in Vault and the policy lets them reach nothing: say where Vault is" -}}{{- end -}}
{{- else -}}
{{- if or (not .Values.kms.local.keyFileSecret) (not .Values.kms.local.passphraseSecret) -}}{{- fail "kms.local: keyFileSecret and passphraseSecret are required" -}}{{- end -}}
{{- end -}}
{{- include "cactusfs.egressRules" (dict "rules" .Values.networkPolicy.egressTo "key" "networkPolicy.egressTo") -}}
{{- include "cactusfs.backupValues" . -}}
{{- range $key := list "service" "adminService" -}}
{{- $policy := dig $key "externalTrafficPolicy" "" $root.Values.AsMap | toString -}}
{{- if not (has $policy (list "" "Local" "Cluster")) -}}{{- fail (printf "%s.externalTrafficPolicy is Local or Cluster, or empty, not %q" $key $policy) -}}{{- end -}}
{{- end -}}
{{- /* The S3 Service has a fixed nodePort by default (ADR-0048): an admin
     Service published on the same one could never be created. */ -}}
{{- $s3Port := include "cactusfs.nodePort" (dict "root" $root "key" "service") -}}
{{- if and $s3Port (eq $s3Port (include "cactusfs.nodePort" (dict "root" $root "key" "adminService"))) -}}{{- fail (printf "service.nodePort and adminService.nodePort are the same port, %s: a NodePort belongs to one Service" $s3Port) -}}{{- end -}}
{{- if and .Values.localVolumes.enabled (or (not .Values.localVolumes.basePath) (not .Values.localVolumes.nodeName)) -}}{{- fail "localVolumes: basePath and nodeName are required" -}}{{- end -}}
{{- if lt (int .Values.drives.count) 1 -}}{{- fail "drives.count is at least 1" -}}{{- end -}}
{{- if include "cactusfs.upgradeFromConsole" . -}}
{{- $cidrs := dig "upgrade" "fromConsole" "apiServer" "cidrs" list .Values.AsMap -}}
{{- if and .Values.networkPolicy.enabled (not $cidrs) -}}{{- fail "upgrade.fromConsole.apiServer.cidrs: an upgrade from the console goes through the Kubernetes API, and the NetworkPolicy lets the pods reach nothing: name the API server's addresses (the endpoints of the Service kubernetes in the namespace default)" -}}{{- end -}}
{{- range $cidrs -}}
{{- if not (regexMatch "^[0-9a-fA-F.:]+/[0-9]{1,3}$" (toString .)) -}}{{- fail (printf "upgrade.fromConsole.apiServer.cidrs: %q is not an address range (10.0.0.1/32)" (toString .)) -}}{{- end -}}
{{- end -}}
{{- $port := int (dig "upgrade" "fromConsole" "apiServer" "port" 6443 .Values.AsMap) -}}
{{- if or (lt $port 1) (gt $port 65535) -}}{{- fail "upgrade.fromConsole.apiServer.port is a port, 1 to 65535" -}}{{- end -}}
{{- end -}}
{{- if or (include "cactusfs.updateCA" .) (include "cactusfs.updateTrustedRoot" .) -}}
{{- $ca := include "cactusfs.updateCA" . -}}
{{- $root := include "cactusfs.updateTrustedRoot" . -}}
{{- range .Values.extraEnv -}}
{{- if and $ca (eq (toString .name) "CACTUSFS_UPDATE_CA") -}}{{- fail "extraEnv sets CACTUSFS_UPDATE_CA, and updates.caSecret sets it too: name the file one way only" -}}{{- end -}}
{{- if and $root (eq (toString .name) "CACTUSFS_UPDATE_TRUSTED_ROOT") -}}{{- fail "extraEnv sets CACTUSFS_UPDATE_TRUSTED_ROOT, and updates.trustedRootSecret sets it too: name the file one way only" -}}{{- end -}}
{{- end -}}
{{- $source := false -}}
{{- range .Values.extraEnv -}}{{- if eq (toString .name) "CACTUSFS_UPDATE_SOURCE" -}}{{- $source = true -}}{{- end -}}{{- end -}}
{{- if not $source -}}{{- fail "updates.caSecret and updates.trustedRootSecret are files of the update source, and a node with either and no source does not start: set CACTUSFS_UPDATE_SOURCE through extraEnv" -}}{{- end -}}
{{- end -}}
{{- end -}}

{{- /* cactusfs.egressRules refuses a list of egress rules (dict "rules"
     the list "key" its name in the values) unless each rule names peers and
     ports, nothing else. A rule without either would render `to: null` or
     `ports: null`, which a NetworkPolicy reads as every address or every
     port: the default deny would be gone by a typo (`port:` for `ports:`, a
     bare `cidr:`). */ -}}
{{- define "cactusfs.egressRules" -}}
{{- $rules := .rules -}}
{{- $key := .key -}}
{{- if not (kindIs "slice" ($rules | default list)) -}}{{- fail (printf "%s: a list of rules {to: [peers], ports: [numbers]}" $key) -}}{{- end -}}
{{- range $i, $rule := $rules -}}
{{- if not (kindIs "map" $rule) -}}{{- fail (printf "%s[%d]: a rule is {to: [peers], ports: [numbers]}" $key $i) -}}{{- end -}}
{{- range $k, $_ := $rule -}}
{{- if not (has $k (list "to" "ports")) -}}{{- fail (printf "%s[%d]: %q is not a field of a rule; a rule is {to: [peers], ports: [numbers]}, as {to: [{ipBlock: {cidr: 203.0.113.10/32}}], ports: [443]}" $key $i $k) -}}{{- end -}}
{{- end -}}
{{- $to := index $rule "to" -}}
{{- if or (not (kindIs "slice" $to)) (not $to) -}}{{- fail (printf "%s[%d].to: name the peers - without them the rule would let the pods reach every address" $key $i) -}}{{- end -}}
{{- range $to -}}
{{- if not (kindIs "map" .) -}}{{- fail (printf "%s[%d].to: a peer is an ipBlock, a podSelector or a namespaceSelector" $key $i) -}}{{- end -}}
{{- with index . "ipBlock" -}}
{{- if not (regexMatch "^[0-9a-fA-F.:]+/[0-9]{1,3}$" (toString (index . "cidr"))) -}}{{- fail (printf "%s[%d].to: %q is not an address range (203.0.113.10/32)" $key $i (toString (index . "cidr"))) -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- $ports := index $rule "ports" -}}
{{- if or (not (kindIs "slice" $ports)) (not $ports) -}}{{- fail (printf "%s[%d].ports: name the ports - without them the rule would let the pods reach every port" $key $i) -}}{{- end -}}
{{- range $ports -}}
{{- if not (regexMatch "^[0-9]{1,5}$" (toString .)) -}}{{- fail (printf "%s[%d].ports: %q is not a port, 1 to 65535" $key $i (toString .)) -}}{{- end -}}
{{- if or (lt (atoi (toString .)) 1) (gt (atoi (toString .)) 65535) -}}{{- fail (printf "%s[%d].ports: %q is not a port, 1 to 65535" $key $i (toString .)) -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /* cactusfs.backupValues refuses backup values the nodes could not use
     (ADR-0058): a directory is {name, existingClaim} or {name, size}, its
     name a backup directory's (lowercase letters, digits and hyphens, no
     hyphen at either end) and short enough to name a volume, each name
     once; backup.egressTo is a list of egress rules. */ -}}
{{- define "cactusfs.backupValues" -}}
{{- $dirs := dig "backup" "dirs" list .Values.AsMap -}}
{{- if not (kindIs "slice" $dirs) -}}{{- fail "backup.dirs: a list of directories {name, existingClaim} or {name, size}" -}}{{- end -}}
{{- $seen := dict -}}
{{- range $i, $dir := $dirs -}}
{{- if not (kindIs "map" $dir) -}}{{- fail (printf "backup.dirs[%d]: a directory is {name, existingClaim} or {name, size}" $i) -}}{{- end -}}
{{- range $k, $_ := $dir -}}
{{- if not (has $k (list "name" "existingClaim" "size")) -}}{{- fail (printf "backup.dirs[%d]: %q is not a field of a directory; a directory is {name, existingClaim} or {name, size}" $i $k) -}}{{- end -}}
{{- end -}}
{{- $name := toString (index $dir "name" | default "") -}}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,54}[a-z0-9])?$" $name) -}}{{- fail (printf "backup.dirs[%d].name: %q is not a backup directory's name: 1 to 56 lowercase letters, digits and hyphens, no hyphen at either end" $i $name) -}}{{- end -}}
{{- if hasKey $seen $name -}}{{- fail (printf "backup.dirs: the directory %s is named twice" $name) -}}{{- end -}}
{{- $_ := set $seen $name true -}}
{{- $claim := index $dir "existingClaim" | default "" -}}
{{- $size := index $dir "size" | default "" -}}
{{- if or (and $claim $size) (and (not $claim) (not $size)) -}}{{- fail (printf "backup.dirs[%d]: give existingClaim (a claim of yours, shared by every node: ReadWriteMany) or size (a claim of each node's own), one of them" $i) -}}{{- end -}}
{{- end -}}
{{- include "cactusfs.egressRules" (dict "rules" (dig "backup" "egressTo" list .Values.AsMap) "key" "backup.egressTo") -}}
{{- end -}}

{{- /* cactusfs.backupDirs is the backup directories as JSON (a list), none
     when the values have none. Read with dig, so that the values of a
     release installed before the setting existed read as none. */ -}}
{{- define "cactusfs.backupDirs" -}}
{{- dig "backup" "dirs" list .Values.AsMap | toJson -}}
{{- end -}}

{{/* The Secrets of the files of the update source (ADR-0029): their names,
     or empty. Read with dig, so that the values of a release installed
     before the settings existed read as none. */}}
{{- define "cactusfs.updateCA" -}}
{{- dig "updates" "caSecret" "" .Values.AsMap -}}
{{- end -}}
{{- define "cactusfs.updateTrustedRoot" -}}
{{- dig "updates" "trustedRootSecret" "" .Values.AsMap -}}
{{- end -}}

{{/* Whether the console may upgrade the nodes (ADR-0029): "true" or empty.
     Read with dig, so that the values of a release installed before the
     setting existed (helm upgrade --reuse-values) read as off. */}}
{{- define "cactusfs.upgradeFromConsole" -}}
{{- if dig "upgrade" "fromConsole" "enabled" false .Values.AsMap -}}true{{- end -}}
{{- end -}}

{{/* The ServiceAccount, Role and RoleBinding of upgrades from the console. */}}
{{- define "cactusfs.upgradeAccount" -}}
{{- printf "%s-upgrade" (include "cactusfs.fullname" .) -}}
{{- end -}}

{{/* Where the cactusfs container finds the token, the API server's CA and
     the namespace (the upgrader's DefaultAPIDir). */}}
{{- define "cactusfs.upgradeDir" -}}
/var/run/secrets/cactusfs.io/kubernetes
{{- end -}}

{{/* The externalTrafficPolicy of a Service (key: service or adminService):
     its value, only for a type that is reached from outside the cluster
     (NodePort, LoadBalancer); empty otherwise, and then not rendered. Read
     with dig, so that the values of a release installed before the value
     existed read as none. */}}
{{- define "cactusfs.trafficPolicy" -}}
{{- if has (toString (dig .key "type" "" .root.Values.AsMap)) (list "NodePort" "LoadBalancer") -}}
{{- dig .key "externalTrafficPolicy" "" .root.Values.AsMap -}}
{{- end -}}
{{- end -}}

{{/* The nodePort a Service (key: service or adminService) is rendered with:
     its value, only for a type that is reached from outside the cluster;
     empty otherwise. */}}
{{- define "cactusfs.nodePort" -}}
{{- if has (toString (dig .key "type" "" .root.Values.AsMap)) (list "NodePort" "LoadBalancer") -}}
{{- with dig .key "nodePort" nil .root.Values.AsMap -}}{{- int64 . -}}{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cactusfs.storageClass" -}}
{{- if .Values.localVolumes.enabled -}}{{ .Release.Namespace }}-{{ include "cactusfs.fullname" . }}-local{{- else -}}{{ .Values.storageClassName }}{{- end -}}
{{- end -}}

{{/* The drain delay: long enough for the readiness probe to have failed. */}}
{{- define "cactusfs.drainSeconds" -}}
{{- add (mul (int .Values.probes.periodSeconds) (int .Values.probes.failureThreshold)) (int .Values.probes.periodSeconds) -}}
{{- end -}}

{{- define "cactusfs.image" -}}
{{- if .Values.image.digest -}}{{ .Values.image.repository }}@{{ .Values.image.digest }}{{- else -}}{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}{{- end -}}
{{- end -}}

{{/* Labels of the exporter's pods (ADR-0050): a name of their own, so that
     nothing that selects the nodes selects them. */}}
{{- define "cactusfs.exporterSelector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-exporter
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

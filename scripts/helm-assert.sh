#!/bin/sh
# Asserts what a render of the Helm chart must say (PLAN 7.1, 7.2, 7.6, P.8).
#
#   scripts/helm-assert.sh <render-file> <value-set-name>
#
# <render-file> is the output of `helm template` with the value set
# deploy/helm/cactusfs/ci/<value-set-name>.yaml, the release name cactusfs
# (HELM_RELEASE says otherwise) and the namespace cactusfs (HELM_NAMESPACE). What is expected is worked out from the
# values - the chart's own, with the value set laid over them - and not from
# the render, so that a template that leaves something out is caught.
#
# Every assertion is checked; each one that fails is printed with the value
# set, the resource and what was expected; the exit status is 1 if any failed.
# Run by scripts/helm-lint.sh. Needs yq (mikefarah, version 4) and nothing else
# that a POSIX system has not.
set -eu
LC_ALL=C
export LC_ALL

if [ $# -ne 2 ]; then
	echo "usage: $0 <render-file> <value-set-name>" >&2
	exit 2
fi
RENDER=$1
SET=$(basename "$2" .yaml)
CHART=${HELM_CHART:-deploy/helm/cactusfs}
RELEASE=${HELM_RELEASE:-cactusfs}
NAMESPACE=${HELM_NAMESPACE:-cactusfs}
SETFILE=$CHART/ci/$SET.yaml

command -v yq >/dev/null 2>&1 || { echo "helm-assert: FAIL - yq is not installed (it is in the builder image: run make helm-lint)" >&2; exit 1; }
for f in "$RENDER" "$SETFILE" "$CHART/values.yaml" "$CHART/Chart.yaml"; do
	[ -f "$f" ] || { echo "helm-assert: FAIL - no file $f" >&2; exit 1; }
done

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

checks=0
failures=0

# fail <resource> <what was expected>
fail() {
	failures=$((failures + 1))
	echo "helm-assert: FAIL [$SET] $1: $2" >&2
}

# q <file> <yq expression>: what the expression gives, a line for each
# document that gives anything. An error of yq becomes text that equals no
# expectation, so a wrong expression fails an assertion and hides none.
q() {
	if q_out=$(yq -N "$2" "$1" 2>&1); then
		printf '%s\n' "$q_out"
	else
		printf '<yq error: %s>\n' "$q_out"
	fi
}

# want <resource> <what is expected, in words> <file> <expression> <value>
want() {
	checks=$((checks + 1))
	want_got=$(q "$3" "$4")
	[ "$want_got" = "$5" ] || fail "$1" "$2 - expected '$5' from $4, got '$want_got'"
}

# have <resource> <what is expected, in words> <file> <expression>: any value
have() {
	checks=$((checks + 1))
	have_got=$(q "$3" "$4")
	case $have_got in
	'' | null | '<yq error:'*) fail "$1" "$2 - expected a value from $4, got '$have_got'" ;;
	esac
}

# number <text>: the text if it is a whole number, or 0
number() {
	case $1 in
	'' | *[!0-9]*) echo 0 ;;
	*) echo "$1" ;;
	esac
}

# has_role <roles> <role>: empty roles are all of them
has_role() {
	[ -z "$1" ] && return 0
	case ",$1," in
	*",$2,"*) return 0 ;;
	esac
	return 1
}

# port_of <URL>: its port, or the port of its scheme
port_of() {
	port_host=${1#*://}
	port_host=${port_host%%/*}
	case $port_host in
	*:*) echo "${port_host##*:}" ;;
	*) case $1 in http://*) echo 80 ;; *) echo 443 ;; esac ;;
	esac
}

# document <kind> <name>: that resource of the render, in a file of its own
document() {
	document_file=$TMP/doc-$1-$2.yaml
	KIND=$1 NAME=$2 yq -N 'select(.kind == strenv(KIND) and .metadata.name == strenv(NAME))' "$RENDER" >"$document_file" 2>/dev/null || :
	echo "$document_file"
}

# A map of labels as sorted text: key=value,key=value
LABELS='to_entries | map([.key, .value] | join("=")) | sort | join(",")'
# A list of NetworkPolicy peers as text, whatever the order of its keys
PEERS='sort_keys(..) | @json'

# peers <file> <path of a list of peers>: the list as one line of JSON
peers() {
	q "$1" "$2 | $PEERS" | tr -d ' \n'
}

# --- what the values say ---------------------------------------------------------
V=$TMP/values.yaml
# ($item is yq's variable, not the shell's.)
if ! yq ea '. as $item ireduce ({}; . * $item)' "$CHART/values.yaml" "$SETFILE" >"$V" 2>"$TMP/merge.err"; then
	echo "helm-assert: FAIL [$SET] cannot lay $SETFILE over $CHART/values.yaml: $(cat "$TMP/merge.err")" >&2
	exit 1
fi
CHARTNAME=$(q "$CHART/Chart.yaml" '.name')
SELECTOR="app.kubernetes.io/instance=$RELEASE,app.kubernetes.io/name=$CHARTNAME"
drives=$(number "$(q "$V" '.drives.count')")
drive_size=$(q "$V" '.drives.size')
meta_size=$(q "$V" '.metadata.size')
class=$(q "$V" '.storageClassName // ""')
local_volumes=$(q "$V" '.localVolumes.enabled // false')
spread_key=$(q "$V" '.spread.topologyKey')
spread_when=$(q "$V" '.spread.whenUnsatisfiable')
kms=$(q "$V" '.kms.type')
policy=$(q "$V" '.networkPolicy.enabled // false')
# Upgrades from the console (ADR-0029): an identity, its token on the
# cactusfs container alone, and a way to the API server - or none of it.
upgrade=$(q "$V" '.upgrade.fromConsole.enabled // false')
upgrade_account=$RELEASE-upgrade
upgrade_dir=/var/run/secrets/cactusfs.io/kubernetes
# The files of the update source (ADR-0029), each from a Secret of its own.
update_ca=$(q "$V" '.updates.caSecret // ""')
update_root=$(q "$V" '.updates.trustedRootSecret // ""')
# The Secret of the root credentials, mounted as files.
root_secret=$(q "$V" '.secrets.root')
# The exporter (ADR-0050): a Deployment of its own, and its NetworkPolicy.
exporter=$(q "$V" '.exporter.enabled // false')
EXPORTER_SELECTOR="app.kubernetes.io/instance=$RELEASE,app.kubernetes.io/name=$(q "$CHART/Chart.yaml" '.name')-exporter"
# update_file <resource> <document> <volume> <variable> <key> <Secret or "">
update_file() {
	if [ -n "$6" ]; then
		want "$1" "$4 names the file of the Secret $6" "$2" "$C | .env[] | select(.name == \"$4\") | .value" "/etc/cactusfs/$3/$5"
		want "$1" "the volume $3 is the key $5 of the Secret $6 and nothing else" "$2" "$P.volumes[] | select(.name == \"$3\") | .secret | [.secretName, (.items | length), .items[0].key, .items[0].path] | join(\",\")" "$6,1,$5,$5"
		want "$1" "$3 mounted read-only into the cactusfs container" "$2" "$C | .volumeMounts[] | select(.name == \"$3\") | [.mountPath, .readOnly] | join(\",\")" "/etc/cactusfs/$3,true"
	else
		want "$1" "no $4 without updates' Secret of it" "$2" "[$C | .env[] | select(.name == \"$4\")] | length" "0"
		want "$1" "no volume $3 without updates' Secret of it" "$2" "[$P.volumes[] | select(.name == \"$3\")] | length" "0"
	fi
}
# The image a node runs: image.repository by image.digest, or else by
# image.tag, or else by the chart's appVersion. And the version its pod says
# it runs, as the helper cactusfs.version gives it: the tag, or the appVersion
# when there is none (an image named by its digest alone has none) - what a
# label may not hold replaced, 63 characters at most, and none of '-', '_'
# and '.' at either end.
image_tag=$(q "$V" '.image.tag // ""')
image_digest=$(q "$V" '.image.digest // ""')
app_version=$(q "$CHART/Chart.yaml" '.appVersion')
if [ -n "$image_digest" ]; then
	image="$(q "$V" '.image.repository')@$image_digest"
else
	image="$(q "$V" '.image.repository'):${image_tag:-$app_version}"
fi
version=$(printf '%s\n' "${image_tag:-$app_version}" | sed 's/[^A-Za-z0-9_.-]\{1,\}/_/g' | cut -c 1-63 | sed -e 's/^[-_.]*//' -e 's/[-_.]*$//')

# The nodes the values ask for: id, voter, stores, gateway - a line each.
NODES=$TMP/nodes
: >"$NODES"
q "$V" '.pools[] | [.name, .replicas, (.roles // "")] | join(" ")' >"$TMP/pools"
total=0
voters=0
gateways=0
while read -r pool replicas roles <&3; do
	[ -n "$pool" ] || continue
	roles=$(printf '%s' "$roles" | tr -d ' ')
	replicas=$(number "$replicas")
	voter=no
	stores=no
	gateway=no
	if has_role "$roles" meta; then voter=yes; fi
	if has_role "$roles" storage; then stores=yes; fi
	if has_role "$roles" gateway; then gateway=yes; fi
	i=0
	while [ "$i" -lt "$replicas" ]; do
		echo "$RELEASE-$pool-$i $voter $stores $gateway" >>"$NODES"
		total=$((total + 1))
		if [ "$voter" = yes ]; then voters=$((voters + 1)); fi
		if [ "$gateway" = yes ]; then gateways=$((gateways + 1)); fi
		i=$((i + 1))
	done
done 3<"$TMP/pools"
clustered=no
if [ "$total" -gt 1 ]; then clustered=yes; fi

checks=$((checks + 1))
[ "$total" -ge 1 ] || fail "values" "at least one node in the pools, found $total"
checks=$((checks + 1))
[ "$gateways" -ge 1 ] || fail "values" "at least one node with the gateway role, or the Services select nothing"
if [ "$clustered" = yes ]; then
	checks=$((checks + 1))
	case $voters in
	3 | 5) ;;
	*) fail "values" "3 or 5 voters in a cluster, found $voters" ;;
	esac
fi

# --- the kinds of the render -------------------------------------------------------
# No Ingress, no Secret, nothing of a cloud: the chart renders these kinds
# and no other. StorageClass and PersistentVolume only with localVolumes;
# ServiceAccount, Role and RoleBinding only with upgrade.fromConsole.enabled.
q "$RENDER" '.kind' | grep -v '^null$' | grep -v '^$' >"$TMP/kinds" || :
sort -u "$TMP/kinds" >"$TMP/kinds.unique"
while IFS= read -r kind <&3; do
	checks=$((checks + 1))
	case $kind in
	Service | StatefulSet) ;;
	PodDisruptionBudget) [ "$clustered" = yes ] || fail "$kind" "no PodDisruptionBudget for a node on its own" ;;
	NetworkPolicy) [ "$policy" = true ] || fail "$kind" "no NetworkPolicy when networkPolicy.enabled is false" ;;
	StorageClass | PersistentVolume) [ "$local_volumes" = true ] || fail "$kind" "no $kind unless localVolumes.enabled" ;;
	ServiceAccount | Role | RoleBinding) [ "$upgrade" = true ] || fail "$kind" "no $kind unless upgrade.fromConsole.enabled" ;;
	Deployment) [ "$exporter" = true ] || fail "$kind" "no Deployment unless exporter.enabled" ;;
	*) fail "$kind" "the chart renders Service, StatefulSet, PodDisruptionBudget and NetworkPolicy (and StorageClass, PersistentVolume with localVolumes; ServiceAccount, Role, RoleBinding with upgrade.fromConsole.enabled; Deployment with exporter.enabled) - no $kind" ;;
	esac
done 3<"$TMP/kinds.unique"

# count <kind>: how many resources of that kind the render has
count() {
	grep -c "^$1\$" "$TMP/kinds" || :
}

# --- annotations: none unless the values give them ------------------------------------
service_notes=$(q "$V" "(.service.annotations // {}) | $LABELS")
admin_notes=$(q "$V" "(.adminService.annotations // {}) | $LABELS")
pod_notes=$(q "$V" "(.podAnnotations // {}) | $LABELS")
q "$RENDER" 'select(.metadata.annotations != null) | [.kind, .metadata.name] | join("/")' | grep -v '^$' >"$TMP/annotated" || :
while IFS= read -r resource <&3; do
	checks=$((checks + 1))
	case $resource in
	"Service/$RELEASE") [ -n "$service_notes" ] || fail "$resource" "no annotation unless service.annotations names one" ;;
	"Service/$RELEASE-admin") [ -n "$admin_notes" ] || fail "$resource" "no annotation unless adminService.annotations names one" ;;
	*) fail "$resource" "no annotation: the chart puts none on this resource" ;;
	esac
done 3<"$TMP/annotated"

# --- Services ---------------------------------------------------------------------
checks=$((checks + 1))
services=$(q "$RENDER" 'select(.kind == "Service") | .metadata.name' | sort | tr '\n' ' ')
[ "$services" = "$RELEASE $RELEASE-admin $RELEASE-nodes " ] || fail "Service" "the Services $RELEASE, $RELEASE-admin and $RELEASE-nodes and no other, found: $services"
checks=$((checks + 1))
headless=$(q "$RENDER" 'select(.kind == "Service" and .spec.clusterIP == "None") | .metadata.name' | tr '\n' ' ')
[ "$headless" = "$RELEASE-nodes " ] || fail "Service" "one headless Service (clusterIP: None), $RELEASE-nodes, found: $headless"

R="Service/$RELEASE-nodes"
D=$(document Service "$RELEASE-nodes")
want "$R" "headless" "$D" '.spec.clusterIP' "None"
want "$R" "publishNotReadyAddresses: true, so that nodes find each other before they are ready" "$D" '.spec.publishNotReadyAddresses' "true"
want "$R" "selects every pod of the release" "$D" ".spec.selector | $LABELS" "$SELECTOR"
want "$R" "the node ports 9002 and 9003 and no other" "$D" '[.spec.ports[] | [.name, .port, .targetPort] | join("/")] | join(",")' "rpc/9002/rpc,raft/9003/raft"

# check_service <name> <values key> <port name> <annotations of the values>
check_service() {
	R="Service/$1"
	D=$(document Service "$1")
	[ -s "$D" ] || return 0 # its absence is reported above
	service_type=$(q "$V" ".$2.type")
	service_port=$(q "$V" ".$2.port")
	want "$R" "type $service_type, as $2.type says (the chart's defaults: NodePort for S3, ClusterIP for the admin port)" "$D" '.spec.type' "$service_type"
	want "$R" "not headless" "$D" '.spec.clusterIP' "null"
	want "$R" "selects the pods with the gateway role" "$D" ".spec.selector | $LABELS" "$SELECTOR,cactusfs.io/gateway=true"
	want "$R" "the port $3 and no other" "$D" '[.spec.ports[] | [.name, .port, .targetPort] | join("/")] | join(",")' "$3/$service_port/$3"
	want "$R" "the annotations of $2.annotations and no other" "$D" "(.metadata.annotations // {}) | $LABELS" "$4"
	want "$R" "no externalIPs" "$D" '.spec | has("externalIPs")' "false"
	if [ "$service_type" = ClusterIP ]; then
		want "$R" "no nodePort on a ClusterIP Service" "$D" '[.spec.ports[] | select(has("nodePort"))] | length' "0"
	else
		# The nodePort $2.nodePort names (ADR-0048: 30900 for S3 by
		# default), or none for the cluster to pick.
		service_node_port=$(q "$V" "(.$2.nodePort // \"\")")
		if [ -n "$service_node_port" ]; then
			want "$R" "the nodePort $service_node_port, as $2.nodePort says" "$D" '.spec.ports[0].nodePort' "$service_node_port"
		else
			want "$R" "no nodePort unless $2.nodePort gives one" "$D" '[.spec.ports[] | select(has("nodePort"))] | length' "0"
		fi
	fi
	# externalTrafficPolicy (PLAN 10.9): what $2.externalTrafficPolicy says,
	# for a NodePort or LoadBalancer Service only; never rendered otherwise,
	# nor when the value is empty - so every render without it is unchanged.
	service_policy=$(q "$V" "(.$2.externalTrafficPolicy // \"\")")
	case $service_type in
	NodePort | LoadBalancer) ;;
	*) service_policy= ;;
	esac
	if [ -n "$service_policy" ]; then
		want "$R" "externalTrafficPolicy $service_policy, as $2.externalTrafficPolicy says" "$D" '.spec.externalTrafficPolicy' "$service_policy"
	else
		want "$R" "no externalTrafficPolicy unless $2.externalTrafficPolicy gives one for a NodePort or LoadBalancer" "$D" '.spec | has("externalTrafficPolicy")' "false"
	fi
}
check_service "$RELEASE" service s3 "$service_notes"
check_service "$RELEASE-admin" adminService admin "$admin_notes"

# --- PodDisruptionBudget -----------------------------------------------------------
checks=$((checks + 1))
if [ "$clustered" = yes ]; then
	[ "$(count PodDisruptionBudget)" = 1 ] || fail "PodDisruptionBudget" "one PodDisruptionBudget for a cluster, found $(count PodDisruptionBudget)"
	R="PodDisruptionBudget/$RELEASE"
	D=$(document PodDisruptionBudget "$RELEASE")
	[ -s "$D" ] || fail "$R" "the PodDisruptionBudget named after the release"
	want "$R" "maxUnavailable as podDisruptionBudget.maxUnavailable says" "$D" '.spec.maxUnavailable' "$(q "$V" '.podDisruptionBudget.maxUnavailable')"
	want "$R" "no minAvailable beside maxUnavailable" "$D" '.spec | has("minAvailable")' "false"
	want "$R" "selects every pod of the release" "$D" ".spec.selector.matchLabels | $LABELS" "$SELECTOR"
else
	[ "$(count PodDisruptionBudget)" = 0 ] || fail "PodDisruptionBudget" "none for a node on its own, found $(count PodDisruptionBudget)"
fi

# --- StatefulSets: one for every node -------------------------------------------------
checks=$((checks + 1))
q "$RENDER" 'select(.kind == "StatefulSet") | .metadata.name' | grep -v '^$' | sort >"$TMP/sets.actual" || :
cut -d' ' -f1 "$NODES" | sort >"$TMP/sets.expected"
if ! cmp -s "$TMP/sets.expected" "$TMP/sets.actual"; then
	fail "StatefulSet" "one for every node of the pools ($(tr '\n' ' ' <"$TMP/sets.expected")), found: $(tr '\n' ' ' <"$TMP/sets.actual")"
fi

# Where the claims' storage class comes from: the StorageClass the chart makes
# with localVolumes, or storageClassName, or nowhere - the cluster's default.
if [ "$local_volumes" = true ]; then
	checks=$((checks + 1))
	class=$(q "$RENDER" 'select(.kind == "StorageClass") | .metadata.name' | tr '\n' ' ')
	class=${class% }
	case $class in
	'' | *' '*) fail "StorageClass" "one StorageClass with localVolumes, found: '$class'" ;;
	esac
fi

# container <resource> <file> <path of the container> <probes: yes or no>
container() {
	have "$1" "a CPU request" "$2" "$3.resources.requests.cpu"
	have "$1" "a memory request" "$2" "$3.resources.requests.memory"
	have "$1" "a CPU limit" "$2" "$3.resources.limits.cpu"
	have "$1" "a memory limit" "$2" "$3.resources.limits.memory"
	want "$1" "allowPrivilegeEscalation: false" "$2" "$3.securityContext.allowPrivilegeEscalation" "false"
	want "$1" "readOnlyRootFilesystem: true" "$2" "$3.securityContext.readOnlyRootFilesystem" "true"
	want "$1" "capabilities.drop: [ALL]" "$2" "$3.securityContext.capabilities.drop | join(\",\")" "ALL"
	want "$1" "no capability added" "$2" "$3.securityContext.capabilities.add | length" "0"
	want "$1" "not privileged" "$2" "$3.securityContext.privileged // false" "false"
	want "$1" "runAsNonRoot not taken back by the container" "$2" "[$3.securityContext | select(.runAsNonRoot == false)] | length" "0"
	want "$1" "no hostPort" "$2" "[$3.ports[] | select(has(\"hostPort\"))] | length" "0"
	want "$1" "no preStop hook: the drain delay does that work" "$2" "$3.lifecycle.preStop" "null"
	checks=$((checks + 1))
	container_image=$(q "$2" "$3.image")
	case $container_image in
	'' | null | '<yq error:'*) fail "$1" "an image, got '$container_image'" ;;
	*@sha256:*) ;;
	*:latest) fail "$1" "an image that is not :latest, got $container_image" ;;
	*:*)
		case ${container_image##*:} in
		*/*) fail "$1" "an image with a tag or a digest, got $container_image" ;;
		esac
		;;
	*) fail "$1" "an image with a tag or a digest, got $container_image" ;;
	esac
	if [ "$4" = yes ]; then
		want "$1" "a startup probe of /healthz" "$2" "$3.startupProbe.httpGet.path" "/healthz"
		want "$1" "a liveness probe of /healthz" "$2" "$3.livenessProbe.httpGet.path" "/healthz"
		want "$1" "a readiness probe of /readyz" "$2" "$3.readinessProbe.httpGet.path" "/readyz"
		want "$1" "probes over HTTPS on the admin port" "$2" "[$3.startupProbe.httpGet, $3.livenessProbe.httpGet, $3.readinessProbe.httpGet] | map([.scheme, .port] | join(\"/\")) | join(\",\")" "HTTPS/admin,HTTPS/admin,HTTPS/admin"
	fi
}

P='.spec.template.spec'
# The container of the node itself, and one variable of its environment.
C="$P.containers[] | select(.name == \"cactusfs\")"
claims_total=0
voter_pods=0
while read -r id voter stores gateway <&4; do
	R="StatefulSet/$id"
	D=$(document StatefulSet "$id")
	checks=$((checks + 1))
	if [ ! -s "$D" ]; then
		fail "$R" "a StatefulSet for the node $id"
		continue
	fi

	want "$R" "one pod: a node is one pod, for life" "$D" '.spec.replicas' "1"
	want "$R" "serviceName of the headless Service" "$D" '.spec.serviceName' "$RELEASE-nodes"
	want "$R" "updateStrategy OnDelete: an upgrade restarts no node by itself" "$D" '.spec.updateStrategy.type' "OnDelete"
	want "$R" "pods carry the label app.kubernetes.io/name, which the NetworkPolicy, the PodDisruptionBudget and the Services select" "$D" '.spec.template.metadata.labels["app.kubernetes.io/name"]' "$CHARTNAME"
	want "$R" "pods carry the label app.kubernetes.io/instance" "$D" '.spec.template.metadata.labels["app.kubernetes.io/instance"]' "$RELEASE"
	want "$R" "the selector is the pod's labels of the release and its node" "$D" ".spec.selector.matchLabels | $LABELS" "$SELECTOR,cactusfs.io/node=$id"
	want "$R" "pods carry the label cactusfs.io/node" "$D" '.spec.template.metadata.labels["cactusfs.io/node"]' "$id"
	want "$R" "pods carry the label app.kubernetes.io/version: the image's tag, or the chart's appVersion without one" "$D" '.spec.template.metadata.labels["app.kubernetes.io/version"]' "$version"
	if [ "$voter" = yes ]; then
		voter_pods=$((voter_pods + 1))
		want "$R" "a voter's pods carry cactusfs.io/voter" "$D" '.spec.template.metadata.labels["cactusfs.io/voter"]' "true"
	else
		want "$R" "no cactusfs.io/voter label on a node that does not vote" "$D" '.spec.template.metadata.labels["cactusfs.io/voter"]' "null"
	fi
	if [ "$gateway" = yes ]; then
		want "$R" "a gateway's pods carry cactusfs.io/gateway" "$D" '.spec.template.metadata.labels["cactusfs.io/gateway"]' "true"
	else
		want "$R" "no cactusfs.io/gateway label on a node without the role" "$D" '.spec.template.metadata.labels["cactusfs.io/gateway"]' "null"
	fi
	want "$R" "the pod annotations of podAnnotations and no other" "$D" "(.spec.template.metadata.annotations // {}) | $LABELS" "$pod_notes"

	# The pod.
	want "$R" "automountServiceAccountToken: false" "$D" "$P.automountServiceAccountToken" "false"
	want "$R" "runAsNonRoot: true" "$D" "$P.securityContext.runAsNonRoot" "true"
	want "$R" "seccompProfile.type: RuntimeDefault" "$D" "$P.securityContext.seccompProfile.type" "RuntimeDefault"
	have "$R" "a user to run as" "$D" "$P.securityContext.runAsUser"
	checks=$((checks + 1))
	[ "$(q "$D" "$P.securityContext.runAsUser")" != 0 ] || fail "$R" "a user other than 0"
	want "$R" "no hostNetwork" "$D" "$P.hostNetwork // false" "false"
	want "$R" "no hostPID" "$D" "$P.hostPID // false" "false"
	want "$R" "no hostIPC" "$D" "$P.hostIPC // false" "false"
	want "$R" "no hostPath volume" "$D" "[$P.volumes[] | select(has(\"hostPath\"))] | length" "0"

	# Upgrades from the console: the pod has the identity, the cactusfs
	# container alone its token, read-only; without them, neither.
	K="$P.volumes[] | select(.name == \"kube-api\") | .projected"
	if [ "$upgrade" = true ]; then
		want "$R" "the ServiceAccount of upgrades from the console" "$D" "$P.serviceAccountName" "$upgrade_account"
		want "$R" "CACTUSFS_UPGRADE_MODE=kubernetes" "$D" "$C | .env[] | select(.name == \"CACTUSFS_UPGRADE_MODE\") | .value" "kubernetes"
		want "$R" "the projected volume kube-api of a token, a CA and the namespace, in that order and nothing else" "$D" "[$K | .sources[] | keys | .[0]] | join(\",\")" "serviceAccountToken,configMap,downwardAPI"
		want "$R" "a token of an hour, for the API server's audience" "$D" "$K | .sources[0].serviceAccountToken | [.path, .expirationSeconds, (has(\"audience\") | tostring)] | join(\",\")" "token,3600,false"
		want "$R" "the CA of the API server from kube-root-ca.crt" "$D" "$K | .sources[1].configMap | [.name, (.items | length), .items[0].key, .items[0].path] | join(\",\")" "kube-root-ca.crt,1,ca.crt,ca.crt"
		want "$R" "the namespace from the downward API" "$D" "$K | .sources[2].downwardAPI | [(.items | length), .items[0].path, .items[0].fieldRef.fieldPath] | join(\",\")" "1,namespace,metadata.namespace"
		want "$R" "kube-api mounted into the cactusfs container and no other" "$D" "[(($P.containers // []) + ($P.initContainers // []))[] | select([(.volumeMounts // [])[] | select(.name == \"kube-api\")] | length > 0) | .name] | join(\",\")" "cactusfs"
		want "$R" "kube-api mounted read-only where the upgrader reads it" "$D" "$C | .volumeMounts[] | select(.name == \"kube-api\") | [.mountPath, .readOnly] | join(\",\")" "$upgrade_dir,true"
	else
		want "$R" "no ServiceAccount named: upgrades from the console are off" "$D" "$P.serviceAccountName" "null"
		want "$R" "no CACTUSFS_UPGRADE_MODE: upgrades from the console are off" "$D" "[$C | .env[] | select(.name == \"CACTUSFS_UPGRADE_MODE\")] | length" "0"
		want "$R" "no projected volume: no token of the cluster" "$D" "[$P.volumes[] | select(has(\"projected\"))] | length" "0"
	fi

	# The files of the update source: a Secret's one key, read-only, where
	# the setting names it; without the value, neither.
	update_file "$R" "$D" update-ca CACTUSFS_UPDATE_CA ca.crt "$update_ca"
	update_file "$R" "$D" update-trusted-root CACTUSFS_UPDATE_TRUSTED_ROOT trusted_root.json "$update_root"

	# The root credentials: files of secrets.root, 0440 and read-only, and
	# never a variable of the environment, which whatever the node starts
	# or whatever inspects it can read.
	want "$R" "no root credential in the environment" "$D" "[$C | .env[] | select(.name == \"CACTUSFS_ROOT_ACCESS_KEY\" or .name == \"CACTUSFS_ROOT_SECRET_KEY\")] | length" "0"
	want "$R" "no variable of the environment from secrets.root" "$D" "[$C | .env[] | select(.valueFrom.secretKeyRef.name == \"$root_secret\")] | length" "0"
	want "$R" "CACTUSFS_ROOT_ACCESS_KEY_FILE names the file of secrets.root" "$D" "$C | .env[] | select(.name == \"CACTUSFS_ROOT_ACCESS_KEY_FILE\") | .value" "/etc/cactusfs/root/access-key"
	want "$R" "CACTUSFS_ROOT_SECRET_KEY_FILE names the file of secrets.root" "$D" "$C | .env[] | select(.name == \"CACTUSFS_ROOT_SECRET_KEY_FILE\") | .value" "/etc/cactusfs/root/secret-key"
	want "$R" "the volume root-credentials is the keys access-key and secret-key of secrets.root, mode 0440" "$D" "$P.volumes[] | select(.name == \"root-credentials\") | .secret | [.secretName, .defaultMode, (.items | length), (.items | map(.key + \"=\" + .path) | join(\";\"))] | join(\",\")" "$root_secret,0440,2,access-key=access-key;secret-key=secret-key"
	want "$R" "root-credentials mounted read-only into the cactusfs container and no other" "$D" "[(($P.containers // []) + ($P.initContainers // []))[] | select([(.volumeMounts // [])[] | select(.name == \"root-credentials\")] | length > 0) | .name] | join(\",\")" "cactusfs"
	want "$R" "root-credentials mounted read-only where the variables name it" "$D" "$C | .volumeMounts[] | select(.name == \"root-credentials\") | [.mountPath, .readOnly] | join(\",\")" "/etc/cactusfs/root,true"

	# Every container.
	want "$R" "the container cactusfs" "$D" "[$C | .name] | join(\",\")" "cactusfs"
	want "$R" "the image of image.repository, by image.digest, or else image.tag, or else the chart's appVersion" "$D" "$C | .image" "$image"
	n=$(number "$(q "$D" "$P.containers | length")")
	i=0
	while [ "$i" -lt "$n" ]; do
		container "$R container $i" "$D" "$P.containers[$i]" yes
		i=$((i + 1))
	done
	n=$(number "$(q "$D" "$P.initContainers | length")")
	i=0
	while [ "$i" -lt "$n" ]; do
		container "$R initContainer $i" "$D" "$P.initContainers[$i]" no
		i=$((i + 1))
	done

	# Claims: one for the metadata, one for each drive of a node that stores,
	# each mounted where the node is told its directories are.
	claims=meta
	paths=
	labels=
	if [ "$stores" = yes ]; then
		i=1
		while [ "$i" -le "$drives" ]; do
			claims="$claims,data$i"
			paths="$paths${paths:+,}/var/lib/cactusfs/data$i"
			labels="$labels${labels:+,}data$i-$id-0"
			i=$((i + 1))
		done
		claims_total=$((claims_total + drives))
	fi
	claims_total=$((claims_total + 1))
	# Backup directories (ADR-0058): one of a size is a claim of each node's
	# own, one of an existing claim is that claim; each mounted at
	# /var/lib/cactusfs/backup/<name> and declared, in order, by
	# CACTUSFS_BACKUP_DIR - on every node, whatever its roles.
	backups=$(q "$V" '[(.backup.dirs // [])[] | .name + "=/var/lib/cactusfs/backup/" + .name] | join(",")')
	backup_own=$(q "$V" '[(.backup.dirs // [])[] | select(has("size")) | "backup-" + .name] | join(",")')
	shared=$(q "$V" '[(.backup.dirs // [])[] | select(has("existingClaim")) | "backup-" + .name + "=" + .existingClaim] | join(",")')
	claims="$claims${backup_own:+,$backup_own}"
	claims_total=$((claims_total + $(number "$(q "$V" '[(.backup.dirs // [])[] | select(has("size"))] | length')")))
	want "$R" "CACTUSFS_BACKUP_DIR declares each of backup.dirs at its mount (none without)" "$D" "$C | .env[] | select(.name == \"CACTUSFS_BACKUP_DIR\") | .value" "$backups"
	want "$R" "each of backup.dirs mounted at /var/lib/cactusfs/backup/<name>" "$D" \
		"[$C | .volumeMounts[] | select(.name | test(\"^backup-\")) | .name + \"=\" + .mountPath] | join(\",\")" \
		"$(q "$V" '[(.backup.dirs // [])[] | "backup-" + .name + "=/var/lib/cactusfs/backup/" + .name] | join(",")')"
	want "$R" "every backup directory writable" "$D" "[$C | .volumeMounts[] | select(.name | test(\"^backup-\")) | select(.readOnly == true)] | length" "0"
	want "$R" "each of backup.dirs with an existingClaim mounts that claim" "$D" \
		"[$P.volumes[] | select(.name | test(\"^backup-\")) | .name + \"=\" + .persistentVolumeClaim.claimName] | join(\",\")" "$shared"
	want "$R" "each of backup.dirs with a size is a claim of backup.dirs[].size" "$D" \
		'[.spec.volumeClaimTemplates[] | select(.metadata.name | test("^backup-")) | .spec.resources.requests.storage] | join(",")' \
		"$(q "$V" '[(.backup.dirs // [])[] | select(has("size")) | .size] | join(",")')"
	want "$R" "a claim for the metadata, one for each drive and one for each backup directory of a size" "$D" '[.spec.volumeClaimTemplates[].metadata.name] | join(",")' "$claims"
	want "$R" "the metadata claim of metadata.size" "$D" '[.spec.volumeClaimTemplates[] | select(.metadata.name == "meta") | .spec.resources.requests.storage] | join(",")' "$meta_size"
	want "$R" "the metadata claim mounted at CACTUSFS_META_DIR" "$D" "[$C | .volumeMounts[] | select(.name == \"meta\") | .mountPath] | join(\",\")" "$(q "$D" "$C | .env[] | select(.name == \"CACTUSFS_META_DIR\") | .value")"
	have "$R" "CACTUSFS_META_DIR" "$D" "$C | .env[] | select(.name == \"CACTUSFS_META_DIR\") | .value"
	want "$R" "CACTUSFS_DATA names a directory for each drive (none on a node that does not store)" "$D" "$C | .env[] | select(.name == \"CACTUSFS_DATA\") | .value" "$paths"
	want "$R" "CACTUSFS_DRIVE_LABELS names the claim of each drive, data<N>-<StatefulSet>-0, in the order of CACTUSFS_DATA (none on a node that does not store)" "$D" "$C | .env[] | select(.name == \"CACTUSFS_DRIVE_LABELS\") | .value" "$labels"
	if [ "$stores" = yes ]; then
		want "$R" "every drive's claim of drives.size" "$D" '[.spec.volumeClaimTemplates[] | select(.metadata.name | test("^data[0-9]+$")) | .spec.resources.requests.storage] | unique | join(",")' "$drive_size"
		want "$R" "every drive's claim mounted at its directory of CACTUSFS_DATA" "$D" "[$C | .volumeMounts[] | select(.name | test(\"^data[0-9]+$\")) | .mountPath] | join(\",\")" "$paths"
	fi
	want "$R" "claims of one node at a time (ReadWriteOnce)" "$D" '[.spec.volumeClaimTemplates[].spec.accessModes[]] | unique | join(",")' "ReadWriteOnce"
	if [ -n "$class" ]; then
		want "$R" "every claim of the storage class $class" "$D" '[.spec.volumeClaimTemplates[].spec.storageClassName] | unique | join(",")' "$class"
	else
		want "$R" "no storageClassName unless the values name one" "$D" '[.spec.volumeClaimTemplates[].spec | select(has("storageClassName"))] | length' "0"
	fi

	# Placement: pods apart by the spread key, voters apart from each other.
	# (A second spread constraint on the same key is refused by the API
	# server, so the voters have an anti-affinity instead: ADR-0015.)
	if [ "$clustered" = yes ]; then
		T="$P.topologySpreadConstraints"
		want "$R" "one topology spread constraint" "$D" "$T | length" "1"
		want "$R" "spread with maxSkew 1" "$D" "${T}[0].maxSkew" "1"
		want "$R" "spread by spread.topologyKey" "$D" "${T}[0].topologyKey" "$spread_key"
		want "$R" "spread with spread.whenUnsatisfiable" "$D" "${T}[0].whenUnsatisfiable" "$spread_when"
		want "$R" "spread among every pod of the release" "$D" "${T}[0].labelSelector.matchLabels | $LABELS" "$SELECTOR"
	else
		want "$R" "no spread constraint for a node on its own" "$D" "$P.topologySpreadConstraints" "null"
	fi
	if [ "$clustered" = yes ] && [ "$voter" = yes ]; then
		if [ "$spread_when" = DoNotSchedule ]; then
			A="$P.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution"
			want "$R" "voters kept apart: one required anti-affinity term" "$D" "$A | length" "1"
			want "$R" "voters kept apart by spread.topologyKey" "$D" "${A}[0].topologyKey" "$spread_key"
			want "$R" "voters kept apart from the release's voters" "$D" "${A}[0].labelSelector.matchLabels | $LABELS" "$SELECTOR,cactusfs.io/voter=true"
		else
			A="$P.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution"
			want "$R" "voters kept apart where they can be: one preferred anti-affinity term" "$D" "$A | length" "1"
			want "$R" "voters kept apart with weight 100" "$D" "${A}[0].weight" "100"
			want "$R" "voters kept apart by spread.topologyKey" "$D" "${A}[0].podAffinityTerm.topologyKey" "$spread_key"
			want "$R" "voters kept apart from the release's voters" "$D" "${A}[0].podAffinityTerm.labelSelector.matchLabels | $LABELS" "$SELECTOR,cactusfs.io/voter=true"
		fi
	else
		want "$R" "no affinity on a node that is not one of several voters" "$D" "$P.affinity" "null"
	fi

	# Drain (7.6): the delay outlasts the readiness probe, and the pod is
	# given longer than the delay and the shutdown timeout together.
	period=$(q "$D" "$C | .readinessProbe.periodSeconds")
	threshold=$(q "$D" "$C | .readinessProbe.failureThreshold")
	drain=$(q "$D" "$C | .env[] | select(.name == \"CACTUSFS_DRAIN_DELAY\") | .value")
	shutdown=$(q "$D" "$C | .env[] | select(.name == \"CACTUSFS_SHUTDOWN_TIMEOUT\") | .value")
	grace=$(q "$D" "$P.terminationGracePeriodSeconds")
	checks=$((checks + 1))
	whole=yes
	for value in "$period" "$threshold" "$grace" "${drain%s}" "${shutdown%s}"; do
		case $value in
		'' | *[!0-9]*) whole=no ;;
		esac
	done
	case $drain in *s) ;; *) whole=no ;; esac
	case $shutdown in *s) ;; *) whole=no ;; esac
	if [ "$whole" = no ]; then
		fail "$R" "whole numbers for the readiness probe's periodSeconds and failureThreshold and for terminationGracePeriodSeconds, and whole seconds with their unit (\"20s\") for CACTUSFS_DRAIN_DELAY and CACTUSFS_SHUTDOWN_TIMEOUT - got '$period', '$threshold', '$grace', '$drain', '$shutdown'"
	else
		drain=${drain%s}
		shutdown=${shutdown%s}
		checks=$((checks + 2))
		[ "$drain" -ge $((period * threshold)) ] || fail "$R" "CACTUSFS_DRAIN_DELAY of at least the readiness probe's periodSeconds x failureThreshold ($period x $threshold), got ${drain}s"
		[ "$grace" -gt $((drain + shutdown)) ] || fail "$R" "terminationGracePeriodSeconds above the drain delay and the shutdown timeout together (${drain}s + ${shutdown}s), got $grace"
	fi
done 4<"$NODES"

if [ "$clustered" = yes ]; then
	checks=$((checks + 1))
	case $voter_pods in
	3 | 5) ;;
	*) fail "StatefulSet" "3 or 5 StatefulSets whose pods vote, found $voter_pods" ;;
	esac
fi
if [ "$local_volumes" = true ]; then
	checks=$((checks + 1))
	[ "$(count PersistentVolume)" = "$claims_total" ] || fail "PersistentVolume" "a volume for every claim ($claims_total), found $(count PersistentVolume)"
fi

# --- Upgrades from the console (P.8, ADR-0029) ----------------------------------------
for kind in ServiceAccount Role RoleBinding; do
	checks=$((checks + 1))
	if [ "$upgrade" = true ]; then
		[ "$(count $kind)" = 1 ] || fail "$kind" "one $kind with upgrade.fromConsole.enabled, found $(count $kind)"
		[ -s "$(document $kind "$upgrade_account")" ] || fail "$kind/$upgrade_account" "the $kind of upgrades from the console, named $upgrade_account"
	else
		[ "$(count $kind)" = 0 ] || fail "$kind" "none without upgrade.fromConsole.enabled, found $(count $kind)"
	fi
done
if [ "$upgrade" = true ]; then
	R="ServiceAccount/$upgrade_account"
	D=$(document ServiceAccount "$upgrade_account")
	want "$R" "no token mounted by default: only the projected volume carries one" "$D" '.automountServiceAccountToken' "false"
	sets=$(cut -d' ' -f1 "$NODES" | tr '\n' ',' | sed 's/,$//')
	pods=$(cut -d' ' -f1 "$NODES" | sed 's/$/-0/' | tr '\n' ',' | sed 's/,$//')
	R="Role/$upgrade_account"
	D=$(document Role "$upgrade_account")
	RULE='[(.apiGroups | join(",")), (.resources | join(",")), (.resourceNames | join(",")), (.verbs | join(","))] | join(" ")'
	want "$R" "three rules and no other" "$D" '.rules | length' "3"
	want "$R" "get and patch of the nodes' StatefulSets, by name" "$D" ".rules[0] | $RULE" "apps statefulsets $sets get,patch"
	want "$R" "get of the nodes' pods, by name" "$D" ".rules[1] | $RULE" " pods $pods get"
	want "$R" "evictions of the nodes' pods, by name" "$D" ".rules[2] | $RULE" " pods/eviction $pods create"
	R="RoleBinding/$upgrade_account"
	D=$(document RoleBinding "$upgrade_account")
	want "$R" "binds the Role of upgrades" "$D" '[.roleRef.apiGroup, .roleRef.kind, .roleRef.name] | join(",")' "rbac.authorization.k8s.io,Role,$upgrade_account"
	want "$R" "to the ServiceAccount of upgrades and nobody else" "$D" '[.subjects[] | [.kind, .name, .namespace] | join("/")] | join(",")' "ServiceAccount/$upgrade_account/$NAMESPACE"
fi

# --- NetworkPolicy (7.2) -------------------------------------------------------------
# rules <file> <path of the rules> <key of the peers: from or to>: a line for
# each rule - its ports, sorted, then its peers.
rules() {
	rules_n=$(number "$(q "$1" "$2 | length")")
	rules_i=0
	while [ "$rules_i" -lt "$rules_n" ]; do
		echo "$(q "$1" "[${2}[$rules_i].ports[] | [.protocol, .port] | join(\"/\")] | sort | join(\",\")") $(peers "$1" "${2}[$rules_i].$3")"
		rules_i=$((rules_i + 1))
	done
}

# same_rules <resource> <ingress or egress> <file of expected lines> <file of rendered lines>
same_rules() {
	checks=$((checks + 1))
	sort "$3" >"$3.sorted"
	sort "$4" >"$4.sorted"
	comm -23 "$3.sorted" "$4.sorted" >"$TMP/rules.missing"
	comm -13 "$3.sorted" "$4.sorted" >"$TMP/rules.extra"
	while IFS= read -r line <&3; do
		fail "$1" "$2: a rule for the ports and peers [$line], which the values ask for - it is not rendered"
	done 3<"$TMP/rules.missing"
	while IFS= read -r line <&3; do
		fail "$1" "$2: no rule but those the values ask for - rendered a rule for the ports and peers [$line]"
	done 3<"$TMP/rules.extra"
}

checks=$((checks + 1))
if [ "$policy" != true ]; then
	[ "$(count NetworkPolicy)" = 0 ] || fail "NetworkPolicy" "none when networkPolicy.enabled is false, found $(count NetworkPolicy)"
else
	policies=1
	if [ "$exporter" = true ]; then policies=2; fi
	[ "$(count NetworkPolicy)" = "$policies" ] || fail "NetworkPolicy" "$policies NetworkPolicies (the nodes', and the exporter's with exporter.enabled), found $(count NetworkPolicy)"
	R="NetworkPolicy/$RELEASE"
	D=$(document NetworkPolicy "$RELEASE")
	[ -s "$D" ] || fail "$R" "the NetworkPolicy named after the release"
	want "$R" "selects every pod of the release, by the labels every pod carries" "$D" ".spec.podSelector.matchLabels | $LABELS" "$SELECTOR"
	want "$R" "selects by those labels alone" "$D" '.spec.podSelector | has("matchExpressions")' "false"
	want "$R" "both policy types: what no rule allows is denied, in and out" "$D" '.spec.policyTypes | sort | join(",")' "Egress,Ingress"

	# The chart's own pods, as a peer.
	cat >"$TMP/own.yaml" <<EOF
- podSelector:
    matchLabels:
      app.kubernetes.io/name: $CHARTNAME
      app.kubernetes.io/instance: $RELEASE
EOF
	own=$(peers "$TMP/own.yaml" ".")

	# Ingress: the node ports from the chart's pods only; 9000 from the peers
	# of clientsFrom and 9001 from the peers of adminFrom, each apart, and no
	# rule for a port whose list is empty.
	: >"$TMP/ingress.expected"
	if [ "$clustered" = yes ]; then
		echo "TCP/9002,TCP/9003 $own" >>"$TMP/ingress.expected"
	fi
	if [ "$(q "$V" '.networkPolicy.clientsFrom | length')" != 0 ]; then
		echo "TCP/9000 $(peers "$V" ".networkPolicy.clientsFrom")" >>"$TMP/ingress.expected"
	fi
	if [ "$(q "$V" '.networkPolicy.adminFrom | length')" != 0 ]; then
		echo "TCP/9001 $(peers "$V" ".networkPolicy.adminFrom")" >>"$TMP/ingress.expected"
	fi
	# The release's exporter, on the S3 port, whatever clientsFrom says.
	if [ "$exporter" = true ]; then
		cat >"$TMP/exporter-peer.yaml" <<EOF
- podSelector:
    matchLabels:
      app.kubernetes.io/name: $CHARTNAME-exporter
      app.kubernetes.io/instance: $RELEASE
EOF
		echo "TCP/9000 $(peers "$TMP/exporter-peer.yaml" ".")" >>"$TMP/ingress.expected"
	fi
	rules "$D" '.spec.ingress' from >"$TMP/ingress.actual"
	same_rules "$R" ingress "$TMP/ingress.expected" "$TMP/ingress.actual"

	# Egress: the chart's pods on the node ports, DNS, and what egressTo names.
	: >"$TMP/egress.expected"
	if [ "$clustered" = yes ]; then
		echo "TCP/9002,TCP/9003 $own" >>"$TMP/egress.expected"
	fi
	if [ "$(q "$V" '.networkPolicy.dns | length')" != 0 ]; then
		echo "TCP/53,UDP/53 $(peers "$V" ".networkPolicy.dns")" >>"$TMP/egress.expected"
	fi
	: >"$TMP/egress.named"
	n=$(number "$(q "$V" '.networkPolicy.egressTo | length')")
	i=0
	while [ "$i" -lt "$n" ]; do
		echo "$(q "$V" "[.networkPolicy.egressTo[$i].ports[] | [\"TCP\", .] | join(\"/\")] | sort | join(\",\")") $(peers "$V" ".networkPolicy.egressTo[$i].to")" >>"$TMP/egress.named"
		i=$((i + 1))
	done
	cat "$TMP/egress.named" >>"$TMP/egress.expected"
	# The s3 backup destinations (ADR-0058): backup.egressTo, rule by rule.
	bn=$(number "$(q "$V" '.backup.egressTo // [] | length')")
	i=0
	while [ "$i" -lt "$bn" ]; do
		echo "$(q "$V" "[.backup.egressTo[$i].ports[] | [\"TCP\", .] | join(\"/\")] | sort | join(\",\")") $(peers "$V" ".backup.egressTo[$i].to")" >>"$TMP/egress.expected"
		i=$((i + 1))
	done
	# The API server, for upgrades from the console, and only then.
	if [ "$upgrade" = true ]; then
		q "$V" '[.upgrade.fromConsole.apiServer.cidrs[] | {"ipBlock": {"cidr": .}}]' >"$TMP/apiserver.yaml"
		echo "TCP/$(q "$V" '.upgrade.fromConsole.apiServer.port // 6443') $(peers "$TMP/apiserver.yaml" ".")" >>"$TMP/egress.expected"
	fi
	rules "$D" '.spec.egress' to >"$TMP/egress.actual"
	same_rules "$R" egress "$TMP/egress.expected" "$TMP/egress.actual"

	# The default deny holds: a rule without peers is to every address, and
	# one without ports to every port - none is rendered, in or out (8.2.9).
	want "$R" "no egress rule without peers or without ports" "$D" \
		'[(.spec.egress // [])[] | select(((.to // []) | length) == 0 or ((.ports // []) | length) == 0)] | length' "0"
	want "$R" "no ingress rule without peers or without ports" "$D" \
		'[(.spec.ingress // [])[] | select(((.from // []) | length) == 0 or ((.ports // []) | length) == 0)] | length' "0"

	# Every CIDR and port pair egressTo names - a notification target's
	# address and port (ADR-0025), Vault's, a collector's - is reached by an
	# egress rule that holds both.
	i=0
	while [ "$i" -lt "$n" ]; do
		for cidr in $(q "$V" ".networkPolicy.egressTo[$i].to[] | select(has(\"ipBlock\")) | .ipBlock.cidr"); do
			for port in $(q "$V" ".networkPolicy.egressTo[$i].ports[]"); do
				want "$R" "egress: a rule to $cidr on TCP $port (networkPolicy.egressTo[$i])" "$D" \
					"[(.spec.egress // [])[] | select((.to // []) | any_c(.ipBlock.cidr == \"$cidr\")) | select((.ports // []) | any_c(.protocol == \"TCP\" and .port == $port))] | length > 0" "true"
			done
		done
		i=$((i + 1))
	done

	# The addresses the nodes are configured to reach have a rule among those
	# that are named: Vault's port, and the trace collector's.
	if [ "$kms" = vault ]; then
		checks=$((checks + 1))
		port=$(port_of "$(q "$V" '.kms.vault.addr')")
		grep -Eq "^([^ ]*,)?TCP/$port(,[^ ]*)? " "$TMP/egress.named" || fail "$R" "egress: a rule of networkPolicy.egressTo for Vault's port $port (kms.vault.addr)"
	fi
	# The update source (ADR-0029), when extraEnv sets one: its port too.
	update_source=$(q "$V" '[.extraEnv[]? | select(.name == "CACTUSFS_UPDATE_SOURCE") | .value] | .[0] // ""')
	if [ -n "$update_source" ]; then
		checks=$((checks + 1))
		port=$(port_of "$update_source")
		grep -Eq "^([^ ]*,)?TCP/$port(,[^ ]*)? " "$TMP/egress.named" || fail "$R" "egress: a rule of networkPolicy.egressTo for the update source's port $port (CACTUSFS_UPDATE_SOURCE)"
	fi
	otlp=$(q "$V" '.otlpEndpoint // ""')
	if [ -n "$otlp" ]; then
		checks=$((checks + 1))
		port=$(port_of "$otlp")
		grep -Eq "^([^ ]*,)?TCP/$port(,[^ ]*)? " "$TMP/egress.named" || fail "$R" "egress: a rule of networkPolicy.egressTo for the trace collector's port $port (otlpEndpoint)"
	fi
fi

# --- The exporter (ADR-0050, PLAN AS.12) ------------------------------------------
checks=$((checks + 1))
if [ "$exporter" != true ]; then
	[ "$(count Deployment)" = 0 ] || fail "Deployment" "none unless exporter.enabled, found $(count Deployment)"
else
	R="Deployment/$RELEASE-exporter"
	D=$(document Deployment "$RELEASE-exporter")
	[ -s "$D" ] || fail "$R" "the exporter's Deployment, named after the release"
	EP='.spec.template.spec'
	EC='.spec.template.spec.containers[0]'
	want "$R" "one exporter, replaced and never doubled" "$D" '[.spec.replicas, .spec.strategy.type] | join(",")' "1,Recreate"
	want "$R" "pods selected by the exporter's labels alone" "$D" ".spec.selector.matchLabels | $LABELS" "$EXPORTER_SELECTOR"
	want "$R" "pods carry no label of the nodes' selector: nothing of the nodes selects them" "$D" '.spec.template.metadata.labels["app.kubernetes.io/name"]' "$CHARTNAME-exporter"
	want "$R" "one container, running the image of the nodes" "$D" "[($EP.containers | length), $EC.image] | join(\",\")" "1,$image"
	want "$R" "runs cactusfs export" "$D" "$EC.args | join(\" \")" "export"
	want "$R" "restricted: non-root, its seccomp profile the runtime's" "$D" "[$EP.securityContext.runAsNonRoot, $EP.securityContext.seccompProfile.type] | join(\",\")" "true,RuntimeDefault"
	want "$R" "restricted: no escalation, a read-only root, every capability dropped" "$D" \
		"[$EC.securityContext.allowPrivilegeEscalation, $EC.securityContext.readOnlyRootFilesystem, ($EC.securityContext.capabilities.drop | join(\"+\"))] | join(\",\")" "false,true,ALL"
	want "$R" "no token of a ServiceAccount" "$D" "$EP.automountServiceAccountToken" "false"
	for probe in startupProbe livenessProbe readinessProbe; do
		want "$R" "$probe asks the exporter's loopback listener through the binary" "$D" "$EC.$probe.exec.command | join(\" \")" "/cactusfs export probe"
	done
	have "$R" "a memory limit" "$D" "$EC.resources.limits.memory"
	have "$R" "a CPU request" "$D" "$EC.resources.requests.cpu"
	want "$R" "the share is the claim exporter.claimName, mounted at /export" "$D" \
		"[($EP.volumes[] | select(.name == \"export\") | .persistentVolumeClaim.claimName), ($EC.volumeMounts[] | select(.name == \"export\") | .mountPath)] | join(\",\")" \
		"$(q "$V" '.exporter.claimName'),/export"
	want "$R" "CACTUSFS_EXPORT_TO is the mount" "$D" "$EC.env[] | select(.name == \"CACTUSFS_EXPORT_TO\") | .value" "/export"
	want "$R" "the key's ID of exporter.accessKeyID" "$D" "$EC.env[] | select(.name == \"CACTUSFS_EXPORT_ACCESS_KEY_ID\") | .value" "$(q "$V" '.exporter.accessKeyID')"
	want "$R" "the bucket of exporter.bucket" "$D" "$EC.env[] | select(.name == \"CACTUSFS_EXPORT_BUCKET\") | .value" "$(q "$V" '.exporter.bucket')"
	endpoint=$(q "$V" '.exporter.endpoint // ""')
	if [ -z "$endpoint" ]; then
		endpoint="https://$RELEASE.$NAMESPACE.svc.$(q "$V" '.clusterDomain'):$(q "$V" '.service.port')"
	fi
	want "$R" "the endpoint: this release's Service, over https" "$D" "$EC.env[] | select(.name == \"CACTUSFS_EXPORT_ENDPOINT\") | .value" "$endpoint"
	want "$R" "the secret is a file of the key secret of exporter.secretName" "$D" \
		"[($EC.env[] | select(.name == \"CACTUSFS_EXPORT_SECRET_FILE\") | .value), ($EP.volumes[] | select(.name == \"export-key\") | .secret | [.secretName, (.items | length), .items[0].key] | join(\"/\"))] | join(\",\")" \
		"/etc/cactusfs/export-key/secret,$(q "$V" '.exporter.secretName')/1/secret"
	want "$R" "no variable holds the secret's value" "$D" "[$EC.env[] | select(.valueFrom.secretKeyRef.key == \"secret\")] | length" "0"
	want "$R" "the listener is left at its loopback default" "$D" "[$EC.env[] | select(.name == \"CACTUSFS_EXPORT_LISTEN\")] | length" "0"
	ca=$(q "$V" '.exporter.caSecret // ""')
	if [ -n "$ca" ]; then
		want "$R" "the CA of exporter.caSecret, as a file" "$D" "$EC.env[] | select(.name == \"CACTUSFS_EXPORT_CA_FILE\") | .value" "/etc/cactusfs/export-ca/ca.crt"
	fi
	if [ "$policy" = true ]; then
		R="NetworkPolicy/$RELEASE-exporter"
		D=$(document NetworkPolicy "$RELEASE-exporter")
		[ -s "$D" ] || fail "$R" "the exporter's NetworkPolicy"
		want "$R" "selects the exporter's pods" "$D" ".spec.podSelector.matchLabels | $LABELS" "$EXPORTER_SELECTOR"
		want "$R" "both policy types" "$D" '.spec.policyTypes | sort | join(",")' "Egress,Ingress"
		want "$R" "nothing reaches the exporter" "$D" '(.spec.ingress // []) | length' "0"
		echo "TCP/9000 $own" >"$TMP/xegress.expected"
		if [ "$(q "$V" '.networkPolicy.dns | length')" != 0 ]; then
			echo "TCP/53,UDP/53 $(peers "$V" ".networkPolicy.dns")" >>"$TMP/xegress.expected"
		fi
		rules "$D" '.spec.egress' to >"$TMP/xegress.actual"
		same_rules "$R" egress "$TMP/xegress.expected" "$TMP/xegress.actual"
	fi
fi

if [ "$failures" -ne 0 ]; then
	echo "helm-assert: FAIL [$SET] $failures of $checks assertions do not hold" >&2
	exit 1
fi
echo "helm-assert: $SET - $checks assertions hold"

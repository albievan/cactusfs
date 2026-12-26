# CactusFS — one Dockerfile for the product image and for the tool image that
# `make` runs in. It needs nothing but a container engine:
#
#   docker build -t cactusfs .                 (or: podman build -t cactusfs .)
#   docker build --target builder -t cactusfs-builder .
#
# A build that is numbered is told so (`make image` does it; .git is not in
# the build context, so nothing here can count commits):
#
#   docker build --build-arg BUILD=412 --build-arg COMMIT=330028134523 -t cactusfs:0.7.0-412 .
#
# Without the arguments the binary says the release and "local build".
#
# Builders: BuildKit (`docker build` and `docker buildx build`, Docker 23 and
# later) and buildah (`podman build`). The classic builder of dockerd
# (DOCKER_BUILDKIT=0 against dockerd) is not supported: the stages here rely
# on the platform arguments (BUILDPLATFORM, TARGETOS, TARGETARCH), which only
# BuildKit and buildah set, and it builds every stage before the target.
#
# Every base image is public and pinned by digest. To move a pin, change the
# tag AND the digest together.
#
# The Docker Hub images here are named on Docker Hub: a plain `docker build .`
# pulls them from there, and the deployment script's default helm image
# (HELM_IMAGE) is this pin, which operators preload or allow through. make,
# and so CI, whose runners reach Docker Hub's limit on anonymous pulls, pulls
# the same images through Docker Hub's anonymous mirror (HUB_MIRROR, default
# mirror.gcr.io; PLAN BJ.8) with --build-arg's from scripts/hub-mirror-args.sh.
# The mirror serves them under the same names (library/<name> for an
# official image) and digests, and the engine checks the digest. To move a
# pin, check that the mirror serves it too:
#   docker buildx imagetools inspect mirror.gcr.io/<name>@sha256:<digest>

ARG GO_IMAGE=docker.io/library/golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c
ARG NODE_IMAGE=docker.io/library/node:24.21.0-trixie-slim@sha256:173f125896c3b47ddf056734c7ea789d04595a6a08769a8f78e0df642781fb66
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:e2e927ec666bae08560abb3c55d0659eceabb657f56b6782ab500a9fc7f555e3
ARG GOLANGCI_LINT_IMAGE=docker.io/golangci/golangci-lint:v2.14.0@sha256:ad862ba6b3798cbe0fd9fd7408d498fd74fbd2623a92406b2fd3898faf0bf98f
ARG HELM_IMAGE=docker.io/alpine/helm:4.3.0@sha256:a6cf54599ccb99d90cf0712b30f03fdb3cab062e6b94e0418cc4db7e8a1464b2
ARG DOCKER_CLI_IMAGE=docker.io/library/docker:29.8.1-cli@sha256:018edbc908e08fcc9dbf029c812c34251e9b4719e6f71ca0e5eae2a987d014ca
ARG BUF_IMAGE=docker.io/bufbuild/buf:1.73.0@sha256:75d8f756f0919dcded71e67968a91adfe55fe4dd62c4900c57bbfcd7fe625608
ARG OASDIFF_IMAGE=docker.io/tufin/oasdiff:v1.33.0@sha256:6263a96dd2ef0726c54e21fea9b8e1607eac4841add0079324b424c1f52b819c
ARG PNPM_VERSION=12.9.1
# Which build this is. VERSION is the release: internal/buildinfo/VERSION is
# where it is set, and a test of that package holds this default to it. BUILD
# numbers the build (0: not numbered) and COMMIT is the commit it was made
# from; both come from whoever builds.
ARG VERSION=0.24.0
ARG BUILD=0
ARG COMMIT=
# What the S3 compatibility suite drives the server with, besides the AWS SDK
# for Go: the AWS CLI and the S3 tests of Ceph. They are test tools of the
# builder image only; nothing of them is in the product. Each is pinned by
# the checksum of what is downloaded.
ARG PYTHON_IMAGE=docker.io/library/python:3.13-slim-trixie@sha256:70729b46c69b4f1e97c4822c1af3df53a1476cf5ddc6c087c0c10bc3a5678c2f
ARG AWSCLI_VERSION=2.37.12
ARG AWSCLI_SHA256_AMD64=e6d3c672fb36ed4b12c354c39a993eee2b34da1437cafb10bac4480840cfa83f
ARG AWSCLI_SHA256_ARM64=829c76096e05f743267d75098bc7cc7cfae799fc7e568554ebaa6d78e6aba753
ARG S3TESTS_COMMIT=5522d1c351f75bc00ae0f64f742f3f095f5939d9
ARG S3TESTS_SHA256=f0943e3ca3a68f5c8d9ce19d12879a3edca68de3293eef687533ab5caf2aca13
# What `make helm-lint` judges the chart's renders with: kubeconform, the
# Kubernetes JSON schemas of ONE version (so that it validates with the network
# off) and yq, which scripts/helm-assert.sh reads the renders with. kubeconform
# is Apache-2.0 and yq is MIT. Tools of the builder image only; nothing of them
# is in the product. Each is pinned by the checksum of what is downloaded;
# to move a pin, change the version (or commit) AND its checksums together.
# The schemas are single files of yannh/kubernetes-json-schema at one commit,
# from its directory v<version>-standalone-strict: one for each kind the chart
# renders, listed with its checksum in the helmtools stage. (The whole
# repository is several GB.) The version is that of the Kubernetes deployed to.
ARG KUBECONFORM_VERSION=0.8.0
ARG KUBECONFORM_SHA256_AMD64=9bc2bffbf71f261128533edaf912153948b7ff238f9a531ae6d34466ec287883
ARG KUBECONFORM_SHA256_ARM64=1f53fc8e81258197a35e8603054162a5af1de8c5af13746c71ab680d9534ed87
ARG YQ_VERSION=4.54.1
ARG YQ_SHA256_AMD64=e68a456f90c577af3fe4960184b3a3cf5c461e0348407c10f107da3a5fec8972
ARG YQ_SHA256_ARM64=8c27f6e7476fb5acefb9352e3d30f6bc2dc93f1956eb92e8da727173fb7ec6d3
ARG K8S_SCHEMAS_VERSION=1.36.0
ARG K8S_SCHEMAS_COMMIT=817113f21a2643311cbc3e992bb44ffe1c416c54
# What `make observability-check` judges the alerting rules with: promtool, of
# the Prometheus release (Apache-2.0). A tool of the builder image only;
# nothing of it is in the product. Only promtool is unpacked from the release
# archive, which is pinned by its checksum for each architecture; to move the
# pin, change the version AND both checksums. The checksums are those of
#   https://github.com/prometheus/prometheus/releases/download/v<version>/prometheus-<version>.linux-<arch>.tar.gz
# as the release's own sha256sums.txt lists them; the stage that downloads
# the archive fails the build of the builder image when one does not match.
ARG PROMETHEUS_VERSION=3.15.0
ARG PROMTOOL_SHA256_AMD64=2a542df32eac02ee17b9d844fb2aa1de00dafa5476579ba8a3ba862e9d572ea0
ARG PROMTOOL_SHA256_ARM64=f1f90ec08e849d494ca66c611470afc50192f0355f1a61c33f2cbde02d067823
# What `make sbom` and `make sign-verify` work with (ADR-0021): syft, which
# writes the SBOMs, cosign, which signs and verifies, and the registry the
# gate starts as a throw-away container and pushes to. All three are
# Apache-2.0, tools of the builder image and of the gate only; nothing of them
# is in the product. cosign is the binary of the release and syft the archive
# of the release (of it, the one file `syft`), each pinned by its checksum for
# each architecture; the registry image is pinned by digest and is not a stage
# here: scripts/lib-supplychain.sh reads the pin from this line. To move a pin,
# change the version AND its checksums (or the tag AND the digest) together -
# and for cosign read the release notes first: the flags for signing without a
# transparency log are in scripts/lib-supplychain.sh and differ between major
# versions (cosign 3 is not a drop-in).
# The checksums are those of
#   https://github.com/sigstore/cosign/releases/download/v<version>/cosign-linux-<arch>
#   https://github.com/anchore/syft/releases/download/v<version>/syft_<version>_linux_<arch>.tar.gz
# as the releases' own cosign_checksums.txt and syft_<version>_checksums.txt
# list them; the digest is that of the index:
#   docker buildx imagetools inspect registry:<tag>
# A download that does not match its checksum fails the build of the builder
# image, and the gate starts no registry that is not pinned by digest.
ARG COSIGN_VERSION=2.6.1
ARG COSIGN_SHA256_AMD64=064954c5d8c7e3b28188eee5b1727b31c411550bc5fefd41aa672d3c761d103a
ARG COSIGN_SHA256_ARM64=56a16480bdd56ec789abaa65924402f6b92c0041f06885995853c05567b76f34
ARG SYFT_VERSION=1.54.1
ARG SYFT_SHA256_AMD64=c069905b391cc4c20a5ba65ad5c10be2a7ba074f8ea6ad203e24d14e303dad47
ARG SYFT_SHA256_ARM64=dfdf0537610113edbefe1f1fc6548bc957b2d77439636ec824fcf0e10d46d054
ARG REGISTRY_IMAGE=docker.io/library/registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373
# The build platform, declared here for the FROM lines that use it: BuildKit
# and buildah set it anyway; the classic build API of Podman's Docker API sets
# nothing, and scripts/image-binaries.sh passes it then.
ARG BUILDPLATFORM

# --- node: Node.js and pnpm, on the build host's architecture -----------------
FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS node
ARG PNPM_VERSION
RUN npm install --global --no-fund --no-audit "pnpm@${PNPM_VERSION}"

# --- web: the console bundle ---------------------------------------------------
FROM node AS web
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

# --- build: the cactusfs binary, cross-compiled for the target platform --------
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION
ARG BUILD
ARG COMMIT
WORKDIR /src
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" GOTOOLCHAIN=local \
    go build -trimpath -buildvcs=false -tags console \
      -ldflags "-s -w \
        -X github.com/albievan/cactusfs/internal/buildinfo.version=${VERSION} \
        -X github.com/albievan/cactusfs/internal/buildinfo.build=${BUILD} \
        -X github.com/albievan/cactusfs/internal/buildinfo.commit=${COMMIT} \
        -X github.com/albievan/cactusfs/internal/buildinfo.packaging=image" \
      -o /out/cactusfs ./cmd/cactusfs \
 # The directories a volume is mounted on. A volume takes the ownership of the
 # directory it is first mounted on, and the image runs as a user that is not
 # root, so they must exist in the image and belong to that user.
 && mkdir -p /out/var/data1 /out/var/data2 /out/var/data3 /out/var/data4 /out/var/meta /out/var/config /out/var/secrets /out/var/backup/shared \
 # What the binary was told it is, for the folder `make image-binaries` writes
 # (the image-binaries stage): the same build arguments as the flags above.
 && printf 'version=%s\nbuild=%s\ncommit=%s\npackaging=image\n' "${VERSION}" "${BUILD}" "${COMMIT}" >/out/BUILDINFO

# --- pinned tools that are not Go modules --------------------------------------
FROM ${GOLANGCI_LINT_IMAGE} AS golangci-lint
FROM ${HELM_IMAGE} AS helm
FROM ${DOCKER_CLI_IMAGE} AS docker-cli
FROM ${BUF_IMAGE} AS buf
FROM ${OASDIFF_IMAGE} AS oasdiff

# --- s3tools: the AWS CLI and ceph/s3-tests, for the compatibility suite --------
FROM ${PYTHON_IMAGE} AS s3tools
ARG TARGETARCH
ARG AWSCLI_VERSION
ARG AWSCLI_SHA256_AMD64
ARG AWSCLI_SHA256_ARM64
ARG S3TESTS_COMMIT
ARG S3TESTS_SHA256
COPY scripts/fetch.py /usr/local/bin/fetch.py
# The AWS CLI, version 2: the installer of the release, by its checksum.
RUN case "${TARGETARCH}" in \
      amd64) arch=x86_64; sum="${AWSCLI_SHA256_AMD64}" ;; \
      arm64) arch=aarch64; sum="${AWSCLI_SHA256_ARM64}" ;; \
      *) echo "no AWS CLI for ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && python /usr/local/bin/fetch.py "https://awscli.amazonaws.com/awscli-exe-linux-${arch}-${AWSCLI_VERSION}.zip" "$sum" /tmp/awscli \
 && /tmp/awscli/aws/install --install-dir /opt/aws-cli --bin-dir /opt/aws-cli/bin \
 && rm -rf /tmp/awscli \
 && /opt/aws-cli/bin/aws --version
# ceph/s3-tests at one commit, and the packages it imports, each by its hash.
COPY test/s3compat/tools/requirements.lock /tmp/requirements.lock
RUN python /usr/local/bin/fetch.py "https://github.com/ceph/s3-tests/archive/${S3TESTS_COMMIT}.tar.gz" "${S3TESTS_SHA256}" /tmp/s3tests \
 && mkdir -p /opt/s3tests && mv "/tmp/s3tests/s3-tests-${S3TESTS_COMMIT}" /opt/s3tests/src \
 && python -m venv /opt/s3tests/venv \
 && /opt/s3tests/venv/bin/pip install --no-cache-dir --disable-pip-version-check --require-hashes --no-deps --only-binary :all: -r /tmp/requirements.lock \
 && /opt/s3tests/venv/bin/python -c "import boto3, pytest, munch, isodate, pytz, requests"

# --- helmtools: kubeconform, its schemas and yq, for the chart's gate ------------
FROM ${PYTHON_IMAGE} AS helmtools
ARG TARGETARCH
ARG KUBECONFORM_VERSION
ARG KUBECONFORM_SHA256_AMD64
ARG KUBECONFORM_SHA256_ARM64
ARG YQ_VERSION
ARG YQ_SHA256_AMD64
ARG YQ_SHA256_ARM64
ARG K8S_SCHEMAS_VERSION
ARG K8S_SCHEMAS_COMMIT
COPY scripts/fetch.py /usr/local/bin/fetch.py
# The binaries of the releases, each by its checksum.
RUN case "${TARGETARCH}" in \
      amd64) kubeconform_sum="${KUBECONFORM_SHA256_AMD64}"; yq_sum="${YQ_SHA256_AMD64}" ;; \
      arm64) kubeconform_sum="${KUBECONFORM_SHA256_ARM64}"; yq_sum="${YQ_SHA256_ARM64}" ;; \
      *) echo "no kubeconform or yq for ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && python /usr/local/bin/fetch.py "https://github.com/yannh/kubeconform/releases/download/v${KUBECONFORM_VERSION}/kubeconform-linux-${TARGETARCH}.tar.gz" "$kubeconform_sum" /tmp/kubeconform kubeconform \
 && python /usr/local/bin/fetch.py "https://github.com/mikefarah/yq/releases/download/v${YQ_VERSION}/yq_linux_${TARGETARCH}.tar.gz" "$yq_sum" /tmp/yq "yq_linux_${TARGETARCH}" \
 && mkdir -p /opt/helmtools/bin \
 && install -m 0755 /tmp/kubeconform/kubeconform /opt/helmtools/bin/kubeconform \
 && install -m 0755 "/tmp/yq/yq_linux_${TARGETARCH}" /opt/helmtools/bin/yq \
 && rm -rf /tmp/kubeconform /tmp/yq \
 && /opt/helmtools/bin/kubeconform -v && /opt/helmtools/bin/yq --version
# The schema of each kind the chart renders - and of the Namespace, the
# Secrets, the Role and the ClusterRole deploy/deploy.sh writes itself (make
# deploy-check, PLAN 10.9) -
# each file by its checksum, named
# as kubeconform looks for it: <kind>-<group>-<version>.json, the kind in lower
# case, the first label of the group, and no group for the core one. A kind
# that is not in this list fails `make helm-lint` - kubeconform is given no
# other place to look and skips nothing - so a new kind of the chart is a new
# line here.
RUN schema() { python /usr/local/bin/fetch.py --file \
      "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/${K8S_SCHEMAS_COMMIT}/v${K8S_SCHEMAS_VERSION}-standalone-strict/$1.json" \
      "$2" "/opt/kubernetes-schemas/v${K8S_SCHEMAS_VERSION}-standalone-strict/$1.json"; } \
 && schema statefulset-apps-v1           cfa6579916fc2a1be0deb6372a3c67c3747a212131d0cb7b342d645f65639987 \
 && schema deployment-apps-v1            3725782fb01e3f27d8be2da565e2d653d7b78bf6debe5440804cea993c87b8f9 \
 && schema service-v1                    8bf019854daed511e7c174896a898173fa65d88ec5937c687a37303d4cc9351b \
 && schema networkpolicy-networking-v1   f6324cc464f62228b0418f438d167208e4f86c7e3677ba30f608e79a8b26ba79 \
 && schema poddisruptionbudget-policy-v1 92b2b2cf7c193b9d10943e7785ebe6eefce439d9e1e34e5fd9e820155a657137 \
 && schema storageclass-storage-v1       9704bb88ec73ed37f8d565dbd2d2ee1e8ee61b5ec63c96a5a61926d6971ef3c9 \
 && schema persistentvolume-v1           ddff73572bf0965cecf9c160949a1c416f4f9e8ade7f46a649767589a1e2783c \
 && schema serviceaccount-v1             8193d6c3561475c6d3d5c44e1faedb1df53905373d904bc17015694326d659cf \
 && schema role-rbac-v1                  dfe8fb03b1642f985b57b12edd1727b6867c13ed4b6761ef81bdd51b1d236711 \
 && schema rolebinding-rbac-v1           b12ea4163fc37df2e02192b4291b1b7c28836e3e7665d989dd538bfcffa10076 \
 && schema namespace-v1                  324fae677b98d1a6d54340db0c334d053e8ffbafceb3f73326e41de2610d5843 \
 && schema secret-v1                     de761ccb06bd1d2c641fb57397f61b68e7ff53a384f0817ce40e5ded8cee86f3 \
 && schema clusterrole-rbac-v1           0777f91c4fa08bd3989b6db8c59dad0429a63dec8f59e883ff55c947a14d0d5f \
 && ls -l "/opt/kubernetes-schemas/v${K8S_SCHEMAS_VERSION}-standalone-strict"

# --- promtools: promtool, for the gate of the alerting rules ---------------------
FROM ${PYTHON_IMAGE} AS promtools
ARG TARGETARCH
ARG PROMETHEUS_VERSION
ARG PROMTOOL_SHA256_AMD64
ARG PROMTOOL_SHA256_ARM64
COPY scripts/fetch.py /usr/local/bin/fetch.py
# The archive of the release, by its checksum; of it, promtool and no more.
RUN case "${TARGETARCH}" in \
      amd64) sum="${PROMTOOL_SHA256_AMD64}" ;; \
      arm64) sum="${PROMTOOL_SHA256_ARM64}" ;; \
      *) echo "no promtool for ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && release="prometheus-${PROMETHEUS_VERSION}.linux-${TARGETARCH}" \
 && python /usr/local/bin/fetch.py "https://github.com/prometheus/prometheus/releases/download/v${PROMETHEUS_VERSION}/${release}.tar.gz" "$sum" /tmp/prometheus "${release}/promtool" \
 && mkdir -p /opt/promtools/bin \
 && install -m 0755 "/tmp/prometheus/${release}/promtool" /opt/promtools/bin/promtool \
 && rm -rf /tmp/prometheus \
 && /opt/promtools/bin/promtool --version

# --- supplychain: cosign and syft, for the SBOM and signature gates ---------------
FROM ${PYTHON_IMAGE} AS supplychain
ARG TARGETARCH
ARG COSIGN_VERSION
ARG COSIGN_SHA256_AMD64
ARG COSIGN_SHA256_ARM64
ARG SYFT_VERSION
ARG SYFT_SHA256_AMD64
ARG SYFT_SHA256_ARM64
COPY scripts/fetch.py /usr/local/bin/fetch.py
# The binary of cosign's release and, of the archive of syft's, the one file
# `syft`; each by its checksum.
RUN case "${TARGETARCH}" in \
      amd64) cosign_sum="${COSIGN_SHA256_AMD64}"; syft_sum="${SYFT_SHA256_AMD64}" ;; \
      arm64) cosign_sum="${COSIGN_SHA256_ARM64}"; syft_sum="${SYFT_SHA256_ARM64}" ;; \
      *) echo "no cosign or syft for ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && python /usr/local/bin/fetch.py --file "https://github.com/sigstore/cosign/releases/download/v${COSIGN_VERSION}/cosign-linux-${TARGETARCH}" "$cosign_sum" /tmp/cosign/cosign \
 && python /usr/local/bin/fetch.py "https://github.com/anchore/syft/releases/download/v${SYFT_VERSION}/syft_${SYFT_VERSION}_linux_${TARGETARCH}.tar.gz" "$syft_sum" /tmp/syft syft \
 && mkdir -p /opt/supplychain/bin \
 && install -m 0755 /tmp/cosign/cosign /opt/supplychain/bin/cosign \
 && install -m 0755 /tmp/syft/syft /opt/supplychain/bin/syft \
 && rm -rf /tmp/cosign /tmp/syft \
 && /opt/supplychain/bin/cosign version && SYFT_CHECK_FOR_APP_UPDATE=false /opt/supplychain/bin/syft version

# --- builder: the image every `make` target runs in ----------------------------
# Go tools (gofumpt, goimports, govulncheck, go-licenses) are NOT installed
# here: they are pinned by `tool` directives in go.mod and run with `go tool`.
FROM ${GO_IMAGE} AS builder
COPY --from=node /usr/local/bin/ /usr/local/bin/
COPY --from=node /usr/local/lib/node_modules/ /usr/local/lib/node_modules/
COPY --from=golangci-lint /usr/bin/golangci-lint /usr/local/bin/golangci-lint
COPY --from=helm /usr/bin/helm /usr/local/bin/helm
COPY --from=buf /usr/local/bin/buf /usr/local/bin/buf
COPY --from=oasdiff /usr/bin/oasdiff /usr/local/bin/oasdiff
COPY --from=docker-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker-cli /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
# Python is here for ceph/s3-tests only: the venv refers to it by this path.
COPY --from=s3tools /usr/local/bin/python3.13 /usr/local/bin/python3.13
COPY --from=s3tools /usr/local/lib/libpython3.13.so.1.0 /usr/local/lib/libpython3.13.so.1.0
COPY --from=s3tools /usr/local/lib/python3.13/ /usr/local/lib/python3.13/
COPY --from=s3tools /opt/aws-cli/ /opt/aws-cli/
COPY --from=s3tools /opt/s3tests/ /opt/s3tests/
# kubeconform, yq and the Kubernetes schemas kubeconform reads from this
# directory instead of the network (scripts/helm-lint.sh).
COPY --from=helmtools /opt/helmtools/bin/ /usr/local/bin/
COPY --from=helmtools /opt/kubernetes-schemas/ /opt/kubernetes-schemas/
RUN git config --system --add safe.directory '*' \
 && ldconfig \
 && ln -s /opt/aws-cli/bin/aws /usr/local/bin/aws \
 && ln -s python3.13 /usr/local/bin/python3 && ln -s python3 /usr/local/bin/python \
 && go version && node --version && pnpm --version \
 && golangci-lint version && helm version --short && docker --version && buf --version && oasdiff --version \
 && aws --version && /opt/s3tests/venv/bin/python -c "import ssl, boto3, pytest; print('s3-tests', ssl.OPENSSL_VERSION)"
RUN kubeconform -v && yq --version && ls -d /opt/kubernetes-schemas/v*-standalone-strict
# promtool, for the alerting rules (scripts/observability.sh).
COPY --from=promtools /opt/promtools/bin/ /usr/local/bin/
RUN promtool --version
# cosign and syft, for the SBOMs and the signatures (scripts/lib-supplychain.sh).
# Neither is asked whether a newer one exists: the builder calls nothing.
COPY --from=supplychain /opt/supplychain/bin/ /usr/local/bin/
RUN cosign version && SYFT_CHECK_FOR_APP_UPDATE=false syft version
ENV CACTUSFS_IN_BUILDER=1 \
    GOTOOLCHAIN=local \
    GOCACHE=/cache/go-build \
    GOMODCACHE=/cache/go-mod \
    GOLANGCI_LINT_CACHE=/cache/golangci-lint \
    CI=true
WORKDIR /src

# --- image-binaries: the binaries of the image, as files ---------------------
# What `make image-binaries` exports (scripts/image-binaries.sh): for each
# architecture, the very binary the product image holds - built as an image's
# binary, which never offers to replace itself (internal/buildinfo, Packaging)
# - and what it was told it is. scripts/image-binaries.sh builds it as an
# image and copies the files out of a container that is created and never
# started, which every engine and builder can do.
FROM scratch AS image-binaries
ARG TARGETARCH
COPY --from=build /out/cactusfs /linux-${TARGETARCH}/cactusfs
COPY --from=build /out/BUILDINFO /BUILDINFO

# --- binaries: what from-binaries takes its binary from ------------------------
# Replaced by the named build context `binaries` - a folder `make
# image-binaries` wrote - when one is given (a build context of a stage's name
# takes that stage's place). Without it, it is the stage above, so that a
# build of every stage, or of the default target, never looks for an image
# called "binaries"; but then from-binaries compiles, which is not what it is
# for.
FROM image-binaries AS binaries

# --- volumes: the directories a volume is mounted on, for from-binaries ------
# The tree of /out/var of the build stage, made without a RUN and without the
# Go stage, so that an image made from binaries needs neither. It is a tar of
# empty directories (deploy/image/volumes.tar, unpacked by ADD): WORKDIR in a
# scratch stage makes the directories with BuildKit, but buildah (podman
# build) keeps only the last one. Keep the tar and the mkdir of the build
# stage in step; they are owned by 65532 when from-binaries copies them.
FROM scratch AS volumes
ADD deploy/image/volumes.tar /

# --- from-binaries: the product image, from a folder of binaries ---------------
# The image of the final stage, made from the folder `make image-binaries`
# writes instead of from source; `make image-from-binaries`
# (scripts/image-from-binaries.sh) holds the two equal. The folder is the
# named build context `binaries`:
#   docker buildx build --platform linux/<arch> --target from-binaries \
#     --build-context binaries=dist/image \
#     --build-arg VERSION=<version> --build-arg BUILD=<build> --build-arg COMMIT=<commit> -t <tag> .
# Its binaries must be executable (the export makes them so); their mode is
# kept, as the final stage keeps the build's. The labels come from the build
# arguments, not from the folder: whoever builds it (the deployment script,
# PLAN 10.4) reads the folder's BUILDINFO, passes all three, checks SHA256SUMS
# first and, afterwards, the image's labels and its /cactusfs against them.
# Like the final stage it has no RUN, so it is made for any architecture
# without emulation. Keep the two in step: what one says, the other says.
FROM ${RUNTIME_IMAGE} AS from-binaries
ARG TARGETARCH
ARG VERSION
ARG BUILD
ARG COMMIT
LABEL org.opencontainers.image.title="cactusfs" \
      org.opencontainers.image.description="S3-compatible, erasure-coded object store" \
      org.opencontainers.image.source="https://github.com/albievan/cactusfs" \
      org.opencontainers.image.version="${VERSION}-${BUILD}" \
      org.opencontainers.image.revision="${COMMIT}"
COPY --from=binaries linux-${TARGETARCH}/cactusfs /cactusfs
COPY --from=volumes --chown=65532:65532 /var/ /var/lib/cactusfs/
USER 65532:65532
EXPOSE 9000 9001 9002 9003
ENTRYPOINT ["/cactusfs"]
CMD ["server"]

# --- final: the product image ---------------------------------------------------
# Distroless static, non-root, no shell. Run it with a read-only root
# filesystem and all capabilities dropped.
FROM ${RUNTIME_IMAGE}
ARG VERSION
ARG BUILD
ARG COMMIT
LABEL org.opencontainers.image.title="cactusfs" \
      org.opencontainers.image.description="S3-compatible, erasure-coded object store" \
      org.opencontainers.image.source="https://github.com/albievan/cactusfs" \
      org.opencontainers.image.version="${VERSION}-${BUILD}" \
      org.opencontainers.image.revision="${COMMIT}"
COPY --from=build /out/cactusfs /cactusfs
COPY --from=build --chown=65532:65532 /out/var/ /var/lib/cactusfs/
USER 65532:65532
EXPOSE 9000 9001 9002 9003
ENTRYPOINT ["/cactusfs"]
CMD ["server"]

# mediavault-k8s-tools: helm, kubectl, kind, kubeconform and yq for the chart's
# render tests (deploy/test/render) and the kind cluster test
# (deploy/test/kind.sh, with Calico), locally and in CI, so none of them is installed on
# the host and every run uses the same versions. Every binary comes from its
# project's official release URL at a pinned version and is checked against
# a pinned SHA-256 taken from the project's published checksum file (kind, kubeconform and yq also match the
# GitHub release asset digests). The kubeconform schemas are baked in, so a
# render check runs with --network none.
#
#   docker build -t mediavault-k8s-tools deploy/test/k8s-tools
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

ARG TARGETARCH
ARG HELM_VERSION=v4.3.3
ARG KUBECTL_VERSION=v1.37.4
ARG KIND_VERSION=v0.33.0
ARG KUBECONFORM_VERSION=v0.8.0
# yq turns rendered YAML into JSON for the standard-library render test.
ARG YQ_VERSION=v4.55.1
# yannh/kubernetes-json-schema at a fixed commit; the schema hashes below
# were recorded on first download (the repository publishes no checksums).
ARG SCHEMA_COMMIT=8f3a9bddccbbf525cf0ec3580f752659011e1fa8
ARG SCHEMA_K8S=v1.37.4

# docker-cli and buildx let kind and the cluster test drive the host's
# Docker through a mounted socket.
RUN apk add --no-cache bash curl ca-certificates docker-cli docker-cli-buildx jq git

RUN set -eu; \
    case "$TARGETARCH" in \
      arm64) helm=4df87b2eb63600185b960efb3eb16524e4cc50a0165555943639fae4ca462637; \
             kubectl=266da77a984d697e61062c7e37ddfee81b95804913ea7e564a9188a04784d871; \
             kind=20022bee6cfcd5086cb7234d218e3454e6090022f2a8f55d1fa7fcf42c3867a2; \
             kubeconform=1f53fc8e81258197a35e8603054162a5af1de8c5af13746c71ab680d9534ed87; \
             yq=69d0349df0e6b6bcedc7261d4672c09169505fbbbce277e4a20dcec8ee7580e9 ;; \
      amd64) helm=6cdf79e68da335e67f615c89c9ff090ff4733dbfef5ee8fd5f93ffbdd7460656; \
             kubectl=dbb78632a3ce9f64c5dbe98bf4200d3063ef67f806745cdf95caf0e1497f4ca8; \
             kind=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d; \
             kubeconform=9bc2bffbf71f261128533edaf912153948b7ff238f9a531ae6d34466ec287883; \
             yq=6e92be74575f4a03255b0aff9f7fcba37071a26c955387d4f62ca21ed4e190e9 ;; \
      *) echo "unsupported arch $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    cd /tmp; \
    curl -fsSLo helm.tgz "https://get.helm.sh/helm-${HELM_VERSION}-linux-${TARGETARCH}.tar.gz"; \
    echo "$helm  helm.tgz" | sha256sum -c -; \
    tar -xzf helm.tgz "linux-${TARGETARCH}/helm"; install -m 0755 "linux-${TARGETARCH}/helm" /usr/local/bin/helm; \
    curl -fsSLo kubectl "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl"; \
    echo "$kubectl  kubectl" | sha256sum -c -; install -m 0755 kubectl /usr/local/bin/kubectl; \
    curl -fsSLo kind "https://github.com/kubernetes-sigs/kind/releases/download/${KIND_VERSION}/kind-linux-${TARGETARCH}"; \
    echo "$kind  kind" | sha256sum -c -; install -m 0755 kind /usr/local/bin/kind; \
    curl -fsSLo kc.tgz "https://github.com/yannh/kubeconform/releases/download/${KUBECONFORM_VERSION}/kubeconform-linux-${TARGETARCH}.tar.gz"; \
    echo "$kubeconform  kc.tgz" | sha256sum -c -; \
    tar -xzf kc.tgz kubeconform; install -m 0755 kubeconform /usr/local/bin/kubeconform; \
    curl -fsSLo yq "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_${TARGETARCH}"; \
    echo "$yq  yq" | sha256sum -c -; install -m 0755 yq /usr/local/bin/yq; \
    rm -rf /tmp/*

RUN set -eu; \
    d="/schemas/${SCHEMA_K8S}-standalone-strict"; mkdir -p "$d"; cd "$d"; \
    while read -r sum f; do \
      curl -fsSLo "$f" "https://raw.githubusercontent.com/yannh/kubernetes-json-schema/${SCHEMA_COMMIT}/${SCHEMA_K8S}-standalone-strict/$f"; \
      echo "$sum  $f" | sha256sum -c -; \
    done <<'EOF'
fed751af12c2873a7db2b4cd1294c2959497fda8520f1fc8e5d21adf967ad72e configmap-v1.json
84c4990d07d34fb8f7b62f1fda442e8ba25da93dc77bb737c4a901e4d6ae8780 cronjob-batch-v1.json
0b64451c0b8c36ea06dfebf952718810ae24a07779fb0ed2a6b03f1cc8735a54 deployment-apps-v1.json
4e0f63ad84c2bf22565e489d1f4b885ddaa9f6bf7cff1ddd562553760afe4d79 ingress-networking-v1.json
1dbe7c98d227ab2614d85d4e70c2d04872239bb91c4ed30abc2cfadccef40e4b job-batch-v1.json
f6324cc464f62228b0418f438d167208e4f86c7e3677ba30f608e79a8b26ba79 networkpolicy-networking-v1.json
ddff73572bf0965cecf9c160949a1c416f4f9e8ade7f46a649767589a1e2783c persistentvolume-v1.json
71ef77ba30d96ec6d07bcfd8af9884ab83f4d877484579cad7f517804216bc1c persistentvolumeclaim-v1.json
e7629f45cce4493f02b9b5d97638a5b832fb5f28cdc978a5d786ab5b2981f617 pod-v1.json
de761ccb06bd1d2c641fb57397f61b68e7ff53a384f0817ce40e5ded8cee86f3 secret-v1.json
8bf019854daed511e7c174896a898173fa65d88ec5937c687a37303d4cc9351b service-v1.json
8193d6c3561475c6d3d5c44e1faedb1df53905373d904bc17015694326d659cf serviceaccount-v1.json
EOF

# Calico for the cluster test: kind's own CNI (kindnet) enforces
# NetworkPolicy but always lets DNS through and does not apply a pod's
# egress policy to its own node (where kind's API server listens), so the
# worker's "no egress at all" could not be proven on it. The manifest is the
# release's, checksummed; its images are pinned here by digest.
ARG CALICO_VERSION=v3.33.1
ARG CALICO_SHA256=3368e62807b949438842e31f46c9b6df741731b4c755d0a622dd062b2cb20495
RUN set -eu; mkdir -p /opt/calico; cd /opt/calico; \
    curl -fsSLo calico.yaml "https://raw.githubusercontent.com/projectcalico/calico/${CALICO_VERSION}/manifests/calico.yaml"; \
    echo "$CALICO_SHA256  calico.yaml" | sha256sum -c -; \
    sed -i \
      -e "s|quay.io/calico/calico:${CALICO_VERSION}\$|quay.io/calico/calico:${CALICO_VERSION}@sha256:fc7c26a079896ada2bea3b0bd7732430e0b095a9af726ed2150fe0894d748d4b|" \
      -e "s|quay.io/calico/node:${CALICO_VERSION}\$|quay.io/calico/node:${CALICO_VERSION}@sha256:1820b229f4aa6192bd2fc73930fcebd724387e6b8ff944c45061e81529bbd337|" \
      -e "s|quay.io/calico/third-party-cni-plugins:${CALICO_VERSION}\$|quay.io/calico/third-party-cni-plugins:${CALICO_VERSION}@sha256:3e1f07559df83c36cc3ff6db7d288e8893893ea9517434d5d9cf1e326737b6f3|" \
      calico.yaml; \
    if grep -E 'image: ' calico.yaml | grep -v '@sha256:'; then echo "unpinned Calico image" >&2; exit 1; fi

ENV KUBECONFORM_SCHEMAS=/schemas KUBECONFORM_K8S_VERSION=1.37.4
# Helm's caches and config go to a writable place when run as any user.
ENV HELM_CACHE_HOME=/tmp/helm/cache HELM_CONFIG_HOME=/tmp/helm/config HELM_DATA_HOME=/tmp/helm/data
WORKDIR /work

#!/usr/bin/env bash

GITROOT="$(git rev-parse --show-toplevel)"
export GITROOT
# shellcheck source=/dev/null
source "${GITROOT}/dev/env/scripts/lib.sh"
# shellcheck source=/dev/null
source "${GITROOT}/dev/env/scripts/docker.sh"
# shellcheck source=/dev/null
source "${GITROOT}/scripts/lib/external_config.sh"

init
if [[ "$ENABLE_EXTERNAL_CONFIG" == "true" ]]; then
    init_chamber
    export CHAMBER_SECRET_BACKEND=secretsmanager
else
    add_bin_to_path
    ensure_tool_installed chamber
    export CHAMBER_SECRET_BACKEND=null
fi

log "** Preparing ACSCS Environment **"
print_env

# Create Namespaces.
apply "${MANIFESTS_DIR}/shared"
create-imagepullsecrets

if [[ "$INSTALL_OPENSHIFT_ROUTER" == "true" ]]; then
    log "Installing OpenShift Router"
    apply "${MANIFESTS_DIR}/openshift-router"
elif [[ "$EXPOSE_OPENSHIFT_ROUTER" == "true" ]]; then
    log "Exposing OpenShift Router"
    oc patch configs.imageregistry.operator.openshift.io/cluster --type merge -p '{"spec":{"defaultRoute":true}}'
else
    log "Skipping installation of OpenShift Router"
fi

if [[ "$INSTALL_ARGOCD" == "true" ]]; then
    log "Installing ArgoCD"
    kubectl create namespace argocd --dry-run=client -o yaml | kubectl apply -f -
    kubectl apply -n argocd -f https://raw.githubusercontent.com/argoproj/argo-cd/stable/manifests/install.yaml
elif [[ "$INSTALL_OPENSHIFT_GITOPS" == "true" ]]; then
    log "Installing Openshift GitOps"
    apply "${MANIFESTS_DIR}/openshift-gitops"
else
    log "One of ArgoCD or OpenShift GitOps must be installed"
    exit 1
fi

if [[ "$CLUSTER_TYPE" == "crc" ]]; then
    log "Adding kubeadmin to the cluster-admins group for ArgoCD access"
    oc get group cluster-admins >/dev/null 2>&1 || oc adm groups new cluster-admins
    oc adm groups add-users cluster-admins kubeadmin
    oc adm policy add-cluster-role-to-group cluster-admin cluster-admins
fi


if [[ "$INSTALL_EXTERNAL_SECRETS" == "true" ]]; then # pragma: allowlist secret
    log "Installing External Secrets Operator"

    helm repo add external-secrets https://charts.external-secrets.io 2>/dev/null || true
    helm repo update external-secrets

    helm upgrade --install external-secrets \
        external-secrets/external-secrets \
        --version "$EXTERNAL_SECRETS_VERSION" \
        --namespace rhacs-external-secrets \
        --create-namespace \
        --wait \
        --timeout 5m

    chamber exec external-secrets -- apply "${MANIFESTS_DIR}/external-secrets"
else
    log "Skipping installation of External Secrets Operator"
fi

# skip manifests if openshift cluster using is_openshift_cluster
if ! is_openshift_cluster "$CLUSTER_TYPE"; then
    apply "${MANIFESTS_DIR}/monitoring"
fi

if [[ "$INSTALL_EXTERNAL_DNS" == "true" ]]; then
    log "Installing ExternalDNS for OpenShift"
    apply "${MANIFESTS_DIR}/external-dns-operator"
    wait_for_crd externaldnses.externaldns.olm.openshift.io

    source "${GITROOT}/dev/env/scripts/get-infrastructure-name.sh"
    export EXTERNAL_DNS_NAME=${INFRASTRUCTURE_NAME}
    chamber exec e2e-external-dns -- apply "${MANIFESTS_DIR}/external-dns"
else
    log "Skipping installation of ExternalDNS"
fi

if [[ "$CLUSTER_TYPE"  == "kind" ]]; then
    log "Ensuring operator images exist from the dev Helm chart"
    ensure_operator_image_exists.sh
fi

log "Installing rhacs-operator Helm chart"
helm upgrade --install rhacs-operator-dev rhacs-operator \
    --repo "$ACS_OPERATOR_CHART_REPO" \
    --version "$ACS_OPERATOR_CHART_VERSION" \
    --namespace "$ACSCS_NAMESPACE" \
    --values "$GITROOT/dev/env/values/rhacs-operator/values.yaml" \
    --wait \
    --timeout 5m

log
log "** Bootstrapping complete **"
log

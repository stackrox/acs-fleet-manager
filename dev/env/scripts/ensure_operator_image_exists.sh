#!/usr/bin/env bash
set -eo pipefail

if [[ "$CLUSTER_TYPE" != "kind" ]]; then
    exit 0
fi

operator_images=$(helm template rhacs-operator rhacs-operator \
    --repo "$ACS_OPERATOR_CHART_REPO" \
    --version "$ACS_OPERATOR_CHART_VERSION" \
    --values dev/env/values/rhacs-operator/values.yaml |
    yq -o json -M |
    jq -rs '[.. | objects | .image? | strings] | unique[]')

for operator_image in $operator_images; do
    docker pull "$operator_image"
    kind load docker-image "$operator_image"
done

#!/usr/bin/env bash
set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
render_dir="$(mktemp -d)"
trap 'rm -rf "$render_dir"' EXIT

helm template policy-regression "$chart_dir" --output-dir "$render_dir/managed" \
  --set-string secrets.stringData.DATABASE_URL=postgres://synthetic/test \
  --set-string secrets.stringData.API_KEY=synthetic-api-key \
  --set-string secrets.stringData.TAXONOMY_ORGANIZATION_POLICY_TOKEN=synthetic-policy-token >/dev/null
grep -qx '  TAXONOMY_ORGANIZATION_POLICY_TOKEN: "synthetic-policy-token"' "$render_dir/managed/hub/templates/secret.yaml"

helm template policy-regression "$chart_dir" --output-dir "$render_dir/existing" \
  --set-string secrets.existingSecret=provided-policy-secret >/dev/null
test ! -e "$render_dir/existing/hub/templates/secret.yaml"
echo 'Chart-managed policy token and existing-secret ownership pass'

embeddings_image() {
  helm template image-regression "$chart_dir" \
    --set-string secrets.stringData.DATABASE_URL=postgres://synthetic/test \
    --set-string secrets.stringData.API_KEY=synthetic-api-key \
    --set embeddings.enabled=true "$@" \
    --show-only templates/embeddings-deployment.yaml | sed -n 's/^ *image: //p'
}
tested_digest='sha256:65757d88b73e0a897d63716e4069116e90789b3dd7524dab420133f175e3718f'
custom_digest='sha256:1111111111111111111111111111111111111111111111111111111111111111'
expect_image() {
  local want="$1" got
  shift
  got="$(embeddings_image "$@")"
  if [ "$got" != "\"$want\"" ]; then
    echo "embeddings image: want \"$want\", got $got (args: $*)" >&2
    exit 1
  fi
}
expect_image "ghcr.io/huggingface/text-embeddings-inference:cpu-1.10@$tested_digest"
expect_image 'registry.example/tei:cpu-1.10' --set-string embeddings.image.repository=registry.example/tei
expect_image 'ghcr.io/huggingface/text-embeddings-inference:cpu-1.11' --set-string embeddings.image.tag=cpu-1.11
expect_image "registry.example/tei:baked@$custom_digest" \
  --set-string embeddings.image.repository=registry.example/tei \
  --set-string embeddings.image.tag=baked \
  --set-string embeddings.image.digest="$custom_digest"
if embeddings_image --set-string embeddings.image.digest=latest >/dev/null 2>&1; then
  echo 'embeddings image: a malformed digest should fail the render' >&2
  exit 1
fi
echo 'Embeddings image pinning passes'

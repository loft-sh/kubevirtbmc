#!/usr/bin/env bash
# Checks a released image the way someone who pulls it would: that the release workflow of this
# repository signed it and built it, and that it starts on each platform with the version it was
# released as.
#
# usage: verify-release-image.sh <image>@<digest> <owner>/<repository> <version>
set -euo pipefail

image="${1:?image@digest}"
repository="${2:?owner/repository}"
version="${3:?version}"

cosign verify "${image}" \
  --certificate-identity-regexp="^https://github\.com/${repository}/\.github/workflows/release\.yaml@" \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com >/dev/null
gh attestation verify "oci://${image}" --repo "${repository}"

for platform in linux/amd64 linux/arm64; do
  reported="$(docker run --rm --platform="${platform}" "${image}" --version)"
  grep -Fxq "Version: ${version}" <<<"${reported}" || {
    echo "${platform} reports '${reported}', not version ${version}" >&2
    exit 1
  }
  # The local store keeps one platform per digest, so the next one needs this one gone.
  docker rmi "${image}" >/dev/null
done

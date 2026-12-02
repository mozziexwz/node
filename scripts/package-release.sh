#!/usr/bin/env bash
set -Eeuo pipefail
version=${1:?Usage: package-release.sh vX.Y.Z}
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { printf 'Expected a stable semantic version.\n' >&2; exit 1; }
root=$(git rev-parse --show-toplevel)
cd "$root"
# The archive uses HEAD while Go and the standalone installer read the working
# tree. Refuse a mixed release before creating/overwriting any output artifact.
# Ignored build outputs (.runtime, caches and dependencies) remain permitted.
unreviewed=$(git ls-files --others --exclude-standard) || exit 1
if ! git diff --quiet HEAD -- || [[ -n $unreviewed ]]; then
  printf 'Release requires committed, clean sources; no artifacts were written.\n' >&2
  exit 1
fi
release_commit=$(git rev-parse --verify "refs/tags/$version^{commit}") || {
  printf 'Release version must name an existing reviewed tag; no tag is created.\n' >&2
  exit 1
}
[[ $release_commit == "$(git rev-parse HEAD)" ]] || {
  printf 'Release tag must identify HEAD; no artifacts were written.\n' >&2
  exit 1
}
out="$root/.runtime/release"
mkdir -p "$out"
# The prebuilt images come from the image job; without both there is no
# complete release, so stop before writing anything.
for arch in amd64 arm64; do
  [[ -s "$out/msboost-image-linux-${arch}.tar.gz" ]] || {
    printf 'Missing prebuilt image msboost-image-linux-%s.tar.gz; no artifacts were written.\n' "$arch" >&2
    exit 1
  }
done
# A bundle of an earlier version left here would be published with this one.
rm -f -- "$out"/msboost-deploy-*.tar.gz "$out/SHA256SUMS" "$out/SHA256SUMS.tmp" "$out/SHA256SUMS.sig" "$out/SHA256SUMS.sig.tmp"
# Only reviewed, committed sources enter the bundle; no local .env, data or tools.
git archive --format=tar HEAD | gzip -n > "$out/msboost-deploy-${version}.tar.gz"
cp deploy/install-agent.sh "$out/install-agent.sh"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="-s -w -X github.com/mozziexwz/node/internal/buildinfo.Version=$version" -o "$out/msboost-agent-linux-${arch}" ./cmd/agent
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "$out/msboost-restore-linux-${arch}" ./cmd/restore
done
(
  cd "$out"
  # Written beside and then renamed: an interrupted run never leaves a
  # partial checksum list that looks complete.
  sha256sum "msboost-deploy-${version}.tar.gz" install-agent.sh msboost-agent-linux-amd64 msboost-agent-linux-arm64 msboost-restore-linux-amd64 msboost-restore-linux-arm64 msboost-image-linux-amd64.tar.gz msboost-image-linux-arm64.tar.gz > SHA256SUMS.tmp
  mv -f -- SHA256SUMS.tmp SHA256SUMS
)
if [[ -n ${MSBOOST_RELEASE_SIGNING_KEY:-} ]]; then
  go run ./cmd/release-sign sign --version "$version" --sums "$out/SHA256SUMS" --out "$out/SHA256SUMS.sig.tmp"
  mv -f -- "$out/SHA256SUMS.sig.tmp" "$out/SHA256SUMS.sig"
  go run ./cmd/release-sign verify --version "$version" --sums "$out/SHA256SUMS" --sig "$out/SHA256SUMS.sig"
elif [[ ${MSBOOST_REQUIRE_RELEASE_SIGNATURE:-0} == 1 ]]; then
  printf 'Missing MSBOOST_RELEASE_SIGNING_KEY for signed release publication.\n' >&2
  exit 1
fi

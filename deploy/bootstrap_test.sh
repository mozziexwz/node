#!/usr/bin/env bash
# Release-download tests with local archives and mocked HTTPS responses only.
set -Eeuo pipefail
TEST_REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
mkdir -p "$TEST_REPO/.cache"
TEST_WORK=$(mktemp -d "$TEST_REPO/.cache/bootstrap-test.XXXXXXXX")
trap '[[ -n $TEST_WORK && -d $TEST_WORK && ! -L $TEST_WORK ]] && rm -rf -- "$TEST_WORK"' EXIT
grep -Fxq 'gost_version=3.3.3' "$TEST_REPO/agent.sh"
grep -Fxq 'DEFAULT_GOST_VERSION=3.3.3' "$TEST_REPO/deploy/install-agent.sh"
grep -Fq -- '--gost-binary ${managed}/gost-v${DEFAULT_GOST_VERSION}' "$TEST_REPO/deploy/install-agent.sh"
source "$TEST_REPO/install.sh"
source "$TEST_REPO/deploy/version_test.sh"
version_check_tree "$TEST_REPO" "$INITIAL_VERSION" || { printf '%s\n' 'FAIL: release entrypoint defaults disagree' >&2; exit 1; }
# Negative consistency cases operate only on local fixture copies. The
# displayed and copied admin commands share one template; a stale URL in that
# template must fail.
version_fixture="$TEST_WORK/version-fixture"
mkdir -p "$version_fixture/deploy" "$version_fixture/cmd/server" "$version_fixture/apps/web/src" "$version_fixture/docs"
for file in install.sh agent.sh Dockerfile .env.example deploy/manage.sh deploy/compose.yml deploy/compose.build.yml cmd/server/main.go apps/web/package.json apps/web/package-lock.json apps/web/src/admin.tsx docs/release-notes.md; do
  cp -- "$TEST_REPO/$file" "$version_fixture/$file"
done
version_check_tree "$version_fixture" "$INITIAL_VERSION"
sed 's/^## v/# v/' "$TEST_REPO/docs/release-notes.md" > "$version_fixture/docs/release-notes.md"
if version_check_tree "$version_fixture" "$INITIAL_VERSION"; then printf '%s\n' 'FAIL: unpublishable release heading accepted' >&2; exit 1; fi
cp -- "$TEST_REPO/docs/release-notes.md" "$version_fixture/docs/release-notes.md"
if version_check_tree "$version_fixture" v0.0.0; then printf '%s\n' 'FAIL: mismatched release tag accepted' >&2; exit 1; fi
awk '/raw.githubusercontent.com\/mozziexwz\/node\/v2.23.1\/agent.sh/ {sub("/v2.23.1/agent.sh", "/v0.2.4/agent.sh")} {print}' "$TEST_REPO/apps/web/src/admin.tsx" > "$version_fixture/apps/web/src/admin.tsx"
if version_check_tree "$version_fixture" "$INITIAL_VERSION"; then printf '%s\n' 'FAIL: stale shared admin command accepted' >&2; exit 1; fi
cp -- "$TEST_REPO/apps/web/src/admin.tsx" "$version_fixture/apps/web/src/admin.tsx"
sed "s#/blob/$INITIAL_VERSION/docs/relay-recovery.md#/blob/v0.2.4/docs/relay-recovery.md#" "$TEST_REPO/apps/web/src/admin.tsx" > "$version_fixture/apps/web/src/admin.tsx"
if version_check_tree "$version_fixture" "$INITIAL_VERSION"; then printf '%s\n' 'FAIL: stale node-maintenance help link accepted' >&2; exit 1; fi
cp -- "$TEST_REPO/apps/web/src/admin.tsx" "$version_fixture/apps/web/src/admin.tsx"
sed '0,/"version": "[^"]*"/s//"version": "0.2.4"/' "$TEST_REPO/apps/web/package-lock.json" > "$version_fixture/apps/web/package-lock.json"
if version_check_tree "$version_fixture" "$INITIAL_VERSION"; then printf '%s\n' 'FAIL: stale web package-lock version accepted' >&2; exit 1; fi
printf '%s\n' 'PASS: cross-entrypoint version defaults, actual tag mismatch, stale admin command, help link and package-lock rejection'
export BOOTSTRAP_TEST_TRACE="$TEST_WORK/manager-args"
export BOOTSTRAP_TEST_EXIT=0
MOCK_LATEST_BODY=$'{\n  "tag_name": "v2.23.1"\n}'
mkdir -p "$TEST_WORK/fixture/deploy" "$TEST_WORK/release"
printf '%s\n' '#!/usr/bin/env bash' 'printf "%s\n" "$@" > "$BOOTSTRAP_TEST_TRACE"' 'exit "$BOOTSTRAP_TEST_EXIT"' > "$TEST_WORK/fixture/deploy/manage.sh"
printf '%s\n' '# test bootstrap placeholder' > "$TEST_WORK/fixture/install.sh"
tar -czf "$TEST_WORK/release/msboost-deploy-v2.23.1.tar.gz" -C "$TEST_WORK/fixture" deploy install.sh
# A separate synthetic older asset proves explicit historical restore-version
# selection still works; this stub does not perform a real disaster restore.
cp -- "$TEST_WORK/release/msboost-deploy-v2.23.1.tar.gz" "$TEST_WORK/release/msboost-deploy-v0.2.3.tar.gz"
(cd "$TEST_WORK/release" && sha256sum msboost-deploy-v2.23.1.tar.gz msboost-deploy-v0.2.3.tar.gz > SHA256SUMS)
cp "$TEST_WORK/release/SHA256SUMS" "$TEST_WORK/good-checksum"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
id() { [[ ${1:-} == -u ]] && printf 0; }
uname() { printf Linux; }
mktemp() { command mktemp -d "$TEST_WORK/download.XXXXXXXX"; }
curl() {
  [[ ${MOCK_FETCH_FAIL:-0} == 0 ]] || return 22
  local url='' output=''
  while [[ $# -gt 0 ]]; do
    case "$1" in https://*) url=$1; shift ;; -o) output=$2; shift 2 ;; *) shift ;; esac
  done
  if [[ $url == https://api.github.com/repos/mozziexwz/node/releases/latest ]]; then printf '%s\n' "$MOCK_LATEST_BODY"; return; fi
  [[ -n $output ]] || return 22
  case "$url" in https://github.com/mozziexwz/node/releases/download/v2.23.1/*|https://github.com/mozziexwz/node/releases/download/v0.2.3/*) ;; *) return 22 ;; esac
  cp "$TEST_WORK/release/${url##*/}" "$output"
}

(bootstrap_main install --domain panel.example.com --email 12345678@qq.com)
grep -qx 'install' "$BOOTSTRAP_TEST_TRACE" || fail 'install action not forwarded'
grep -qx 'v2.23.1' "$BOOTSTRAP_TEST_TRACE" || fail 'release version not forwarded'
grep -qx -- '--source-dir' "$BOOTSTRAP_TEST_TRACE" || fail 'verified bundle path missing'
rm -- "$BOOTSTRAP_TEST_TRACE"
(bootstrap_main disaster-restore --version v0.2.3 --archive /root/historical-v0.2.3.tar.gz)
grep -qx 'disaster-restore' "$BOOTSTRAP_TEST_TRACE" || fail 'explicit historical restore action lost'
grep -qx 'v0.2.3' "$BOOTSTRAP_TEST_TRACE" || fail 'candidate default replaced an explicit historical version'
grep -qx '/root/historical-v0.2.3.tar.gz' "$BOOTSTRAP_TEST_TRACE" || fail 'historical archive argument lost'
rm -- "$BOOTSTRAP_TEST_TRACE"
(bootstrap_main upgrade)
grep -qx 'upgrade' "$BOOTSTRAP_TEST_TRACE" || fail 'latest-release upgrade resolution failed'
rm -- "$BOOTSTRAP_TEST_TRACE"
(bootstrap_main upgrade --version v2.23.1 --build)
grep -qx -- '--build' "$BOOTSTRAP_TEST_TRACE" || fail 'explicit build flag not forwarded to verified manager'
grep -qx -- '--source-dir' "$BOOTSTRAP_TEST_TRACE" || fail 'recovery bypassed verified bundle'
rm -- "$BOOTSTRAP_TEST_TRACE"
MOCK_LATEST_BODY='{"url":"https://api.github.com/repos/mozziexwz/node/releases/1","id":1,"tag_name":"v2.23.1","target_commitish":"main","assets":[],"body":"release note with escaped \"tag_name\": \"v9.9.9\""}'
(bootstrap_main upgrade)
grep -qx 'upgrade' "$BOOTSTRAP_TEST_TRACE" || fail 'compact GitHub release response did not resolve upgrade'
grep -qx 'v2.23.1' "$BOOTSTRAP_TEST_TRACE" || fail 'compact release tag parsed incorrectly'
rm -- "$BOOTSTRAP_TEST_TRACE"
MOCK_LATEST_BODY='{"url":"https://api.github.com/repos/mozziexwz/node/releases/1","tag_name":"v2.23.1/../../bad"}'
if (bootstrap_main upgrade); then fail 'compact API response bypassed strict tag validation'; fi
[[ ! -e $BOOTSTRAP_TEST_TRACE ]] || fail 'manager executed with invalid API tag'
MOCK_LATEST_BODY='{"url":"https://api.github.com/repos/mozziexwz/node/releases/1","assets":[]}'
if (bootstrap_main upgrade); then fail 'API response without a tag was accepted'; fi
[[ ! -e $BOOTSTRAP_TEST_TRACE ]] || fail 'manager executed without an API tag'

printf '%064d  msboost-deploy-v2.23.1.tar.gz\n' 0 > "$TEST_WORK/release/SHA256SUMS"
if (bootstrap_main install --domain panel.example.com --email 12345678@qq.com); then fail 'tampered archive checksum accepted'; fi
[[ ! -e $BOOTSTRAP_TEST_TRACE ]] || fail 'manager executed after checksum mismatch'
cp "$TEST_WORK/good-checksum" "$TEST_WORK/release/SHA256SUMS"
MOCK_FETCH_FAIL=1
if (bootstrap_main install); then fail 'download failure reported success'; fi
[[ ! -e $BOOTSTRAP_TEST_TRACE ]] || fail 'manager executed after download failure'
MOCK_FETCH_FAIL=0
if (bootstrap_main install --version 'v2.23.1/../../bad'); then fail 'unsafe release version accepted'; fi
export BOOTSTRAP_TEST_EXIT=42
if (bootstrap_main install --domain panel.example.com --email 12345678@qq.com); then fail 'installer failure swallowed'; fi
printf '%s\n' 'PASS: compact/formatted release JSON, strict tags, checksum, fetch failure, forwarding and exit propagation'

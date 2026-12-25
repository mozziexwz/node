package executor

// Debian commonly mounts /run noexec. Keep executable staging on the same
// protected filesystem as the final immutable cache; never remount /run.
const relayStageScript = `
msboost_phase=install
relay_fail() { printf 'MSBOOST_ERROR_CODE=%s\nMSBOOST_ERROR_PHASE=%s\n' "$1" "$msboost_phase"; exit 1; }
relay_diagnostic() {
  if [ "$msboost_phase" = install ]; then
    printf 'MSBOOST_ERROR_CODE=install_failed\nMSBOOST_ERROR_PHASE=install\n'
  else
    msboost_diagnostic
  fi
}
trap relay_diagnostic ERR
managed=/usr/local/libexec/msboost-free
for path in /usr /usr/local /usr/local/libexec "$managed"; do
  [ ! -L "$path" ] || relay_fail ownership_failed
  if [ -e "$path" ]; then
    [ -d "$path" ] || relay_fail ownership_failed
    [ "$(stat -c %u -- "$path")" = 0 ] || relay_fail ownership_failed
    mode=$(stat -c %a -- "$path")
    (( (8#$mode & 022) == 0 )) || relay_fail ownership_failed
  fi
done
install -d -m 0755 -- "$managed"
work=$(mktemp -d "$managed/.stage.XXXXXXXX")
`

// relayGostScript selects the source of the GOST archive. The remote cache
// is reused when the configured binary digest matches; a cached file that
// fails any check stops the task (never overwritten). Each download is
// checked against the pinned archive digest inside an if, so a failing
// source never trips the ERR trap and the next source is tried.
const relayGostScript = `
gost_source=''
gost_attempts=''
gost_started=$(date +%s%3N)
gost_attempt() { gost_attempts="${gost_attempts:+$gost_attempts,}$1:$2"; }
binary="$managed/gost-$gost_sha"
if [ -n "$gost_bin_sha" ] && { [ -e "$binary" ] || [ -L "$binary" ]; }; then
  [ -f "$binary" ] && [ ! -L "$binary" ] || relay_fail ownership_failed
  [ "$(stat -c %u -- "$binary")" = 0 ] || relay_fail ownership_failed
  mode=$(stat -c %a -- "$binary")
  (( (8#$mode & 022) == 0 )) || relay_fail ownership_failed
  [ "$(od -An -tx1 -N4 "$binary" | tr -d ' \n')" = 7f454c46 ] || relay_fail ownership_failed
  case "$(uname -m)" in x86_64) cached_machine=62 ;; aarch64|arm64) cached_machine=183 ;; *) relay_fail unsupported_system ;; esac
  [ "$(od -An -tu2 -j18 -N2 "$binary" | tr -d ' \n')" = "$cached_machine" ] || relay_fail ownership_failed
  [ "$(sha256sum "$binary" | cut -d' ' -f1)" = "$gost_bin_sha" ] || relay_fail ownership_failed
  gost_source=cache
fi
gost_fetch() {
  local url=$1 connect=$2 limit=$3 slow=$4 total=$5 name=$6 rc=0
  rm -f -- "$work/gost.tar.gz" "$work/download.log"
  if curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout "$connect" --speed-limit "$limit" --speed-time "$slow" --max-time "$total" "$url" -o "$work/gost.tar.gz" 2>"$work/download.log"; then
    if printf '%s  %s\n' "$gost_sha" "$work/gost.tar.gz" | sha256sum -c - >/dev/null 2>&1; then
      gost_attempt "$name" ok
      return 0
    fi
    rm -f -- "$work/gost.tar.gz"
    gost_attempt "$name" sha
    return 1
  else
    rc=$?
  fi
  rm -f -- "$work/gost.tar.gz"
  if [ "$rc" = 22 ]; then gost_attempt "$name" http
  elif grep -q 'too slow' "$work/download.log" 2>/dev/null; then gost_attempt "$name" slow
  elif [ "$rc" = 28 ]; then gost_attempt "$name" timeout
  else gost_attempt "$name" err
  fi
  return 1
}
if [ -z "$gost_source" ] && [ "$use_staged" = 1 ]; then
  staged_archive="$managed/.push-${task_id}.tar.gz"
  [ -f "$staged_archive" ] && [ ! -L "$staged_archive" ] && [ "$(stat -c %u -- "$staged_archive")" = 0 ] || relay_fail ownership_failed
  if printf '%s  %s\n' "$gost_sha" "$staged_archive" | sha256sum -c - >/dev/null 2>&1; then
    mv -T -- "$staged_archive" "$work/gost.tar.gz"
    gost_source=push
  else
    rm -f -- "$staged_archive"
    gost_attempt push sha
  fi
fi
if [ -z "$gost_source" ] && [ "$skip_direct" != 1 ]; then
  if gost_fetch "$gost_url" 8 153600 8 40 direct; then gost_source=direct; fi
fi
if [ -z "$gost_source" ] && [ "$allow_fallback" = 1 ]; then
  # Dependencies and BBR are already in place; the executor pushes its own
  # verified archive over SSH and runs a second, idempotent pass.
  printf 'MSBOOST_GOST_ATTEMPTS=%s\nMSBOOST_GOST_MS=%s\nMSBOOST_NEED_FALLBACK=1\n' "$gost_attempts" "$(( $(date +%s%3N) - gost_started ))"
  exit 0
fi
if [ -z "$gost_source" ]; then
  mirror_total=$(printf '%s\n' "$gost_mirrors" | grep -c . || true)
  mirror_index=0
  while IFS= read -r mirror; do
    [ -n "$mirror" ] || continue
    mirror_index=$((mirror_index + 1))
    if [ "$mirror_index" -lt "$mirror_total" ]; then
      if gost_fetch "${mirror}${gost_url}" 8 102400 8 60 "m$mirror_index"; then gost_source="mirror:$mirror_index"; break; fi
    else
      if gost_fetch "${mirror}${gost_url}" 10 32768 15 150 "m$mirror_index"; then gost_source="mirror:$mirror_index"; break; fi
    fi
  done <<< "$gost_mirrors"
fi
printf 'MSBOOST_GOST_ATTEMPTS=%s\nMSBOOST_GOST_MS=%s\n' "$gost_attempts" "$(( $(date +%s%3N) - gost_started ))"
[ -n "$gost_source" ] || relay_fail download_failed
printf 'MSBOOST_GOST_SOURCE=%s\n' "$gost_source"
`

const relayBinaryScript = `
msboost_phase=integrity
printf '%s  %s\n' "$gost_sha" "$work/gost.tar.gz" | sha256sum -c - >/dev/null
msboost_phase=extract
tar -xzf "$work/gost.tar.gz" -C "$work" gost
[ -f "$work/gost" ] && [ ! -L "$work/gost" ] || relay_fail archive_failed
msboost_phase=binary
[ "$(od -An -tx1 -N4 "$work/gost" | tr -d ' \n')" = 7f454c46 ] || relay_fail binary_unusable
case "$(uname -m)" in x86_64) expected_machine=62 ;; aarch64|arm64) expected_machine=183 ;; *) relay_fail unsupported_system ;; esac
[ "$(od -An -tu2 -j18 -N2 "$work/gost" | tr -d ' \n')" = "$expected_machine" ] || relay_fail binary_unusable
binary_sha=$(sha256sum "$work/gost" | cut -d' ' -f1)
if [ -n "${gost_bin_sha:-}" ] && [ "$binary_sha" != "$gost_bin_sha" ]; then relay_fail integrity_failed; fi
binary="$managed/gost-$gost_sha"
verify_cached_binary() {
  [ -f "$binary" ] && [ ! -L "$binary" ] || relay_fail ownership_failed
  [ "$(stat -c %u -- "$binary")" = 0 ] || relay_fail ownership_failed
  mode=$(stat -c %a -- "$binary")
  (( (8#$mode & 022) == 0 )) || relay_fail ownership_failed
  [ "$(sha256sum "$binary" | cut -d' ' -f1)" = "$binary_sha" ] || relay_fail ownership_failed
}
msboost_phase=install
if [ -e "$binary" ] || [ -L "$binary" ]; then
  # Never replace a shared executable while an existing service may use it.
  verify_cached_binary
else
  install -m 0755 -- "$work/gost" "$work/gost-ready"
  # Atomic publication on the same filesystem; no -f, so an existing file,
  # symlink or concurrent publication is never overwritten.
  if ! ln -T -- "$work/gost-ready" "$binary"; then verify_cached_binary; fi
fi
msboost_phase=binary
"$binary" -V >/dev/null
msboost_phase=install
`

const relayAcquireScript = `
msboost_phase=download
` + relayGostScript + `
if [ "$gost_source" = cache ]; then
  msboost_phase=binary
  "$binary" -V >/dev/null
  msboost_phase=install
else
` + relayBinaryScript + `
fi
`

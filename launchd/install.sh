#!/usr/bin/env bash
# Install the mnemo LaunchAgent com.marcelocantos.mnemo in place of the
# Homebrew service. Renders launchd/com.marcelocantos.mnemo.plist into
# ~/Library/LaunchAgents, stops `brew services` mnemo (which also deletes its
# plist, so it does not come back at login), waits until nothing serves the
# daemon port, then loads the new agent.
#
# Why: macOS keys a privacy grant to a program's real path, and Homebrew's
# contains the version, so every upgrade raised the dialogs again. Where the
# owner's daemon-pin tool exists, the agent runs the same release from its
# fixed, signed copy. Elsewhere it runs Homebrew's binary, as before.
#
#   LAUNCHD_SKIP_LOAD=1  render only; do not touch launchd or brew services
#   MNEMO_PORT_WAIT=N    seconds to wait for the old daemon to let go (300)
set -euo pipefail

LABEL=com.marcelocantos.mnemo
PORT=19419
REPO="$(CDPATH='' cd "$(dirname "$0")/.." && pwd)"
PREFIX="${HOMEBREW_PREFIX:-/opt/homebrew}"
: "${HOME:?HOME is not set}"
AGENTS="$HOME/Library/LaunchAgents"
DEST="$AGENTS/$LABEL.plist"
DOMAIN="gui/$(id -u)"
WAIT="${MNEMO_PORT_WAIT:-300}"

die() {
  echo "install: $*" >&2
  exit 1
}

mkdir -p "$AGENTS" "$PREFIX/var/log"
tmp="$(mktemp "$AGENTS/.$LABEL.XXXXXX")"
trap 'rm -f "$tmp"' EXIT HUP INT TERM
pin="$(command -v daemon-pin || true)"
sed -e "s|@DAEMON_PIN@|${pin:-daemon-pin}|g" -e "s|@PREFIX@|$PREFIX|g" -e "s|@HOME@|$HOME|g" \
  "$REPO/launchd/$LABEL.plist" >"$tmp"
if [[ -z "$pin" ]]; then
  plutil -replace ProgramArguments -json "[\"$PREFIX/opt/mnemo/bin/mnemo\"]" "$tmp"
fi
plutil -lint "$tmp" >/dev/null
chmod 644 "$tmp"
mv "$tmp" "$DEST"
echo "rendered $DEST ($(plutil -extract ProgramArguments.0 raw "$DEST"))"

if [[ "${LAUNCHD_SKIP_LOAD:-}" = 1 ]]; then
  exit 0
fi

# Two daemons on one database is the failure to avoid. `brew services stop`
# unloads Homebrew's job and deletes its plist; a bare bootout would leave the
# plist to load again at the next login.
for brew_label in sh.brew.mnemo homebrew.mxcl.mnemo; do
  if [[ -f "$AGENTS/$brew_label.plist" ]] || launchctl print "$DOMAIN/$brew_label" >/dev/null 2>&1; then
    echo "stopping brew services mnemo ($brew_label)"
    brew services stop mnemo || true # the bootout and rm below finish the job
    launchctl bootout "$DOMAIN/$brew_label" 2>/dev/null || true
    rm -f "$AGENTS/$brew_label.plist"
  fi
done
launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true

# The old daemon drains for up to ~25 s, longer under load.
n=0
while lsof -nP -iTCP:"$PORT" -sTCP:LISTEN -t >/dev/null 2>&1; do
  n=$((n + 1))
  if [[ "$n" -ge "$WAIT" ]]; then
    lsof -nP -iTCP:"$PORT" -sTCP:LISTEN >&2 || true
    die "something still listens on :$PORT after ${WAIT}s; not starting a second daemon"
  fi
  sleep 1
done

# bootstrap can briefly fail while the old instance is still being torn down.
n=0
until launchctl bootstrap "$DOMAIN" "$DEST" 2>/dev/null; do
  n=$((n + 1))
  if [[ "$n" -ge 10 ]]; then
    launchctl bootstrap "$DOMAIN" "$DEST" # last try: let its error through
    break
  fi
  sleep 1
done
launchctl print "$DOMAIN/$LABEL" | grep -E '^	(state|pid|program) = ' || true

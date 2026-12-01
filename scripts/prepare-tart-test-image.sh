#!/usr/bin/env bash
# Prepare a local Tart VM for the Tart integration tests. See "Tart tests" in
# docs/development.md.
#
# The VM is a clone of a macOS image with a stand-in for the Actions runner: a
# run.sh that prints the runner's ready line and keeps a process named
# Runner.Listener alive. That is all runscaler checks before it hands a VM
# over, so the tests need no GitHub registration.
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  printf 'usage: %s <source-image> [name]\n' "$0" >&2
  printf '  source-image  a macOS Tart image with the guest agent, e.g. a Cirrus Labs base image\n' >&2
  printf '  name          the local VM to create (default: runscaler-test-base)\n' >&2
  exit 64
fi
source_image=$1
name=${2:-runscaler-test-base}

tart clone "$source_image" "$name"
tart run "$name" --no-graphics >/dev/null 2>&1 &
run_pid=$!

running() { kill -0 "$run_pid" 2>/dev/null; }
give_up() {
  printf '%s\n' "$1" >&2
  if running; then
    tart stop "$name" >/dev/null 2>&1 || true
  fi
  exit 1
}

printf 'Waiting for the guest agent of %s...\n' "$name"
ready=0
for _ in $(seq 1 90); do
  running || give_up "The VM stopped before its guest agent answered."
  if tart exec "$name" true >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 2
done
(( ready )) || give_up "The guest agent did not answer within three minutes."

install_runner='
set -e
dir="$HOME/runscaler-test-runner"
mkdir -p "$dir"
printf "%s\n" "#!/bin/sh" "while :; do sleep 60; done" > "$dir/Runner.Listener"
printf "%s\n" "#!/bin/sh" "echo \"Listening for Jobs\"" "exec \"$dir/Runner.Listener\"" > "$dir/run.sh"
chmod +x "$dir/Runner.Listener" "$dir/run.sh"
sync
printf "%s" "$dir"
'
runner_dir=$(tart exec "$name" sh -c "$install_runner") || give_up "Could not install the stand-in runner."

# Shut down from inside the guest. A VM ended with `tart stop` right after a
# write can lose that write.
tart exec "$name" sudo -n /sbin/shutdown -h now >/dev/null 2>&1 || true
for _ in $(seq 1 60); do
  running || break
  sleep 2
done
running && give_up "The guest did not shut down; it was stopped instead, so check that $runner_dir exists before using it."

printf '\nPrepared %s. Run the tests with:\n' "$name"
printf '  export RUNSCALER_TEST_TART_IMAGE=%s\n' "$name"
printf '  export RUNSCALER_TEST_TART_RUNNER_DIR=%s\n' "$runner_dir"

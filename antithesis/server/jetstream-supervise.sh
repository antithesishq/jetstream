#!/bin/bash
# Supervised jetstream entrypoint for the Antithesis harness. The
# anytime_kill_jetstream test command signals the jetstream process
# (DIY node fault); this loop restarts it so the container survives and
# the process re-enters crash recovery against its persisted /data.
# A compose-level restart policy would instead nullify the fault.
set -u

PID=""
term() {
  if [ -n "$PID" ]; then
    kill -TERM "$PID" 2>/dev/null
    wait "$PID" 2>/dev/null
  fi
  exit 0
}
trap term TERM INT

while true; do
  /usr/local/bin/jetstream serve &
  PID=$!
  wait "$PID"
  status=$?
  echo "jetstream-supervise: process exited status=${status}; restarting in 1s"
  sleep 1
done

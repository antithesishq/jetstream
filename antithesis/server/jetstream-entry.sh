#!/bin/sh
# Dictionary-selection entrypoint (stage 2, Q19). Picks which jetstream
# binary serves from the dict-b marker, completes a pending A->B->A
# double flip, then execs the chosen binary so the server process
# REPLACES this shell: container exit codes keep propagating for the
# `restart: always` contract (0/137 are expected kill exits; anything
# else is flagged natively by Antithesis).
H=/var/antithesis-harness

# Double-flip relay. anytime_flip_dictionary cannot outlive its own
# SIGKILL (jetstream is the container main process, so the kill takes
# the command process down too) — the second phase of an A->B->A flip
# therefore runs HERE, in the restarted container. The intent file is
# consumed before acting so a crash loop cannot replay it. The
# background subshell survives the exec below as a sibling process;
# after the delay it toggles the marker back and SIGKILLs the server
# ($$ is the pid of this shell, which the exec turns into jetstream),
# honoring the same quiet-window suppression as the kill command (C5).
if [ -f "$H/flip-back" ]; then
  DELAY=$(cat "$H/flip-back" 2>/dev/null || echo 3)
  rm -f "$H/flip-back"
  echo "jetstream-entry: double-flip armed; flipping back in ${DELAY}s"
  (
    sleep "$DELAY"
    QUIET=$(cat "$H/quiet-until" 2>/dev/null || echo 0)
    NOW=$(date +%s)
    if [ "$QUIET" -gt "$NOW" ] 2>/dev/null; then
      echo "jetstream-entry: flip-back suppressed by quiet window (until $QUIET)"
      exit 0
    fi
    if [ -e "$H/dict-b" ]; then rm -f "$H/dict-b"; else : > "$H/dict-b"; fi
    echo "jetstream-entry: double-flip second phase: marker toggled; killing jetstream"
    # Ledger before signal, matching the workload commands: every
    # restart must trace back to a ledger line.
    echo '{"unix_ts":'$(date +%s)',"signal":"SIGKILL","pids":['$$'],"flip":"relay"}' >> "$H/kill-ledger.jsonl"
    kill -9 "$$" 2>/dev/null
  ) &
fi

if [ -e "$H/dict-b" ]; then
  echo "jetstream-entry: serving dictionary B (marker present): exec jetstream-dictb"
  exec /usr/local/bin/jetstream-dictb serve
fi
echo "jetstream-entry: serving dictionary A (no marker): exec jetstream"
exec /usr/local/bin/jetstream serve

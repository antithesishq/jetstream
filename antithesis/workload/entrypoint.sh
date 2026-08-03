#!/usr/bin/env bash
set -euo pipefail

# Workload container entrypoint. Waits for the SUT to become ready, then
# emits setup_complete so Antithesis starts fault injection and test
# commands. Test templates live under /opt/antithesis/test/v1 and are
# added by the antithesis-workload skill; until then this container idles.

echo "workload: waiting for jetstream /readyz"
until curl -fsS http://jetstream-server:6060/readyz >/dev/null 2>&1; do
  sleep 2
done
echo "workload: jetstream is ready"

/usr/local/bin/setup-complete.sh

echo "workload: idle; test commands live in /opt/antithesis/test/v1"
exec sleep infinity

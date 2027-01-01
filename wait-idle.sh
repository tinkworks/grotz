#!/bin/bash
# Waits until nobody builds on an app, so that a deploy can stop its machine without cutting a build off:
# the machine stops by itself after IDLE_MINUTES (fly.toml) without a call. Needs `jq` and `fly`, signed in
# (FLY names another command for it). Prints no app or machine name: a public log shows what it prints.
# `grotz` waits by the same rules (crates/grotz/src/idle.rs). This is a script so that a deploy of the
# main app alone needs no tool: deploy.yml builds `grotz` only if there are executors.
#
#   wait-idle.sh APP [MINUTES]   wait at most MINUTES (60); exits 1 if it was never idle
set -euo pipefail

app=${1:?usage: wait-idle.sh APP [MINUTES]}
minutes=${2:-60}
fly=${FLY:-fly}

# The states in which a machine runs nothing and begins nothing by itself
# (https://fly.io/docs/machines/machine-states). A machine that failed is one: to wait for it would hold up
# the deploy that repairs it. `created` is not: Fly shows it for a moment in an update.
at_rest='["stopped", "suspended", "archived", "failed", "launch_failed", "destroyed", "replaced", "migrated"]'

# Two looks a minute.
for ((look = 0; look <= minutes * 2; look++)); do
  ((look == 0)) || sleep 30
  # A list that can't be read says nothing about builds: look again. An app with no machine yet is idle.
  if busy=$("$fly" machine list --app "$app" --json 2> /dev/null \
    | jq -e --argjson rest "$at_rest" 'if type == "array" then [.[] | select(.state | IN($rest[]) | not)] | length else error end' \
      2> /dev/null) && [[ -n $busy ]]; then
    if ((busy == 0)); then
      echo "wait-idle: no machine is running"
      exit 0
    fi
    ((look % 10 != 0)) || echo "wait-idle: a machine is running; waiting until it sleeps"
  else
    ((look % 10 != 0)) || echo "wait-idle: the machines can't be listed; trying again"
  fi
done
echo "wait-idle: not idle within $minutes minutes, so nothing was done to that app" >&2
exit 1

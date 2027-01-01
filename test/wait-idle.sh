#!/bin/bash
# wait-idle.sh with a fake `fly` and `sleep`: nothing leaves this machine. Needs jq.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"

# Each call prints the next line of $work/answers, and the last one from then on. "error" fails.
cat > "$work/bin/fly" <<'FAKE'
#!/bin/bash
answer=$(head -1 "$FAKE_ANSWERS")
if [[ $(wc -l < "$FAKE_ANSWERS") -gt 1 ]]; then sed -i.bak 1d "$FAKE_ANSWERS"; fi
echo x >> "$FAKE_ANSWERS.calls"
if [[ $answer == error ]]; then exit 1; fi
echo "$answer"
FAKE
printf '#!/bin/bash\n:\n' > "$work/bin/sleep"
chmod +x "$work/bin/"*
export PATH="$work/bin:$PATH" FAKE_ANSWERS="$work/answers"

# run WANT_STATUS WANT_CALLS ANSWER...
run() {
  local want=$1 calls=$2 status=0
  shift 2
  printf '%s\n' "$@" > "$work/answers"
  : > "$work/answers.calls"
  out=$("$here/wait-idle.sh" grotz-secret 2 2>&1) || status=$?
  local made
  made=$(($(wc -l < "$work/answers.calls")))
  if [[ $status != "$want" || $made != "$calls" || $out == *grotz-secret* ]]; then
    echo "test/wait-idle.sh: $*: exit $status (want $want), $made looks (want $calls): $out" >&2
    exit 1
  fi
}

stopped='[{"state":"stopped"}]'
started='[{"state":"started"}]'
run 0 1 "$stopped"
run 0 1 '[]'
# A machine that failed runs no build, and a deploy is what repairs it.
for state in suspended archived failed launch_failed destroyed replaced migrated; do run 0 1 "[{\"state\":\"$state\"}]"; done
for state in created starting stopping replacing unheard-of; do run 0 2 "[{\"state\":\"$state\"}]" "$stopped"; done
run 0 3 "$started" '[{"state":"stopping"}]' "$stopped"
run 0 2 '[{"state":"stopped"},{"state":"started"}]' "$stopped"
# A failed or unreadable list is not idleness.
run 0 3 error 'not json' "$stopped"
run 0 4 '{}' null '' "$stopped"
# Busy to the end: the first look and two a minute.
run 1 5 "$started"
# The executors are deployed after the main app, so it can't say that nothing was deployed.
[[ $out == *'not idle within 2 minutes, so nothing was done to that app'* ]] || { echo "test/wait-idle.sh: $out" >&2; exit 1; }
run 1 5 error
echo "test/wait-idle.sh: ok"

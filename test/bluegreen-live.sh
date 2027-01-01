#!/bin/bash
# What only a real Fly can say about a deploy with two machines (#95). The rules in docs/verification/BlueGreen.tla take
# these answers for granted, and nothing that moves traffic may be written or used before each of them is known. Run by a
# person, never in CI: it makes an app of its own with two small machines and a volume-less server, and destroys it.
#
#   test/bluegreen-live.sh ORG
#
# Needs fly (signed in, may make apps in ORG), curl, jq, openssl and timeout (coreutils). Takes about 10 minutes and costs under $0.05: two
# shared-cpu-1x machines with 1 GB for that long (about $0.006 an hour each) and a shared IPv4 address. If it is cut off so
# that it can't clean up, `fly apps list` shows an app grotz-bluegreen-...: destroy it.
#
# It asks:
#   1. Does a machine that is closed (cordoned) finish a call that is open, and do new calls on the same connection go
#      to the other machine?
#   2. Does a closed machine whose process ended with 0 stay stopped while calls arrive?
#   3. Does a machine made closed stay closed over a stop and a start?
#   4. Does setting a secret open a closed machine, or start a stopped one?
#   5. Does the Machines API's exec run as root and give back what the command printed?
#   6. Does a lease keep out a change without its nonce, also one by `fly`, and end by itself?
#   7. Does <id>.vm.<app>.internal name one machine?
set -euo pipefail

org=${1:?usage: test/bluegreen-live.sh ORG}
app=grotz-bluegreen-$(openssl rand -hex 4)
api=https://api.machines.dev/v1/apps/$app/machines
tmp=$(mktemp -d)
failed=0
stream=
# One that hangs would leave the machines running.
command -v timeout > /dev/null || { echo "no timeout: install coreutils" >&2; exit 1; }
# shellcheck disable=SC2033 # timeout runs the program fly, as it should
fly() { timeout --kill-after=10 120 fly "$@"; }
cleanup() {
  if [[ -n $stream ]]; then kill "$stream" 2> /dev/null || true; fi
  fly apps destroy "$app" --yes > /dev/null 2>&1 || echo "could not destroy $app: do it by hand" >&2
  rm -rf "$tmp"
}
trap cleanup EXIT

say() { printf '%-4s %s\n' "$1" "$2"; }
# check QUESTION WANTED GOT
check() {
  if [[ $2 == "$3" ]]; then say ok "$1: $3"; else say NO "$1: $3, and the rules need: $2" && failed=1; fi
}

token=${FLY_API_TOKEN:-$(fly auth token --quiet)}
case $token in
  "FlyV1 "*) authorization=$token ;;
  fm1r_* | fm1a_* | fm2_*) authorization="FlyV1 $token" ;;
  *) authorization="Bearer $token" ;;
esac
# call METHOD PATH [BODY] [NONCE]: the answer goes to $tmp/answer and its status to stdout. The token goes through a file
# descriptor, never an argument.
call() {
  local args=(--silent --show-error --max-time 90 --request "$1" --output "$tmp/answer" --write-out '%{http_code}')
  if [[ -n ${3:-} ]]; then args+=(--header "Content-Type: application/json" --data "$3"); fi
  if [[ -n ${4:-} ]]; then args+=(--header "fly-machine-lease-nonce: $4"); fi
  curl "${args[@]}" --config <(printf 'header = "Authorization: %s"\n' "$authorization") "$api$2"
}
must() {
  local status
  status=$(call "$@")
  [[ $status == 2* ]] || { echo "$1 $2 answered $status: $(head -c 300 "$tmp/answer")" >&2; exit 1; }
}
show() { must GET "/$1" && jq -r "$2" "$tmp/answer"; }
state() { show "$1" .state; }
is_closed() { show "$1" '.cordoned // false'; }
wait_state() {
  for _ in {1..60}; do
    if [[ $(state "$1") == "$2" ]]; then return; fi
    sleep 2
  done
  echo "$1 is not $2 after 2 minutes" >&2
  exit 1
}

# HTTP/2 without TLS from Fly's proxy, as grotz has it. /slow says a line each second for a minute; /stop ends with 0.
cat > "$tmp/main.go" <<'GO'
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, os.Getenv("FLY_MACHINE_ID"))
		switch r.URL.Path {
		case "/slow":
			for range 60 {
				fmt.Fprintln(w, "tick")
				_ = http.NewResponseController(w).Flush()
				time.Sleep(time.Second)
			}
			fmt.Fprintln(w, "end")
		case "/stop":
			go func() { time.Sleep(time.Second); os.Exit(0) }()
		}
	})
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	fmt.Println((&http.Server{Addr: ":8080", Protocols: protocols}).ListenAndServe())
	os.Exit(1)
}
GO

echo "making $app"
fly apps create "$app" --org "$org" > /dev/null
fly ips allocate-v4 --shared --app "$app" > /dev/null
make() { # CLOSED
  local body
  body=$(jq -n --arg code "$(base64 < "$tmp/main.go" | tr -d '\n')" --argjson closed "$1" '{
    region: "iad", skip_service_registration: $closed,
    config: {
      image: "golang:1.27.5-alpine3.25",
      metadata: {fly_platform_version: "v2", fly_process_group: "app"},
      env: {FLY_PROCESS_GROUP: "app"},
      init: {cmd: ["sh", "-c", "go build -o /tmp/server /main.go && exec /tmp/server"]},
      files: [{guest_path: "/main.go", raw_value: $code}],
      guest: {cpu_kind: "shared", cpus: 1, memory_mb: 1024},
      restart: {policy: "on-failure", max_retries: 3},
      services: [{protocol: "tcp", internal_port: 8080, autostop: "off", autostart: true, min_machines_running: 0,
        ports: [{port: 443, handlers: ["http", "tls"], http_options: {h2_backend: true}}]}]}}')
  must POST "" "$body"
  jq -r .id "$tmp/answer"
}
blue=$(make false)
wait_state "$blue" started
url=https://$app.fly.dev
for _ in {1..60}; do
  if curl --silent --fail --max-time 20 "$url/" > "$tmp/first"; then break; fi
  sleep 3
done
check "calls reach the first machine" "$blue" "$(head -1 "$tmp/first" || true)"

green=$(make true)
wait_state "$green" started
sleep 60 # its server builds
check "a machine made closed is closed" true "$(is_closed "$green")"
others=0
for _ in {1..20}; do if [[ $(curl --silent --max-time 20 "$url/") != "$blue" ]]; then others=$((others + 1)); fi; done
check "calls that a closed machine got" 0 "$others"

# 5 and 7
must POST "/$blue/exec" "$(jq -n --arg cmd 'id -u' '{cmd: $cmd, timeout: 20}')"
check "exec runs as" 0 "$(jq -r '.stdout // ""' "$tmp/answer" | tr -d '[:space:]')"
must POST "/$blue/exec" "$(jq -n --arg cmd "wget -q -O - http://$green.vm.$app.internal:8080/" '{cmd: $cmd, timeout: 30}')"
echo "     (the answer of exec has: $(jq -c 'keys' "$tmp/answer"))"
check "<id>.vm.<app>.internal is" "$green" "$(jq -r '.stdout // ""' "$tmp/answer" | tr -d '[:space:]')"

# 6
must POST "/$blue/lease?ttl=30"
nonce=$(jq -r .data.nonce "$tmp/answer")
check "a second lease" 409 "$(call POST "/$blue/lease?ttl=30")"
without=$(call POST "/$blue/metadata/test" '{"value":"1"}')
say "-" "metadata without the lease's nonce: HTTP $without (a 2xx says that metadata isn't guarded)"
check "closing without the nonce is refused" yes "$([[ $(call POST "/$blue/cordon") == 2* ]] && echo no || echo yes)"
check "metadata with the nonce" 200 "$(call POST "/$blue/metadata/test" '{"value":"1"}' "$nonce")"
if fly machine stop "$blue" --app "$app" > /dev/null 2>&1; then by_fly=no; else by_fly=yes; fi
check "fly is kept out by the lease" yes "$by_fly"
sleep 35
check "a lease ends by itself" 200 "$(call POST "/$blue/lease?ttl=5" | sed 's/201/200/')"
sleep 8
must POST "/$blue/uncordon"
wait_state "$blue" started

# 1: two calls on one connection, the second while the first is open and the machine closed.
curl --http2 --silent --max-time 120 "$url/slow" > "$tmp/stream" &
stream=$!
sleep 5
must POST "/$green/uncordon"
must POST "/$blue/cordon"
sleep 5
others=0
for _ in {1..20}; do if [[ $(curl --silent --max-time 20 "$url/") != "$green" ]]; then others=$((others + 1)); fi; done
check "new calls that went to the closed machine" 0 "$others"
wait "$stream" || true
stream=
if [[ $(head -1 "$tmp/stream") == "$blue" ]]; then
  check "the closed machine ended its open call with" end "$(tail -1 "$tmp/stream")"
else
  say "-" "the open call went to the other machine; run this again"
  failed=1
fi
# The same, for calls that share the client's connection.
{
  echo "url = \"$url/\""
  echo "url = \"$url/\""
  echo 'rate = "6/m"'
} > "$tmp/two"
curl --http2 --silent --max-time 60 --config "$tmp/two" > "$tmp/one-connection" &
stream=$!
sleep 4
must POST "/$blue/uncordon"
must POST "/$green/cordon"
wait "$stream" || true
stream=
check "two calls on one connection, with a change between, went to" "$green $blue" "$(paste -s -d ' ' "$tmp/one-connection")"

# 2: green is closed now. Its process ends with 0.
must POST "/$green/exec" '{"cmd":"wget -q -O - http://localhost:8080/stop","timeout":20}'
wait_state "$green" stopped
for _ in {1..40}; do curl --silent --max-time 20 "$url/" > /dev/null || true; done
sleep 60
check "a closed machine that stopped, after 40 calls and a minute" stopped "$(state "$green")"

# 4
printf 'SOMETHING=1\n' | fly secrets import --app "$app" > "$tmp/secrets" 2>&1 || cat "$tmp/secrets"
sleep 20
check "after a secret is set, closed is" true "$(is_closed "$green")"
check "after a secret is set, the stopped machine is" stopped "$(state "$green")"
check "after a secret is set, the open machine is closed" false "$(is_closed "$blue")"

# 3
must POST "/$green/start"
wait_state "$green" started
check "after a start, closed is" true "$(is_closed "$green")"

if ((failed)); then
  echo "Some answers aren't what the rules take for granted: #95 needs another way there." >&2
  exit 1
fi
echo "all as the rules need it"

#!/bin/bash
# The history's schema and the queries in README.md, on a throwaway Postgres: the table of the
# version before is changed as `proxy history` does it, and holds rows of two tenants. Needs docker.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
name=${1:-grotz-history-pg}
work=$(mktemp -d)
docker run --detach --name "$name" --publish 127.0.0.1::5432 --env POSTGRES_HOST_AUTH_METHOD=trust \
  postgres:17-alpine > /dev/null
trap 'docker rm --force --volumes "$name" > /dev/null; rm -rf "$work"' EXIT
# Over TCP: the server that sets the database up listens on the socket only.
for _ in {1..150}; do
  docker exec "$name" pg_isready --quiet --host 127.0.0.1 && break
  sleep 0.2
done
psql() { docker exec -i --env PGOPTIONS=--client-min-messages=warning "$name" psql -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -U postgres "$@"; }
fail() { echo "history-queries: $*" >&2; exit 1; }

# constant NAME: the SQL of a constant in proxy/history.go.
constant() {
  awk -v start="^const $1 = \`" \
    '$0 ~ start { on = 1; sub(/^[^`]*`/, "") } on { if (sub(/`.*/, "")) { print; exit } print }' proxy/history.go
}
# insert STATEMENT ROWS: runs it as the proxy does, with the rows as its parameter.
insert() { psql <<< "prepare put(json) as $1; execute put('$2');"; }

# The table and the insert of the version before.
psql <<'SQL'
create table calls (at timestamptz not null, method text not null, status int, millis int not null,
  bytes_in bigint not null, bytes_out bigint not null, tool text, tool_version text, action_id text,
  invocation text, correlated text, mnemonic text, target text, configuration text, client text,
  queue_ms bigint);
SQL
columns='at, method, status, millis, bytes_in, bytes_out, tool, tool_version, action_id, invocation,
  correlated, mnemonic, target, configuration, client, queue_ms'
old_insert="insert into calls ($columns) select $columns from json_populate_recordset(null::calls, \$1::json)"

# What createTable runs, twice, as after two starts.
names=$(sed -n 's/.*append(\[\]string{\(.*\)}, schemaIndexes\.\.\.).*/\1/p' proxy/history.go | tr -d ,)
[[ -n $names ]] || fail "createTable's statements aren't where this looks for them"
for _ in 1 2; do
  for statement in $names; do psql <<< "$(constant "$statement");"; done
  # shellcheck disable=SC2016 # the backquotes are Go's, not the shell's
  sed -n '/^var schemaIndexes/,/^}/s/^[[:space:]]*`\(.*\)`,$/\1;/p' proxy/history.go | psql
done

# Rows around noon two days ago, so that they are in one month, and one 40 days old. The made-up
# tenants are acme/a and acme/b; abc123abc123 stands for an executor.
noon=$(psql -At -c "select to_char(date_trunc('day', now() at time zone 'UTC') - interval '2 days'
  + interval '12 hours', 'YYYY-MM-DD')")
old=$(psql -At -c "select to_char(now() at time zone 'UTC' - interval '40 days', 'YYYY-MM-DD')")
# row TIME METHOD MILLIS BYTES_IN BYTES_OUT MORE
row() {
  echo "{\"at\":\"$1Z\",\"method\":\"$2\",\"status\":0,\"millis\":$3,\"bytes_in\":$4,\"bytes_out\":$5$6}"
}
get=/build.bazel.remote.execution.v2.ActionCache/GetActionResult
execute=/build.bazel.remote.execution.v2.Execution/Execute
write=/google.bytestream.ByteStream/Write
# The version before still writes after the change, without the new columns.
insert "$old_insert" "[$(row "${old}T12:00:00" $get 0 1 2 ''),
  $(row "${noon}T12:00:00" $write 0 100 0 ',"client":"o/old/ci"')]"
a=',"tenant":"acme/a","client":"acme/a/ci"'
b=',"tenant":"acme/b","client":"acme/b/ci"'
insert "$(constant insert)" "[
  $(row "${noon}T12:00:10" $write 0 600 0 "$a"),
  $(row "${noon}T12:00:20" $get 0 10 20 "$a"),
  $(row "${noon}T12:00:30" $execute 120000 5 7 "$a,\"worker\":\"abc123abc123\",\"exec_ms\":90000"),
  $(row "${noon}T12:01:00" $execute 60000 5 7 "$b,\"worker\":\"abc123abc123\",\"exec_ms\":30000"),
  $(row "${noon}T12:01:30" $execute 1000 5 7 "$b,\"worker\":\"main\",\"exec_ms\":500"),
  $(row "${noon}T12:30:00" $write 0 300 0 "$b")]"

# Every query of the History section runs; those marked for this test also go to a file each.
awk -v dir="$work" '
  /^## / { history = $0 == "## History" }
  /^<!-- test: / { mark = $3 }
  history && /^```sql$/ { n++; file = dir "/" (mark == "" ? "other" n : mark) ".sql"; mark = ""; next }
  /^```$/ { file = "" }
  file != "" { print > file }' README.md
for query in usage written cost; do [[ -s $work/$query.sql ]] || fail "README.md has no query '$query'"; done
for file in "$work"/*.sql; do psql < "$file" > /dev/null || fail "$(basename "$file") failed"; done

# expect QUERY WANT: the whole answer, columns split by |.
expect() {
  local got
  got=$(psql -At < "$work/$1.sql")
  [[ $got == "$2" ]] || fail "$1: got
$got
want
$2"
}
# The 40 days old row is outside the 30 days, and last_use is cut off to the time.
sed -i.bak 's/max(at) as last_use/to_char(max(at) at time zone '\''UTC'\'', '\''HH24:MI:SS'\'') as last_use/' "$work/usage.sql"
rm "$work/usage.sql.bak"
expect usage "acme/a|acme/a/ci|3|615|27|1|1|12:00:30
acme/b|acme/b/ci|3|310|14|0|2|12:30:00
legacy|o/old/ci|1|100|0|0|0|12:00:00"
expect written "$noon|acme/a|600|60.0
$noon|acme/b|300|30.0
$noon|legacy|100|10.0"

# The main machine is awake 12:00-12:12 (the last call ends at 12:02:30) and 12:30-12:40: 22
# minutes. Claimed: 12:00 by legacy and acme/a, 12:01 and 12:02 by acme/a and acme/b, 12:30 by
# acme/b: legacy 0.5, acme/a 1.5, acme/b 2 of 4, so 2.75, 8.25 and 11 of the 22. The executor ran
# 12:01:00-12:02:30 in all, so it is awake 12:01-12:07: 6 minutes, three quarters of its time for
# acme/a. The month before holds the 10 minutes of the old row. A volume month is 200 x 0.15 = 30
# dollars.
month=${noon%-*}
expect cost "${old%-*}|legacy|10.0|0.0|0.12|30.00|30.12
$month|acme/a|8.3|4.5|0.16|13.66|13.82
$month|acme/b|11.0|1.5|0.15|13.39|13.55
$month|legacy|2.8|0.0|0.03|2.95|2.98"

echo "history-queries: ok"

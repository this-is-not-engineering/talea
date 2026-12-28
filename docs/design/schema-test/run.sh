#!/bin/bash
# Runs the tests of ../schema.sql on SQLite and on a PostgreSQL that this script starts and deletes again.
# Needs Go and the server programs of PostgreSQL. Arguments go to go test.
# All tests take about 70 seconds. In two parts at the same time: ./run.sh -run TestDelete & ./run.sh -skip TestDelete; wait
set -euo pipefail
cd "$(dirname "$0")"
bin=$(dirname "$(command -v initdb || ls /usr/lib/postgresql/*/bin/initdb | tail -1)")
dir=$(mktemp -d)
as=()
if [ "$(id -u)" = 0 ]; then # PostgreSQL refuses to run as root
  as=(runuser -u postgres --)
  chown postgres "$dir"
fi
pg() { (cd "$dir" && ${as[@]+"${as[@]}"} "$@"); }
trap 'pg "$bin/pg_ctl" -D "$dir/data" -m immediate stop >/dev/null 2>&1 || true; rm -rf "$dir"' EXIT
pg "$bin/initdb" -D "$dir/data" -U postgres -A trust -E UTF8 --locale=C >/dev/null
pg "$bin/pg_ctl" -D "$dir/data" -l "$dir/log" -w -o "-k $dir -c listen_addresses=''" start >/dev/null || { cat "$dir/log"; exit 1; }
pg "$bin/createdb" -h "$dir" -U postgres schematest
chmod 755 "$dir"
PG="host=$dir user=postgres dbname=schematest sslmode=disable" go test -count=1 "$@" .

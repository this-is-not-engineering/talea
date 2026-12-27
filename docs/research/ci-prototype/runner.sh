#!/bin/bash
set -o pipefail; A="Authorization: Bearer $TAL_TOKEN"
while :; do
  id=$(curl -sf -X POST -H "$A" "$TAL_URL/v1/claim/test?minutes=16") || { sleep 5; continue; }
  [ -n "$id" ] || continue
  if curl -sfN -H "$A" "$TAL_URL/v1/tree/$id" | $D 'tar x && timeout -s KILL 900 sh ./ci.sh' >log.txt 2>&1; then s=pass; else s=fail; fi
  tail -c 20000 log.txt | jq -Rs --arg c "$id" --arg s $s '{changeset:$c,name:"test",state:$s,output:.}' |
    curl -sf -H "$A" -d @- "$TAL_URL/v1/check_set"
done

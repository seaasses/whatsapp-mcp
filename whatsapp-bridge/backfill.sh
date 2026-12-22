#!/usr/bin/env bash
# Fills a gap in one chat by repeated on-demand history requests.
# usage: backfill.sh <chat_jid> <gap_start "YYYY-MM-DD hh:mm:ss"> <stop_before "YYYY-MM-DD">
set -u
CHAT=$1; GAP=$2; STOP=$3
DIR=$(cd "$(dirname "$0")" && pwd); LOG=$DIR/bridge.log
oldest() { python3 - "$DIR/store/messages.db" "$CHAT" "$GAP" <<'EOF'
import sqlite3, sys, time
for _ in range(60):
    try:
        c = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True, timeout=30)
        print(c.execute("select min(timestamp) from messages where chat_jid=? and timestamp>?", (sys.argv[2], sys.argv[3])).fetchone()[0] or "")
        break
    except sqlite3.OperationalError:
        time.sleep(5)
else:
    sys.exit(1)
EOF
}
prev=""
for round in $(seq 1 20); do
  cur=$(oldest) || { echo "store unreadable, stopping"; break; }
  echo "round $round: oldest after gap = $cur"
  [[ "$cur" < "$STOP" ]] && { echo "reached $STOP"; break; }
  [[ "$cur" == "$prev" ]] && { echo "no progress, stopping"; break; }
  prev=$cur
  n=$(wc -l < "$LOG")
  curl -s "localhost:8080/api/backfill?chat=$CHAT&count=50&after=$(python3 -c 'import sys,urllib.parse;print(urllib.parse.quote(sys.argv[1]))' "$GAP")"; echo
  for i in $(seq 1 120); do tail -n +"$n" "$LOG" | grep -aq "History sync complete" && break; sleep 2; done
  tail -n +"$n" "$LOG" | grep -a "History sync complete" | tail -n 1
done
echo "done: oldest after gap = $(oldest)"

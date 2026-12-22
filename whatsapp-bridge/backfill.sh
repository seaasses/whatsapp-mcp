#!/usr/bin/env bash
# backfill.sh CHAT_JID "YYYY-MM-DD hh:mm:ss" STOP_DATE [ACCOUNT]
set -euo pipefail
python3 - "$@" <<'PY'
import datetime
import json
import sys
import time
from urllib.parse import urlencode
from urllib.request import urlopen
from urllib.error import HTTPError

if len(sys.argv) not in (4, 5):
    sys.exit("Expected CHAT_JID AFTER STOP_DATE [ACCOUNT]")
chat, after, stop = sys.argv[1:4]
account = sys.argv[4] if len(sys.argv) == 5 else ""
target = datetime.datetime.fromisoformat(stop).astimezone()

def request(**params):
    query = urlencode(dict(chat=chat, account=account, **params))
    try:
        with urlopen("http://127.0.0.1:8080/api/backfill?" + query, timeout=45) as res:
            return json.load(res)
    except HTTPError as exc:
        sys.exit(exc.read().decode())

for _ in range(20):
    batch = request(after=after, count=50)
    if datetime.datetime.fromisoformat(batch["anchor_time"]) <= target:
        break
    while batch["state"] == "waiting":
        time.sleep(2)
        batch = request(request_id=batch["request_id"])
    print(batch["state"], batch["older_messages"], batch["oldest"], flush=True)
    if batch["state"] != "progress":
        sys.exit("No earlier messages confirmed")
    if datetime.datetime.fromisoformat(batch["oldest"].replace("Z", "+00:00")) <= target:
        break
else:
    sys.exit("Reached 20 batches before target")
PY

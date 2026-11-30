#!/bin/sh
set -e
# Headless Chromium (CDP on loopback); the service drives it and never exposes it.
/headless-shell/headless-shell \
  --no-sandbox --disable-gpu --disable-dev-shm-usage \
  --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 --remote-allow-origins='*' &
CHROME_PID=$!
# Wait for CDP to answer.
i=0
until wget -qO- http://127.0.0.1:9222/json/version >/dev/null 2>&1; do
  i=$((i+1)); [ "$i" -gt 60 ] && echo "CDP did not come up" && exit 1
  sleep 0.5
done
# If Chromium dies, take the container down so the orchestrator restarts both.
( while kill -0 "$CHROME_PID" 2>/dev/null; do sleep 2; done; echo "chromium exited"; kill 1 ) &
exec /usr/local/bin/inherit-captcha

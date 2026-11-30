#!/bin/sh
set -e
# Headless Chromium with its DevTools port on loopback: only the service in
# this container drives it.
/headless-shell/headless-shell \
  --no-sandbox --use-gl=angle --use-angle=swiftshader --disable-dev-shm-usage \
  --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 --remote-allow-origins='*' &
CHROME_PID=$!
i=0
until wget -qO- http://127.0.0.1:9222/json/version >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -gt 60 ]; then echo "chromium did not come up" >&2; exit 1; fi
  sleep 0.5
done
# The service cannot work without the browser: when Chromium dies, end the
# container so the restart policy brings both back.
( while kill -0 "$CHROME_PID" 2>/dev/null; do sleep 2; done; echo "chromium exited" >&2; kill 1 ) &
exec /usr/local/bin/inherit-captcha

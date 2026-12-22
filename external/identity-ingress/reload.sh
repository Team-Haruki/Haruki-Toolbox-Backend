#!/bin/sh
# Loads the Caddyfile next to this script into the running ingress. An invalid
# configuration is refused before the running instance hears of it. Open
# connections, uploads and WebSockets continue on the previous configuration.
#
# Variables come from the environment of this command, not from that of the
# running instance: run it inside the container, and pass changed values to it.
set -eu
config="$(dirname "$0")/Caddyfile"
caddy validate --config "$config" --adapter caddyfile
exec caddy reload --config "$config" --adapter caddyfile

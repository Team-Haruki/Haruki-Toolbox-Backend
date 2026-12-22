#!/bin/sh
# reload.sh log|enforce
#
# Loads the Caddyfile next to this script into the running ingress, with the
# origin check in the given mode. An invalid configuration is refused before
# the running instance hears of it. Open connections, uploads and WebSockets
# continue on the previous configuration.
#
# Variables come from the environment of this command, not from that of the
# running instance: run it inside the container, and pass changed values to it.
# The mode is an argument because a container keeps the environment it was
# created with: taken from there, any later reload would undo a switch to
# enforce without a word.
set -eu
case "$*" in
log | enforce) ;;
*)
	echo "usage: $0 log|enforce (the mode of the origin check)" >&2
	exit 2
	;;
esac
export IDENTITY_INGRESS_ORIGIN_CHECK="$1"
config="$(dirname "$0")/Caddyfile"
caddy validate --config "$config" --adapter caddyfile
caddy reload --config "$config" --adapter caddyfile
echo "origin check: $1"

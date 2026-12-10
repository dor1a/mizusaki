#!/usr/bin/env bash
# A stand-in for the wrapper a real repository has (R1): `./stack.sh <stack>
# [args...]` runs Compose for that stack, from this directory, after linking
# the stack to the host's .env the way the real one does on every run.
set -euo pipefail
cd "$(dirname "$0")"
stack=${1:?usage: ./stack.sh <stack> [args...]}
shift
if [[ ! -f "./$stack/docker-compose.yml" ]]; then
	echo "${0##*/}: unknown stack: $stack" >&2
	exit 1
fi
[[ -e "./$stack/.env" ]] || ln -s ../.env "./$stack/.env"
exec docker compose --progress quiet -f "./$stack/docker-compose.yml" "$@"

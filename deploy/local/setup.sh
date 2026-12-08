#!/bin/sh
# Sets a host up the way a person would: a clone, a symlink to the host's
# directory in it, an .env with the secrets, and every stack brought up.
set -eu
host=$(hostname)
git clone -q /srv/compose-stack.git /docker/compose-stack
ln -s "compose-stack/$host" /docker/compose
mkdir -p /docker/cli/cli-plugins
cp /usr/local/libexec/docker/cli-plugins/docker-compose /docker/cli/cli-plugins/
printf 'DB_PASSWORD=must-not-show-%s\n' "$host" > /docker/compose/.env
/local/try.sh up

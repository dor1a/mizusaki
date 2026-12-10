#!/bin/sh
# One step of a change on its way to a host. Runs in alpha or beta.
set -eu
host=$(hostname)
work() {
  rm -rf /tmp/work
  git clone -q /srv/compose-stack.git /tmp/work
  cd "/tmp/work/$host"
  git config user.name local
  git config user.email local@example.com
}
publish() { # <message>
  git add -A
  git commit -qm "$1"
  git push -q origin HEAD:main
  git log -1 --format='in Git: %h %s'
}
case $1 in
change) # someone pushes a change to this host's 50-apps
  work
  n=$(($(sed -n 's/.*RELEASE: "\([0-9]*\)"/\1/p' 50-apps/docker-compose.yml | head -1) + 1))
  sed -i "s/RELEASE: \"[0-9]*\"/RELEASE: \"$n\"/" 50-apps/docker-compose.yml
  publish "feat(apps): release $n on $host"
  ;;
new) # someone pushes a new stack
  work
  mkdir 60-extra
  cat > 60-extra/docker-compose.yml <<'EOF'
services:
  extra:
    image: busybox:1.37
    command: ["sleep", "1000000"]
    restart: unless-stopped
EOF
  publish "feat(extra): add a stack on $host"
  ;;
pull)
  git -C /docker/compose-stack pull -q --ff-only
  git -C /docker/compose-stack log -1 --format='checkout: %h %s'
  ;;
up)
  cd /docker/compose
  for stack in [0-9][0-9]-*; do
    [ -e "$stack/.env" ] || ln -s ../.env "$stack/.env"
    docker compose --progress quiet -f "./$stack/docker-compose.yml" up -d
  done
  ;;
file) # a mounted file changes on beta after its container started
  touch /docker/compose/40-monitoring/rules/hosts.yml
  ;;
rules) # someone pushes a change to a file beta's 40-monitoring mounts
  work
  printf '# %s\n' "$(date +%s)" >> 40-monitoring/rules/hosts.yml
  publish "fix(monitoring): change the rules on $host"
  ;;
broken) # someone pushes an image that does not exist to this host's 50-apps
  work
  sed -i 's|image: busybox:1.37|image: busybox:no-such-tag|' 50-apps/docker-compose.yml
  publish "feat(apps): an image that does not exist on $host"
  ;;
unbreak) # and then fixes it
  work
  sed -i 's|image: busybox:no-such-tag|image: busybox:1.37|' 50-apps/docker-compose.yml
  publish "fix(apps): back to an image that exists on $host"
  ;;
dirty) # someone edits a tracked file on the host and does not commit it
  printf '# edited on the host\n' >> /docker/compose/50-apps/docker-compose.yml
  ;;
clean) # and undoes it
  git -C /docker/compose-stack checkout -- .
  ;;
orphan) # a service is gone from the files and its container still runs
  docker run -d --name 50-apps-former-1 \
    --label com.docker.compose.project=50-apps --label com.docker.compose.service=former \
    --label com.docker.compose.oneoff=False busybox:1.37 sleep 1000000 > /dev/null
  ;;
*)
  echo "use change, new, pull, up, file, orphan, rules, broken, unbreak, dirty or clean" >&2
  exit 1
  ;;
esac

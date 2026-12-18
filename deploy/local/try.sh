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
settings() { # [windows]: the settings of the example, with the windows given
  windows=""
  [ -z "${1:-}" ] || windows=",
  \"windows\": [$1]"
  cat > ../.cd/mizusaki.json <<EOF
{
  "manual": ["alpha/10-edge"],
  "auto": ["beta/*"],
  "prune": ["beta/50-apps"]$windows
}
EOF
}
publish() { # <message>
  git add -A
  git commit -qm "$1"
  git push -q origin HEAD:main
  git log -1 --format='in Git: %h %s'
  tell
}
tell() { # tells the server of the push, signed as GitHub signs a webhook
  body='{"ref":"refs/heads/main"}'
  sum=$(printf %s "$body" | openssl dgst -sha256 -hmac "$LOCAL_WEBHOOK_SECRET" | sed 's/^.*= //')
  if said=$(wget -q -O - --header "X-GitHub-Event: push" --header "X-Hub-Signature-256: sha256=$sum" \
    --header "Content-Type: application/json" --post-data "$body" http://server:7787/hooks/github 2>/dev/null); then
    echo "webhook: $said"
  else
    echo "webhook: the server is not up yet; the agents fetch at their next poll"
  fi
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
kill) # someone removes a container of this host's 50-apps by hand
  docker rm -f "$(docker ps -q --filter label=com.docker.compose.project=50-apps | head -1)" > /dev/null
  ;;
gone) # someone removes the container of this host's 20-datastore db by hand
  docker rm -f "$(docker ps -q --filter label=com.docker.compose.project=20-datastore --filter label=com.docker.compose.service=db)" > /dev/null
  ;;
drop) # someone removes the helper service from beta's 50-apps in Git
  work
  sed -i '/^  helper:/,$d' 50-apps/docker-compose.yml
  publish "feat(apps): drop the helper on $host"
  ;;
window) # someone sets a sync window that is on now, for an hour either way
  work
  now=$(date +%s)
  settings "{\"from\": \"$(date -u -d "@$((now - 3600))" +%H:%M)\", \"to\": \"$(date -u -d "@$((now + 3600))" +%H:%M)\", \"zone\": \"UTC\"}"
  publish "chore: a sync window that is on now"
  ;;
nowindow) # and takes it out again
  work
  settings
  publish "chore: no sync window"
  ;;
env) # someone lists a key in the example that the host's env file lacks
  work
  printf 'NEW_KEY=\n' >> .env.example
  publish "feat: a new key on $host"
  ;;
envfix) # and the host's env file gets it
  printf 'NEW_KEY=set-on-%s\n' "$host" >> /docker/compose/.env
  ;;
dirty) # someone edits a tracked file on the host and does not commit it
  printf '# edited on the host\n' >> /docker/compose/50-apps/docker-compose.yml
  ;;
clean) # and undoes it
  git -C /docker/compose-stack checkout -- .
  ;;
orphan) # a service is gone from the files and its container still runs
  printf 'services:\n  former:\n    image: busybox:1.37\n    command: ["sleep", "1000000"]\n' > /tmp/former.yml
  docker compose --progress quiet -p 50-apps -f /tmp/former.yml up -d
  ;;
*)
  echo "use change, new, pull, up, file, orphan, rules, broken, unbreak, kill, gone, drop, window, nowindow, env, envfix, dirty or clean" >&2
  exit 1
  ;;
esac

#!/bin/sh
# Makes the repository the hosts are cloned from. Runs in alpha.
set -eu
git init -q --bare -b main /srv/compose-stack.git
git clone -q /srv/compose-stack.git /tmp/seed 2>/dev/null
cp -R /local/repo/. /tmp/seed/
printf '.env\n' > /tmp/seed/.gitignore
cd /tmp/seed
git config user.name local
git config user.email local@example.com
git add -A
git commit -qm "feat: add the stacks of alpha and beta"
git push -q origin HEAD:main

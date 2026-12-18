<div align="center">

<img src="docs/logo/mizusaki.svg" alt="" width="128">

# mizusaki

**Keeps the Docker Compose stacks on each host in line with a Git repository, with one agent per host**

</div>

## What it does

- Reads one Git repository that already holds the Compose files, with one directory per host and one per stack in it. Each stack on each host becomes an application, the way Argo CD turns a directory into one.
- Shows whether each application matches Git (Synced or OutOfSync) and how its containers run (Healthy, Progressing, Degraded or Missing).
- Deploys with the same command and from the same checkout path a person uses. Running a stack by hand and letting mizusaki run it give the same containers, so falling back to the manual way never recreates anything.
- Notices changes to mounted configuration files, not only to the Compose file, since `docker compose up` alone does not.
- Syncs by hand or on its own, with self-heal, prune (off by default), sync windows that keep it out of the way of scheduled work, a history of what it deployed, and rollback.
- Judges containers without a health check by how long they keep running, whether they restart, and how they exit.
- Runs a small agent on each Docker host and a server that holds the web UI. The server keeps no state of its own: what to deploy lives in Git, and the deploy history lives with the agents, so a second server can run next to the first. Each agent sends its own Discord messages.
- A link to the server shows its name, a one-line description and a card in chat apps. With sign-in on, the link-preview fetchers of Telegram, Discord, KakaoTalk, Slack and others get a page with only that, since they cannot sign in; people are still sent to sign in.

[The plan](docs/PLAN.md) has the design decisions and the reasons for them.

## How it works

```mermaid
flowchart TB
    user(["User"])
    repo[("Git repository")]
    server["mizusaki<br/>web UI"]

    subgraph host["Each Docker host"]
        agent["mizusaki-agent"]
        clone["/docker/gitops<br/>the checkout"]
        link["/docker/compose<br/>this host's directory in it"]
        env[".env<br/>secrets, not in Git"]
        containers["Containers"]
    end

    user -- "commit" --> repo
    user -- "look, sync" --> server
    repo -- "fetched every 3 minutes" --> agent
    server -- "status, syncs" --> agent
    agent -- "written in a sync only" --> clone
    clone -- "symlink" --> link
    env --> link
    link -- "docker compose up -d" --> containers
```

1. A user pushes a commit. Each agent fetches it into a copy of its own (`/data`), read-only, and compares that with the checkout, and the checkout with the containers that run.
2. A stack that differs shows as OutOfSync in the web UI, with the commits and the diff. Nothing on the host has changed yet.
3. A sync moves the checkout forward and runs `docker compose up -d` with the host's own Compose, then makes again the services whose mounted files changed. Someone starts it from the web UI, or the agent does for a stack listed under `auto`.
4. The agent keeps what the sync did, and tells Discord of an automatic sync that changed something and of any that failed.

Docker has no store for configuration, as Kubernetes has for ConfigMaps, so the files a container mounts have to be on the disk of its host. That is why every host has an agent and a checkout. The agent's image holds no configuration: the repository and the directories it works with come from its environment variables and mounts.

## With hikifune

mizusaki runs next to [hikifune](https://github.com/dor1a/hikifune), which updates container images. They split the work the way a harbor does:

| | mizusaki | hikifune |
| -- | -- | -- |
| Keeps in line | The Compose configuration and mounted files in Git | The image behind each tag |
| Recreates a container when | Its configuration differs from Git | A newer image digest is out |
| Leaves alone | Image updates: the tags stay in Git and hikifune swaps the images | Configuration: it copies everything but the image |

A sync window keeps mizusaki from syncing while hikifune runs its updates.

## Install

The examples are for a host `web1` and use the 0.1.3 images, `ghcr.io/dor1a/mizusaki:0.1.3` and `ghcr.io/dor1a/mizusaki-agent:0.1.3`, for amd64 and arm64. Update the server and its agents together: they refuse to talk when their protocols differ.

### 1. The host

The repository has a directory for each host, and in it one for each stack: `web1/50-apps/docker-compose.yml`. Clone it, and link the directory of this host to the path you bring stacks up from:

```sh
git clone git@github.com:you/compose.git /docker/gitops
ln -s gitops/web1 /docker/compose
```

Bring every stack up from `/docker/compose` before the agent starts. Compose hashes that path, so a stack brought up from another one shows as OutOfSync.

The agent reaches Docker through a socket proxy, here [docker-socket-proxy](https://github.com/Tecnativa/docker-socket-proxy) on `127.0.0.1:2375` with `POST`, `CONTAINERS`, `IMAGES`, `INFO`, `NETWORKS`, `SYSTEM` and `VOLUMES` allowed besides its defaults. The host's Compose plugin has to be 5.5 or newer.

### 2. The agent

In a directory of its own, as the user who owns the clone:

```sh
mkdir data ssh
openssl rand -hex 32      # MIZUSAKI_AGENT_TOKEN
```

Put a key that can only read the repository in `ssh` as `id_ed25519`, such as a deploy key, with a `known_hosts` that has the Git server.

```yaml
services:
  mizusaki-agent:
    image: ghcr.io/dor1a/mizusaki-agent:0.1.3
    restart: unless-stopped
    network_mode: host
    labels:
      mizusaki.files: ignore
      mizusaki.protected: "true"
    user: "1000:1000"
    read_only: true
    environment:
      DOCKER_HOST: tcp://127.0.0.1:2375
      MIZUSAKI_AGENT_LISTEN: 192.0.2.1:7788
      MIZUSAKI_AGENT_TOKEN: ${MIZUSAKI_AGENT_TOKEN}
      MIZUSAKI_AGENT_DIR: /docker/compose
      MIZUSAKI_AGENT_CLONE_DIR: /docker/gitops/web1
      MIZUSAKI_AGENT_REPO: git@github.com:you/compose.git
    volumes:
      - /docker/gitops:/docker/gitops
      - /docker/gitops/web1:/docker/compose
      - /usr/libexec/docker/cli-plugins/docker-compose:/usr/libexec/docker/cli-plugins/docker-compose:ro
      - /etc/passwd:/etc/passwd:ro
      - ./ssh:/home/you/.ssh:ro
      - ./data:/data
```

- `user` is the owner of the clone, so the files a sync writes keep their owner. SSH looks that user up in `/etc/passwd`.
- The label keeps the agent from showing as OutOfSync after its own syncs: it mounts the checkout, and reads it anew every time.
- The agent listens on an address only the server reaches, such as one of a VPN. Its API takes requests with the token alone and leaves encryption to the network.
- A named volume for `/data` needs `nocopy: true`. Without it Docker gives an empty one the owner of the directory in the image, and the agent cannot write to it.

### 3. The server

```yaml
services:
  mizusaki:
    image: ghcr.io/dor1a/mizusaki:0.1.3
    restart: unless-stopped
    ports:
      - "127.0.0.1:7787:7787"
    environment:
      MIZUSAKI_AGENTS: web1=http://192.0.2.1:7788
      MIZUSAKI_TOKEN_WEB1: ${MIZUSAKI_TOKEN_WEB1}
      MIZUSAKI_AUTH: oidc
      MIZUSAKI_PUBLIC_URL: https://cd.example.com
      MIZUSAKI_OIDC_ISSUER: https://sso.example.com/application/o/mizusaki/
      MIZUSAKI_OIDC_CLIENT_ID: mizusaki
      MIZUSAKI_OIDC_CLIENT_SECRET: ${MIZUSAKI_OIDC_CLIENT_SECRET}
      MIZUSAKI_SESSION_KEY: ${MIZUSAKI_SESSION_KEY}
```

`MIZUSAKI_TOKEN_WEB1` is the token of the agent on `web1`. Register `https://cd.example.com/oauth/callback` and `https://cd.example.com/signed-out` at the provider; only members of the group `mizusaki-users` get in.

When the server runs on the same host as an agent, a firewall such as ufw drops what its container sends to the host's own address. Put that agent in a network with the server and the socket proxy instead of `network_mode: host`, and name them: `DOCKER_HOST: tcp://docker-socket-proxy:2375`, `MIZUSAKI_AGENT_LISTEN: :7788` and `MIZUSAKI_AGENTS: web1=http://mizusaki-agent:7788`.

### 4. The first syncs

Until the repository has a `.cd/mizusaki.json`, no stack is synced on its own. Look through the web UI first: a stack that shows OutOfSync says why. Then list one stack under `auto`, as below, and the rest once you have seen it work.

## Using it

The server asks the agent on each host and shows every stack: whether it matches Git, how its containers run, and why not if so. A change shows once it is in Git, before anyone pulls it, with its commits and the diff. Agents fetch into a copy of their own, so the checkout and the containers stay as they are until someone syncs.

The home page lists the applications of every host, as Argo CD's application list does: a summary of their sync status, health and automatic sync, a map from the repository to the hosts and their applications, filters that the page's address keeps, and each host's applications as a table or as tiles. A host that does not answer within five seconds shows as not answering, and the others show as usual.

The Sync button on an application's page opens the Sync panel, shaped like Argo CD's: Prune for this sync, Dry run, Force, and the services to sync. The agent moves the checkout forward to the branch in Git, runs `docker compose -f ./<stack>/docker-compose.yml up -d` from the path people use with the host's own Compose, as a person would, and makes again the services whose mounted files changed. A sync of some services runs Compose on them alone (`--no-deps`), so the others and what they depend on stay as they are. A dry run changes nothing and lists what a sync would do. It reads the files of the commit in Git and does not run Compose on them. Prune lists the containers it removes and asks for `prune` to be typed, and Force for a second click. A sync removes no container prune did not list: one that would is refused before it brings the stack up. A sync is for the commit the panel showed: when Git moved on before it starts, it is refused and nothing changes. Sync status shows each step of a sync while it runs, and what it did to each service. A service's panel in the tree has Live, Diff and Desired: what runs against what the files give, what Git changes in the service's block and in the files it mounts, and the block as written. A sync is refused while the checkout has uncommitted changes, commits Git does not have, or something untracked where Git adds a file, and one sync runs at a time on a host. It also stops before it brings anything up when someone changes the checkout while it runs. Diffs leave out env files, should Git track one, and only count them. When `env_file` is written in a way the agent does not read, only the Compose file is shown and the rest is counted. Each sync is kept on the agent with who asked for it, the commits, the result and the services it made again, but not what the commands printed, since that can hold values from `.env` files. The agent runs as the user who owns the checkout, so the files it writes keep their owner.

History and rollback lists the syncs the agent keeps for an application, the last 20 and the failed ones too, newest first: when each started, how long it took, who or what started it, how it ended, how long its commit stayed deployed, and that commit's author and subject. A click opens one in Sync status. A rollback is a commit in Git: a successful sync that moved the checkout offers a `git restore` command that takes the application's directory back to the commit before it, to run in a clone, read and push. Files the stack mounts from outside its directory stay as they are.

The globe menu at the top right switches the web UI between English and Korean, and a cookie keeps the choice. Discord messages, the API and the logs stay in English.

The settings of the stacks are in `.cd/mizusaki.json` at the top of the repository. `manual` lists those that only a person on the host brings up:

```json
{
  "manual": ["*/20-datastore"],
  "auto": ["web1/*"],
  "prune": ["web1/50-apps"],
  "windows": [{"from": "00:50", "to": "01:30", "zone": "Asia/Seoul"}]
}
```

The stacks under `auto` are synced by their agent after each fetch, one at a time in the order of their tiers, and are put back as Git has them when someone changes them by hand. A sync that failed is not tried again on its own for the same commit. `prune` removes the containers of services gone from Git, and no automatic sync starts within `windows`. The automatic sync of an application can be paused from its page. A sync is refused while the env file lacks a key its example (`.env.example`) lists.

Agents fetch every 3 minutes. For a push to arrive in seconds, as with Argo CD's webhook, set `MIZUSAKI_WEBHOOK_SECRET` on the server and add a webhook in the repository's settings on GitHub: the payload URL `https://cd.example.com/hooks/github`, the content type `application/json`, the same secret, and the push event only. The server checks each delivery's signature, takes bodies of 5 MB at most, and tells every agent to fetch now, and an agent that follows another branch lets the push go. The route is open without sign-in, since GitHub has no account to sign in with, so GitHub has to be able to reach it. The agents keep polling, so a delivery that is lost costs the wait and nothing more.

With `MIZUSAKI_AGENT_DISCORD_WEBHOOK_URL` set, an agent tells Discord of an automatic sync that brought in a commit or recreated a container, and of any sync that failed or left the stack still not as Git has it. It also tells of a stack that stays drifted from Git, unhealthy or unreadable for two polls in a row, and again once it is back. A message names the host, the application, the commits and the services, never a value from an `.env` file. Each agent keeps its last 200 messages, with a webhook or without one, and the Notifications page lists them with what became of each: sent, waiting, or not sent and why.

The Settings page shows how each agent is set up and what `.cd/mizusaki.json` says, with the applications on the host each pattern applies to and whether a sync window is on now. An application only Git has so far is listed too, and an `auto` pattern leaves out one that `manual` also matches, as the sync does. It is read only: the settings change with a commit in Git, and no token or secret shows there. The Discord webhook shows without its token.

A service's name opens what it is wired to, as written in Git with its variables left as `${...}`: its env files, the names of the variables it uses, its mounts with how many of their files Git tracks and how many changed since it started, its ports and its networks. Below that are its containers as Docker has them: the state, exit code, restarts, health checks, image digest and the events of the last day. Logs stay on the host, and the page gives the `docker logs` command for each container.

To try it on one machine, with two throwaway Docker hosts that run inside containers:

```sh
make local                # then open http://127.0.0.1:7787; Notifications shows what Discord gets
make local-sso            # the same with sign-in through a local authentik: ann may, bob may not
make local-alpha-change   # a change to a stack of alpha arrives in Git
make local-alpha-pull     # someone pulls it on alpha
make local-alpha-up       # someone brings the stacks up
make local-beta-rules     # a change to a file beta's 40-monitoring mounts
make local-alpha-broken   # an image that does not exist, for a sync that fails
make local-alpha-dirty    # an uncommitted edit, which a sync refuses
make local-alpha-gone     # a container removed by hand, which Discord hears of
make local-down
```

On a host, `mizusaki-agent status` prints the same. It compares the stacks in a host's checkout with the containers that run, and changes neither:

```
/docker/compose, Compose 5.6.1
checkout 1a2b3c4 on main, 0 behind origin/main as fetched 2026-12-07 21:40 KST

STACK         SYNC       HEALTH    SERVICES
10-edge       Synced     Healthy   1
20-datastore  Synced     Healthy   3
50-apps       OutOfSync  Degraded  9

20-datastore/postgres-init: Synced, Completed: finished and removed, or not run yet
50-apps/homepage: OutOfSync, Healthy: a file it mounts changed since it started
50-apps/wallos: Synced, Degraded: its health check fails
```

It takes the directories named like `50-apps` that hold a `docker-compose.yml`. Run it with the host's own Compose plugin (5.5 or newer), and with the directory at the path you bring stacks up from:

```sh
docker build --target agent -t mizusaki-agent .
docker run --rm --network host --user "$(id -u):$(id -g)" \
  -e DOCKER_HOST=tcp://127.0.0.1:2375 \
  -e MIZUSAKI_AGENT_DIR=/docker/compose \
  -e MIZUSAKI_AGENT_CLONE_DIR=/docker/gitops/myhost \
  -v /docker/gitops:/docker/gitops:ro \
  -v /docker/gitops/myhost:/docker/compose:ro \
  -v /usr/libexec/docker/cli-plugins/docker-compose:/usr/libexec/docker/cli-plugins/docker-compose:ro \
  mizusaki-agent status
```

Here `/docker/compose` is a symlink to the host's directory in the clone, and Docker is reached through a socket proxy. Another path or another version of Compose gives the same stack another configuration hash, and everything would look OutOfSync ([why](docs/PLAN.md#what-the-hash-depends-on)). The command exits with 1 when a stack's status cannot be worked out, and with 0 otherwise, OutOfSync or not.

A service that a sync runs through carries the label `mizusaki.protected: "true"`: the agent itself, the Docker socket proxy and the VPN. An agent that replaced its own container would stop halfway. No sync touches such a service, whether it is automatic, forced or with prune, and the others in its stack sync as usual. A stack with every service protected is manual. A change to a protected service shows as OutOfSync until a person runs `docker compose up -d` on the host, and that is also how it comes back when its container is gone. The label of a container that runs counts as well, so taking the label out of Git takes such a run too. Compose removes all the containers of services gone from Git or none, so prune removes none while a protected one is among them.

A service that reads its mounted files again by itself can carry the label `mizusaki.files: ignore`, so that a change to them does not make it OutOfSync. The resource tree leaves them out, and the service's panel still lists the mount.

## Configuration

Both binaries read their settings from environment variables. [.env.example](.env.example) lists them.

| Variable | Default | Sets |
| -- | -- | -- |
| `MIZUSAKI_LISTEN` | `:7787` | The address the server listens on |
| `MIZUSAKI_AGENTS` | | The agents, separated by commas: `web1=http://192.0.2.1:7788,web2=http://192.0.2.2:7788`. A name has lowercase letters, digits and hyphens |
| `MIZUSAKI_TOKEN_<NAME>` | | The token of each agent, with its name in upper case and `_` for `-`: `MIZUSAKI_TOKEN_WEB1` |
| `MIZUSAKI_AUTH` | | Required. `oidc` signs people in through an OpenID Connect provider. `none` has no sign-in, for a server only those who may see it can reach |
| `MIZUSAKI_PUBLIC_URL` | | Where browsers reach the server. Required for `oidc`: the provider sends them back to `/oauth/callback` there, and to `/signed-out` after a sign-out. Link previews need it for their address and card |
| `MIZUSAKI_OIDC_ISSUER`, `MIZUSAKI_OIDC_CLIENT_ID`, `MIZUSAKI_OIDC_CLIENT_SECRET` | | For `oidc`: the provider and the client |
| `MIZUSAKI_OIDC_ALLOWED_GROUP` | `mizusaki-users` | The group a person has to be in |
| `MIZUSAKI_OIDC_GROUPS_CLAIM` | `groups` | The claim of the ID token that lists the groups |
| `MIZUSAKI_OIDC_SCOPES` | `openid profile email` | The scopes to ask for |
| `MIZUSAKI_SESSION_KEY` | | For `oidc`: signs the session cookies, at least 32 bytes |
| `MIZUSAKI_OG_IMAGE` | | The address of the picture link previews show, such as `https://cdn.example.com/mizusaki.png`; empty shows the built-in 1200x630 card, when `MIZUSAKI_PUBLIC_URL` is set |
| `MIZUSAKI_WEBHOOK_SECRET` | | The secret of a GitHub webhook, at least 32 characters. With it, `POST /hooks/github` takes the push events signed with it and tells every agent to fetch now. Empty: no webhook, and changes arrive at the agents' polls |
| `MIZUSAKI_AGENT_LISTEN` | `:7788` | The address the agent listens on |
| `MIZUSAKI_AGENT_DIR` | | The directory with the host's stacks, written as you write it when you bring one up. Required |
| `MIZUSAKI_AGENT_TOKEN` | | What the server has to send, at least 32 characters. Required, except for `status` |
| `MIZUSAKI_AGENT_REPO` | | The URL of the repository to follow, without a password or token in it. Without it, a change shows only once the checkout has it |
| `MIZUSAKI_AGENT_BRANCH` | `main` | The branch to follow |
| `MIZUSAKI_AGENT_POLL` | `3m` | How often to fetch, at least `10s` |
| `MIZUSAKI_AGENT_DATA` | `/data` | Where the agent keeps its own copy of the repository. The user the agent runs as has to be able to write there |
| `MIZUSAKI_AGENT_CLONE_DIR` | `MIZUSAKI_AGENT_DIR` with symlinks resolved | The same directory by its path in the clone. Set it in a container, which cannot see that a mounted directory is a symlink on the host |
| `MIZUSAKI_AGENT_ENV_FILE` | | An env file in `MIZUSAKI_AGENT_DIR` that Compose takes the values of variables from for every stack (`--env-file`), such as `.env` for one shared file, so no stack needs a link to it. Empty: the `.env` in each stack's directory |
| `MIZUSAKI_AGENT_DISCORD_WEBHOOK_URL` | | The Discord webhook the agent tells of syncs and drift. It holds a token, so keep it with the secrets. Empty: the messages show on the Notifications page only |
| `MIZUSAKI_AGENT_DISCORD_AVATAR_URL` | | The image the messages show. Empty: the one set on the webhook |
| `MIZUSAKI_AGENT_WEB_URL` | | Where the web UI shows this host's applications, such as `https://cd.example.com/apps/web1`. A message links to its application there |
| `MIZUSAKI_AGENT_COMPOSE_ENV` | | Names of variables to pass on to Compose from the agent's environment, separated by commas, for Compose files that read one your shell exports. Besides these, Compose gets only what the docker command needs: `PATH`, `HOME`, `PWD` and the `DOCKER_*` variables that say where Docker is |

A listen address is `host:port`, and the port must be a number from 1 to 65535. The server's image has no `/etc/services` to look up a port name such as `http-alt` in. Port 0 is refused as well, since the `healthcheck` command probes the port written in the address.

## Name

Mizusaki (水先) is Japanese for pilotage, and a harbor pilot is a mizusakinin (水先人). The pilot brings a ship through the buoyed channel into port, and a tug (hikifune) pulls it to its berth.

## License

[MIT](LICENSE)

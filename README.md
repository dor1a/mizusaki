<div align="center">

<img src="docs/logo/mizusaki.svg" alt="" width="128">

# mizusaki

**Keeps the Docker Compose stacks on each host in line with a Git repository, with one agent per host**

</div>

> [!NOTE]
> This is a draft. The agent can print the state of a host's stacks. The server only answers a health check, and nothing is deployed yet. [The plan](docs/PLAN.md) has the design decisions and the milestones.

## What it will do

- Reads one Git repository that already holds the Compose files, with one directory per host and one per stack in it. Each stack on each host becomes an application, the way Argo CD turns a directory into one.
- Shows whether each application matches Git (Synced or OutOfSync) and how its containers run (Healthy, Progressing, Degraded or Missing).
- Deploys with the same command and from the same checkout path a person uses. Running a stack by hand and letting mizusaki run it give the same containers, so falling back to the manual way never recreates anything.
- Notices changes to mounted configuration files, not only to the Compose file, since `docker compose up` alone does not.
- Syncs by hand or on its own, with self-heal, prune (off by default), sync windows that keep it out of the way of scheduled work, a history of what it deployed, and rollback.
- Judges containers without a health check by how long they keep running, whether they restart, and how they exit.
- Runs a small agent on each Docker host and a server that holds the web UI and the Discord notifications. The server keeps no state of its own: what to deploy lives in Git, and the deploy history lives with the agents, so a second server can run next to the first.

## With hikifune

mizusaki is meant to run next to [hikifune](https://github.com/dor1a/hikifune), which updates container images. They split the work the way a harbor does:

| | mizusaki | hikifune |
| -- | -- | -- |
| Keeps in line | The Compose configuration and mounted files in Git | The image behind each tag |
| Recreates a container when | Its configuration differs from Git | A newer image digest is out |
| Leaves alone | Image updates: the tags stay in Git and hikifune swaps the images | Configuration: it copies everything but the image |

A sync window keeps mizusaki from syncing while hikifune runs its updates.

## What works now

`mizusaki-agent status` compares the stacks in a host's checkout with the containers that run, and changes neither:

```
/docker/compose, Compose 5.6.1
checkout 1a2b3c4 on main, 0 behind origin/main as fetched 2026-12-07 21:40 KST

STACK         SYNC       HEALTH    SERVICES
10-edge       Synced     Healthy   1
20-datastore  Synced     Healthy   3
50-apps       OutOfSync  Degraded  9

20-datastore/postgres-init: Synced, Completed: finished and removed, or not run yet
50-apps/homepage: OutOfSync, Healthy: changed since it started: homepage/services.yaml
50-apps/wallos: Synced, Degraded: its health check fails
```

It takes the directories named like `50-apps` that hold a `docker-compose.yml`. Run it with the host's own Compose plugin (5.5 or newer), and with the directory at the path you bring stacks up from:

```sh
docker build --target agent -t mizusaki-agent .
docker run --rm --network host --user "$(id -u):$(id -g)" \
  -e DOCKER_HOST=tcp://127.0.0.1:2375 \
  -e MIZUSAKI_AGENT_DIR=/docker/compose \
  -e MIZUSAKI_AGENT_CLONE_DIR=/docker/compose-stack/myhost \
  -v /docker/compose-stack:/docker/compose-stack:ro \
  -v /docker/compose-stack/myhost:/docker/compose:ro \
  -v /usr/libexec/docker/cli-plugins/docker-compose:/usr/libexec/docker/cli-plugins/docker-compose:ro \
  mizusaki-agent status
```

Here `/docker/compose` is a symlink to the host's directory in the clone, and Docker is reached through a socket proxy. Another path or another version of Compose gives the same stack another configuration hash, and everything would look OutOfSync ([why](docs/PLAN.md#what-the-hash-depends-on)). The command exits with 1 when a stack's status cannot be worked out, and with 0 otherwise, OutOfSync or not.

A service that reads its mounted files again by itself can carry the label `mizusaki.files: ignore`, so that a change to them does not make it OutOfSync.

## Configuration

Both binaries read their settings from environment variables. [.env.example](.env.example) lists them.

| Variable | Default | Sets |
| -- | -- | -- |
| `MIZUSAKI_LISTEN` | `:7787` | The address the server listens on |
| `MIZUSAKI_AGENT_LISTEN` | `:7788` | The address the agent listens on |
| `MIZUSAKI_AGENT_DIR` | | The directory with the host's stacks, written as you write it when you bring one up. `status` needs it |
| `MIZUSAKI_AGENT_CLONE_DIR` | `MIZUSAKI_AGENT_DIR` with symlinks resolved | The same directory by its path in the clone. Set it in a container, which cannot see that a mounted directory is a symlink on the host |
| `MIZUSAKI_AGENT_COMPOSE_ENV` | | Names of variables to pass on to Compose from the agent's environment, separated by commas, for Compose files that read one your shell exports. Besides these, Compose gets only what the docker command needs: `PATH`, `HOME`, `PWD` and the `DOCKER_*` variables that say where Docker is |

A listen address is `host:port`, and the port must be a number from 1 to 65535. The server's image has no `/etc/services` to look up a port name such as `http-alt` in. Port 0 is refused as well, since the `healthcheck` command probes the port written in the address.

## Name

Mizusaki (水先) is Japanese for pilotage, and a harbor pilot is a mizusakinin (水先人). The pilot brings a ship through the buoyed channel into port, and a tug (hikifune) pulls it to its berth.

## License

[MIT](LICENSE)

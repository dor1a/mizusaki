# Plan

M0 to M6 are done: the server and its agents run on real hosts since 0.1.0, and the first stacks are synced on their own. The web UI in the shape of Argo CD is built up to U4. [How it works](../README.md#how-it-works) in the README has the picture of the whole. Each item below is marked as decided, proposed or open. Proposed items are the starting point for development and can still change.

## Why

The stacks on a few Docker hosts live in one Git repository: one directory per host, one directory per stack (a numbered tier such as `50-apps`), each with its Compose file and the configuration files it mounts. A small wrapper script brings a stack up from the checkout on its host. That works, but a change pushed to Git does nothing until someone logs in and runs the script, and nothing shows which hosts still run an older configuration.

Sizing at the time: three hosts and 14 stacks that would be managed, more than 20 mounted configuration directories (alert rules, dashboards, proxy and log shipping configuration, identity provider blueprints), and on one host 8 of 33 containers without a health check.

### Tools looked at first

| Tool | Why not |
| -- | -- |
| doco-cd | The closest fit: an agent per host, no database, and it notices changes in mounted files. It deploys from its own read-only copy of each commit, so its mount paths differ from the checkout the wrapper uses. Switching between it and the manual way recreates every container that mounts a relative path, both ways |
| Komodo | Needs a core and a database running all the time, and each stack defined again in its own format. Pulls images on every push by default, which would step on hikifune's schedule and rollbacks |
| Portainer CE | Notifications are in the paid edition only |
| Arcane | Git sync results are not sent as notifications, and environment files outside the project are refused |
| Dockhand | Not open source (BSL 1.1) |

What was wanted is the shape of Argo CD (applications, sync status, health, sync windows, a history to roll back to) for Compose hosts, deployed exactly the way a person deploys.

## Requirements

### Decided

| ID | Requirement |
| -- | -- |
| R1 | mizusaki deploys the way a person does with Docker's own tools: `docker compose -f ./<stack>/docker-compose.yml up -d`, with `--remove-orphans` when prune is on, from the same checkout path, with the host's own Compose plugin and the same values of variables (an env file given with `--env-file`, or the `.env` in the stack's directory). The result of a sync and of a manual run is the same, so falling back to the manual way never recreates containers. A wrapper a repository keeps for people (such as `stack.sh`) is not needed, and nothing pulls images, which would step on hikifune |
| R2 | The Git repository that already holds the Compose files is the GitOps repository, as it is. It is not split, and its directories stay as they are; only its name changes, to `gitops-compose` (M6). mizusaki's own settings go in one directory in it (for example `.cd/`) |
| R3 | An application is one stack on one host. An application set makes them from the `<host>/<stack>` directories. Stacks deploy in the order of their tier numbers, like sync waves |
| R4 | Desired state: `docker compose config --hash` plus a hash of the contents of the mounted files Git tracks (`git ls-files` under each bind-mount source). Files an app writes into its own config directory (homepage's logs) and the host `.env` stay out; the `.env` values already reach `config --hash`. Live state: the `com.docker.compose.config-hash` label and the state of the containers. An application is Synced or OutOfSync, and Unknown when its desired state cannot be worked out. Until the agent records what it deployed (M3), a tracked file written after the container started stands in for the hash of the mounted files. The label `mizusaki.files: ignore` leaves them out for a service that reads them again by itself |
| R5 | Health: a container's health check when it has one. Without one, a container that keeps running for 2 minutes with no restart is Healthy, one that keeps restarting or exits non-zero is Degraded, one with `restart: no` or `on-failure` that exited 0 is Completed, and a missing one is Missing. A missing one whose service says `restart: no` or `on-failure` is Completed too, since the wrapper removes init containers that are done |
| R6 | Manual and automatic sync, self-heal, prune, a history of deploys, and rollback. Prune is off by default |
| R7 | One server and one agent per Docker host, as in hikifune. The agent keeps the clone and runs Compose, since the sources of bind mounts have to be on that host |
| R8 | The server keeps no state of its own. Applications, projects, options and sync windows live in Git; the deploy history and paused applications live with the agents; status is worked out on each request. A second server can run next to the first |
| R9 | Agents lock their stacks, so two syncs of the same stack never run at once. A sync of the commit already deployed does nothing |
| R10 | Hosts pull with a read-only deploy key and never push |
| R11 | Rollback is a revert commit in Git, which the agent deploys like any other. Pausing an application's automatic sync from the web UI (R40) keeps a sync from undoing what a person does by hand meanwhile |
| R12 | Setting up goes in this order: agent, repository, project, application set, application. The first two carry secrets and live in the server's configuration and the hosts' files. The other three live in Git |
| R13 | Web UI in Go with HTMX, notifications to Discord. Written in Go |
| R14 | What a sync runs through stays with a person: the VPN, the agents themselves and the Docker socket proxy mizusaki goes through, by service (R58) or with its whole stack (R32). A change to identity provider blueprints alone does not recreate the provider, which applies blueprints from the files itself (marked with a label) |
| R15 | The server and the agent live in this one repository, as in hikifune (`cmd/mizusaki`, `cmd/mizusaki-agent`, one Dockerfile with two targets), so one tag builds both from the same commit |
| R16 | A host's `.env` holds secrets only (tokens, passwords, API keys). Every value that is not secret, per-host ones such as channel and section IDs included, lives in Git in that host's `.env.<app>` files. Moving the current non-secret values out of the host files is work in the Compose repository, outside mizusaki |
| R17 | Image tags stay in Git and hikifune keeps updating the images, as it does now. hikifune recreates a container with its labels copied and only the image changed, so the configuration hash mizusaki compares does not move. Pinning digests in Git, with hikifune committing each new one, can come later |
| R18 | Agents poll the repository, every 3 minutes by default, and a setting changes the interval. Polling needs nothing exposed. A GitHub webhook can make them fetch at once (R60), and the poll stays for a delivery that is lost. They fetch into a copy of their own (R24) |
| R19 | Nothing pushes to the repository on its own. A person makes the revert commit that rolls back (R11). Deploying an earlier commit from the web UI, as Argo CD does, comes after M6: the stacks of a host share one checkout, so moving one stack back would leave the checkout changed and hold up the syncs of the others. The server and the hosts keep read-only access (R10) |
| R20 | The server dials each agent, as hikifune does (its R26). Each agent has its own token and listens on a tailnet or LAN address, and both sides check the protocol version when they connect. The tailnet provides the encryption |
| R21 | Web UI sign-in works as in hikifune (its R33): OpenID Connect with PKCE inside the app, and `MIZUSAKI_AUTH` is required, `oidc` or `none`. The first server signs people in through the identity provider. A second server is reached over the tailnet only and runs with `none`, since sign-in through the provider would depend on the host the provider runs on |
| R22 | An agent keeps its deploy history as JSON files in its data directory, the last N deploys of each stack, the way hikifune's server keeps its state (its R27) |
| R23 | The agent runs the host's own Compose plugin, mounted into its container, from the path people bring stacks up from, and passes it only the variables named in a setting and those the docker command itself needs (`PATH`, `HOME`, `PWD` and the `DOCKER_*` ones for the connection). The configuration hash depends on all three (see "What the hash depends on"). Compose has to be 5.5 or newer. A variable the files use that has no value makes the stack Unknown: Compose would go on with an empty string |
| R24 | An agent fetches into its own bare copy of the repository and compares the checkout with that, so a change shows as soon as it is in Git, and the checkout stays as people left it. A stack is OutOfSync when Git has changes for it that the checkout does not: in its directory, or in what its services mount from elsewhere in the host's. A commit the copy does not have yet, because someone pulled it first, is fetched for once. A host with commits of its own is compared from the last one Git has, and the web UI says so |
| R25 | The server reads its agents from the environment: `MIZUSAKI_AGENTS` lists names and addresses and can live in Git, and each token has a variable of its own (R16). A name is the host's in the web UI |
| R26 | A page loads each host's part by itself, so a host that does not answer holds up no other |
| R27 | What goes from an agent to the server, and into a log, holds no value from an `.env` file or from the configuration Compose works out. A container without a service goes by its ID, since a `container_name` can be built from such a value, and a service whose mounted files changed says how many, not which, since a mount's path can be too. Diffs are of files in Git, and leave out env files should Git track one: a file named as one (`.env`, `.env.*` and `*.env`, but `.env.example`), the host's env file and what `env_file` reads are only counted. When `env_file` is written in a way the agent does not read (over several lines in brackets, with escapes or a tag), any file can be one, so every changed file but the Compose file is only counted |
| R28 | A host whose Compose is older than 5.5 is left out until it is updated or replaced. An agent that runs on one anyway answers with that as the reason, and the web UI shows it for the host |
| R29 | A sync of one stack: the agent takes the host's sync lock, so one sync runs at a time on a host (R9). It refuses when the stack is manual only (R32), the checkout has uncommitted changes to tracked files, is on another branch or has commits Git does not have (R24). Otherwise it fetches, fast-forwards the checkout to the branch from its own copy, runs `docker compose -f ./<stack>/docker-compose.yml up -d` (R1), and then recreates with `--force-recreate --no-deps` the services that are still OutOfSync only because their mounted files changed. A stack that is Synced after the fast-forward is left alone. Without a repository to follow, the checkout is brought up as it is. Just before it writes the checkout, the agent checks again that it is on that branch and commit, with nothing changed and the same owner, and an ignored file such as the host's `.env` stops the fast-forward instead of being overwritten. The host's lock is a file in the agent's data directory that the commands of a sync keep open, so a sync an agent left running when it stopped still holds it. A stack whose name its history cannot go by (`NN-` and letters, digits, dots, dashes and underscores) shows, and is not synced |
| R30 | Each sync is recorded with who asked for it, the commits before and after, when it started and ended, the result (Running, Succeeded, Unchanged or Failed), why it failed and which services were recreated, found by comparing container IDs before and after. What the commands print is not kept or sent, since it can hold values from `.env` files (R27). The last 20 syncs of each stack are kept (R22) |
| R31 | A sync records, for each service, the IDs of its containers and a SHA-256 of each tracked file it mounts. A container whose ID is in that record is compared by the hashes, which also sees a file a pull deleted. Any other container falls back to the time its files were written (R4). So that the record is of the commit the sync is for, a sync stops before it brings a stack up, or finds it unchanged, when the checkout is at another commit by then or a tracked file in it changed |
| R32 | `.cd/mizusaki.json` in the repository lists the stacks that stay manual only (R14) as patterns of `<host directory>/<stack>`, such as `*/00-host`. The agent reads it from the branch it follows, or from the checkout without one. Manual stacks show no sync button, and the agent refuses to sync them |
| R33 | The agent writes the checkout as the user who owns it: it runs as that user, and a sync refuses when the checkout belongs to another, so the files a sync writes do not end up owned by someone else |
| R34 | The web UI takes a sync as a POST that Go's cross-origin protection checks, so another site cannot make a signed-in browser start one |
| R35 | A service's row, on a host's page and on the application's, opens what it is wired to and what Docker says of its containers. Wiring, as written in Git with its variables left as `${...}`: the env files it takes values from (the host's env file and its own `env_file` entries) and the names of the variables it uses, the files it mounts with whether Git tracks them and whether they changed since it started, its ports and its networks. Docker: the state, the exit code and whether memory ran out, the restarts and when it last started, the exit codes and times of the last health checks, the image and its digest, and the recent events (die, oom, restart, health status). No value of a variable, no log and no output of a health check leaves the host, since they can hold values from `.env` files (R27); the page says to run `docker logs` there with the container's ID |
| R36 | `.cd/mizusaki.json` lists the stacks a host syncs on its own (`auto`), as patterns like the manual ones (R32), from the branch the agent follows; none by default. After each fetch (R18) the agent syncs the `auto` stacks that are OutOfSync, in the order of their tier numbers (R3) and one at a time, the same way as a manual sync (R29). Its own syncs are recorded as asked by `mizusaki`. Manual-only stacks are never synced on their own |
| R37 | Self-heal: an `auto` stack that is OutOfSync while Git has nothing new for it, such as a container removed or changed by hand, is synced at the next fetch as well. A sync that failed, or that left the stack still not as Git has it, is not started again on its own for the same commit; a new commit or a manual sync starts it again |
| R38 | Sync windows: `windows` in `.cd/mizusaki.json` lists times of day, with their time zone, in which no automatic sync starts, such as hikifune's run (R55). A manual sync still can, and the web UI shows that a window is on |
| R39 | Prune: a sync of a stack that matches `prune` in `.cd/mizusaki.json` passes `--remove-orphans`, so the containers of services removed from Git go. No stack is pruned unless listed (R6). A stack removed from Git is not taken down |
| R40 | The automatic sync of an application can be paused from the web UI and started again. The agent keeps the pause in its data directory (R8), so it outlasts a restart, and the web UI shows it |
| R41 | Secrets stay in the env file of each host (R16), outside Git. A sync is refused when the env file lacks a key that the example beside it (`.env.example` for `.env`) lists, and the refusal names the keys, never a value. Encrypting them in Git (sops and an age key per host) can come later, with rollback designed together |
| R42 | Each agent sends its own Discord messages, so the server keeps no state (R8): an automatic sync that brought in a commit or recreated a container; any sync that failed or left the stack still not as Git has it, while a manual sync that worked is seen by whoever asked for it; and a stack that is drifted (OutOfSync with nothing new in Git and not synced on its own), unhealthy or unreadable for two polls in a row, then again once it is back. What it found is kept with the stack's history, so a restart neither repeats a message nor loses count. A message holds names, commits and reasons, never a value from an `.env` file (R27) |
| R43 | A settings page shows how mizusaki is set up, read only. For the repository: `.cd/mizusaki.json` as the agents read it, shown once for the hosts that read it at the same commit and once more for each other commit, then naming the hosts that read each (each `manual`, `auto` and `prune` pattern with the applications of all those hosts it applies to as `host/stack`, those only Git has so far included, an `auto` pattern leaving out a stack `manual` also matches, each sync window with its zone and whether it is on now, and why the file cannot be read when it cannot, with the hosts that did not answer). For each host: which file it read at which commit, and the agent's own settings (its version and Compose's, the branch it follows, how often it fetches, its directory, data directory and env file, and the Discord webhook it sends messages to, without its token). For the server: its agents, how people sign in (`oidc` or `none`, the issuer and the group allowed) and whether the GitHub webhook is on (R60). The page asks each agent once and shows the repository and every host from those answers, so no part shows a commit fetched after another part was asked, and two commits that begin alike are shown long enough to tell apart. The web UI changes none of it: the settings change with a commit in Git, the rest in each process's env, so the agents need no write access to the repository (R19). No token, secret or session key is shown: who has a webhook's whole address can post to the channel, so its token stays out |
| R44 | Each agent keeps the last 200 messages it made (R42) in its data directory, with what became of each: waiting, sent, or not sent and why (Discord's answer, a full queue, or the agent stopping). It keeps them without a webhook as well. The web UI's sidebar has a Notifications page that lists them per host, the newest first, next to the settings page (R43) |
| R45 | A sync from the web UI takes options, as Argo CD's Sync panel does: Prune for this sync only, which starts as the stack's `prune` setting has it (R39); Force, which recreates the chosen services even when they are Synced; and a choice of services. A sync of chosen services runs Compose on them alone (`--no-deps`), so the other services and what they depend on stay as they are, changed in Git or stopped: Compose 5.8 starts a chosen service whose dependency is stopped, and does not recreate a dependency that changed. A sync of some services does not count as one that left the stack unlike Git (R37), so the automatic sync still brings the rest. Prune lists the containers it removes, those of a service outside the default profiles that Git no longer has among them, and asks for `prune` to be typed, also when the files cannot tell which it removes. It removes no other: a sync that would is refused before it brings the stack up. A sync is for the commit the panel showed, or that the dry run or the question to confirm went by: when Git has another by the time it starts, it is refused before the checkout is written. So is a sync of a stack, or of a chosen service, that Git no longer has or puts under a profile, and a sync of chosen services when the services cannot be cut out of Git's Compose file |
| R46 | A sync records its steps as it goes: the host's lock, the fetch, the settings, the checkout, the fast-forward, the env keys, `docker compose up -d`, the services recreated for their mounted files, and the record. Each step has its state and its times, and the sync keeps what it did to each service: recreated, left as it was, removed by prune, or not chosen. The web UI shows them while the sync runs, as Argo CD's Sync status does. No step holds what a command printed (R30). A sync does not wait for health: Sync status shows the health as it is, as Argo CD does |
| R47 | A dry run changes nothing. After a fetch it runs the checks a sync runs and answers what a sync would do: how many commits the checkout would move by and those that change the stack, the diff of the stack's files, the services whose block in the Compose file or whose mounted files change, those Git adds or no longer has, the containers Prune would remove, and why a sync would be refused, a lock another sync holds and what the checkout has where Git adds a file included, ignored or in the way of a directory. A mounted file at a path a variable picks is only counted (R27). It does not compute Compose's hash for the commit in Git, which needs the files in place (see What the hash depends on), so the services it names are what the files say. It is not kept in the history |
| R48 | A service's panel has Live, Diff and Desired under its summary, as Argo CD's resource panel does. Desired is the service's block of its Compose file at the commit in Git, as written, its variables left as `${...}`, or the whole file when the block cannot be cut out. Live is not a manifest, since what Docker holds has values from env files (R27): it says whether the containers' config hash is the one the files give, their image and digest, when they started and which mounted files changed since. Diff is what Git changes in that block and in the files it mounts, against the checkout, also for a service that reads its files again by itself |
| R49 | The home page lists the applications of every host, as Argo CD's application list does: a summary on top, a row of filters, then the applications by host, as a list or as tiles. The server asks every agent at once and draws the page from their answers, waiting at most 5 seconds for each. A host that does not answer in time shows as not answering, and the others show as usual. Each host's part says when its agent answered, its checkout's commit and how far it is behind Git, its version of Compose and how many of its applications show. The page reads again every 10 seconds while its tab is shown, not while it is hidden, and once more when it is shown again. Refresh apps reads it again now. It does not ask an agent to fetch, so a new commit shows after the agent's next fetch. A page that opens first asks for the last state an agent worked out, which it has at once while no sync started or ended since, and then for the state now, one after the other so the older answer never comes last |
| R50 | The summary counts the applications on the hosts the host filter leaves: how many there are, with their services and hosts, and how many need a look; then Sync status, Health status and Auto sync (on, off, paused), each as a bar with a legend. A click on a value of a legend filters by it. Each legend counts the applications that the other filters leave, as Argo CD does, so picking OutOfSync does not drop Synced to zero. An application needs a look when its sync is not Synced, its health is neither Healthy nor Completed or its last sync failed. A host that does not answer has no applications to count, so the summary says how many hosts do not answer. The sidebar shows how many need a look on each host, and which hosts do not answer, on every page: the application list brings it with each of its answers, and every other page asks for it when it opens and again every 30 seconds. It asks each agent for the last state it worked out, as a page that opens does (R49), so an agent answers at once while that state holds and works out a new one only when it does not. It waits at most 5 seconds for each, and the sidebar shows the names alone until the answer comes. Each host keeps the same link, so the focus stays on it when the dots change |
| R51 | The filters are the host, sync, health and auto sync, needs a look only, and a search in the names of applications and services that ignores case. Images are not searched: an agent does not send them with the status, since an image can be built from a value of an `.env` file (R27). They and the choice of list or tiles live in the page's address alone, so a reload or a link shows the same list. A row and a tile show the application's health, its sync (Syncing while one runs), its services with the containers of services Git does not have, the commit of its last sync with its title, its auto sync, and its last sync with the result and who asked. A tile's Sync opens the application's page with its Sync panel. When no application matches, the page says so and links to the list without filters |
| R52 | History, a button in an application's toolbar, opens a panel that lists its syncs newest first, as Argo CD's History and rollback does: every run the agent keeps (20 a stack), failed ones too, which Argo CD leaves out. A dry run leaves no run (R47). An entry shows when the sync started and how long it took, who started it (the automatic sync or the user), its result, and for a sync that succeeded and moved the commit, how long that commit stayed deployed: until the next such sync, or until now. It shows the commits from and to, with the author, time and subject of the one it deployed. The agent records them in the run when the sync starts (protocol 7), so older runs show the commit IDs alone. A click on an entry opens Sync status of that run, with its steps and what it did to each service (R46), and the address keeps it |
| R53 | No button deploys an earlier commit (R19). An entry of a sync that succeeded and moved the commit shows a command to copy that makes the commit rolling the stack back: `git restore --source=<from> --staged --worktree -- <host>/<stack>`, then `git commit -- <host>/<stack>`, joined by `&&` so a restore that fails commits nothing. The commit leaves out work staged before. A path Git would read as a pattern goes in as `:(literal)`. It takes back the stack's directory alone, since the commits of a sync can change other stacks too (R2): `git revert <from>..<to>` would undo those as well. Files the stack mounts from outside its directory are not in the command. A person runs it in a clone, reads the diff and pushes, and the sync deploys it like any commit (R11) |
| R54 | The web UI is in English or Korean, as ukai is. English is the default. A globe menu at the bottom right of every page, over the light and dark switch, posts the choice to `/lang`, which keeps it in a `mizusaki_lang` cookie (a year, HttpOnly, SameSite=Lax) and returns to the page it came from, on this server only. HTMX requests carry the language in a header, so the parts that reload stay in it. Texts are looked up by their English, so one without a translation shows in English. A test collects the texts of the templates and the Go code and fails on one with no Korean, on a Korean entry nothing uses, and on a format whose verbs differ. API answers, logs and Discord messages stay in English |
| R55 | Every automatic stack has a window closed from 00:50 to 01:30 (R38), so mizusaki does not sync a stack while hikifune's update at 01:00 recreates its containers |
| R56 | The home page shows a map under the summary. A line across the content parts the two, as the overview, from the filters and the list. The map has the repository with the branch and commit Git has, a line from it to each host, and in each host its applications by name. An application has the color of its state: green when it is as in Git and healthy, the accent while it starts or a sync of it runs, yellow when it needs a look (R50), red when it is Degraded. A host is red when one of its applications is, then the accent while a sync runs, then yellow when one needs a look. Its line moves faster while a sync runs, turns yellow when an application is OutOfSync, and is a still, broken red line when the agent does not answer or cannot read Git, and a still gray one when the host does not follow Git. A click on a host's heading sets the host filter, or clears it, and one on an application opens its page. The map keeps every host whatever the filters are, and dims what they leave out. It stays as it is while the list reads again with nothing new, so its lines do not start over. With reduced motion set in the system, nothing on it moves, and on a narrow screen the lines go and the boxes stand one above the other |
| R57 | The pane of the resource tree has a grip under it that sets its height, from 240px to 3000px. The browser keeps the height for every application, and a double-click goes back to the usual one. At 100% the tree fits the new height, and a tree zoomed in keeps its scale as far as the zoom goes, from 100% to 200% |
| R58 | A service with the label `mizusaki.protected: "true"` is left alone by every sync: a sync of all brings up the others by name with `--no-deps`, a sync that names it is refused, and Force, the mounted files and self-heal pass it by. It is for what a sync runs through, the agent itself, the Docker socket proxy and the VPN, so the exporters next to them in the host's stack sync as usual and the stack need not be manual (R14). The label counts when the files a sync goes by have it or when a container runs with it, so a commit that drops the label does not have the next sync replace that container. A label that Git drops before any container was made with it counts no more. Compose removes every orphan or none, so while a protected container is among them a sync asked to prune is refused, and the setting of R39 removes none and syncs the services all the same. A dry run reads the label in the service's own block as written, not one that comes from an anchor or another file. What differs in a protected service still shows as OutOfSync, and Discord hears of it as of any drift (R42), but the automatic sync does not go on for it and a sync does not count it as left undone (R37). A stack with every service protected counts as manual. hikifune's label is another one: it keeps hikifune off itself and off the mizusaki server, which a sync can replace |
| R59 | A link to the server shows a preview in chat apps: the name, a one-line description and a 1200x630 card (Open Graph and Twitter card tags). The address and the built-in card are absolute, from `MIZUSAKI_PUBLIC_URL`; with none set the preview has neither. `MIZUSAKI_OG_IMAGE` replaces the card, and shows without a public URL too. With sign-in on, a GET or HEAD whose User-Agent names a link-preview fetcher (Telegram, Discord, KakaoTalk, Slack, Facebook, X, LinkedIn, WhatsApp, LINE, Teams) gets a page with the preview and a sign-in link instead of the redirect, which it would follow to the provider's sign-in page and show that. People and HTMX requests are sent to sign in as before, and those answers say `Vary: User-Agent, HX-Request` |
| R60 | With `MIZUSAKI_WEBHOOK_SECRET` set, the server takes GitHub's push events at `POST /hooks/github`, outside sign-in, and checks each delivery's `X-Hub-Signature-256`, an HMAC-SHA256 of the body with that secret, before it parses the body. It takes four deliveries at a time and a body of 5 MB at most, which is far past a push to a repository of Compose files, so the bodies held before their signatures are checked stay small; a larger push comes with the poll. A ping is answered, other events, tags and deleted branches are let go, and a push to a branch is passed to every agent at once (`POST /api/v1/fetch` with the ref). An agent that follows that branch cuts its wait short and fetches, then syncs its `auto` stacks as after any fetch (R36); a push to another branch is let go. The agent answers before it fetches, and pushes heard while it waits are one fetch. The delivery is answered with what each agent said, 502 when none answered so GitHub shows it failed, and never with an agent's address. A delivery sent again only makes the agents fetch once more |

### Proposed

| ID | Proposal | Why |
| -- | -- | -- |
| P3 | Only Compose stacks. DNS and tunnel routes, and identity provider configuration, stay where they are managed now | Each has its own tool and source of truth |

### Not doing

| Item | Reason |
| -- | -- |
| Canary and blue-green deployments | Out of scope for a few hosts |
| Deploying from a copy of the repository other than the host's checkout | Breaks R1 |
| Docker Swarm, also as a swarm of one on each host, for its configs and secrets | They would keep configuration off the host's disk, but only Swarm services can use them, so every stack would move from `docker compose up` to `docker stack deploy`. That ignores `restart`, `network_mode`, `devices`, `privileged` and `pid`, and refuses the way Compose reserves a GPU: 12 of the 64 services on the three hosts could not move with the settings they have. A config cannot be changed, only replaced by one with another name, and a Swarm service has no Compose hash to compare (R4) |
| HTTP and TCP checks that mizusaki runs from a label | A service that needs one gets a Compose health check, which R5 already reads |
| Stopping a sync from the web UI | Compose stopped part of the way leaves the stack half changed (R46) |
| Argo CD's Apply Only, Replace, Retry and Sync Options | They are for Kubernetes, or Force and R37 already cover them (R45) |
| Syncing several applications at once, as Argo CD's Sync Apps does | The automatic sync brings them (R36), and a sync by hand goes one application at a time from its Sync panel (R45) |
| Favorites, a sort menu and pages in the application list | A few hosts have about twenty applications. The list goes by host, then by name (R49) |
| Regular expressions, label filters and a view of pie charts in the application list | The summary on top and the filters of R51 are enough for a few hosts |
| Argo CD's Rollback and Redeploy in History | The stacks of a host share one checkout, so deploying an earlier commit for one stack holds up the others (R19). A commit made with the command of R53 rolls back instead |
| Languages other than English and Korean, and the browser's language as the default | The people who use it read one of the two, and the menu sets it once (R54) |

## What the hash depends on

Measured for M1, with the same files each time:

| What differs | Effect on `docker compose config --hash` |
| -- | -- |
| The version of Compose | The hash of a service with an `env_file`, mounts and `depends_on` was different in 2.29, in 2.33 to 2.40 and in 5.8. An agent with its own Compose would find such stacks OutOfSync, and a sync would recreate their containers |
| A Compose older than 5.5 | It leaves out what `env_file` brings in, so the hash is not the one the same Compose labels the container with |
| The path | Relative mounts are hashed as absolute paths, and a symlink is not resolved. On a host where people use `/docker/compose`, a symlink into the clone, the path in the clone gave 16 of 34 services another hash |
| The environment | A variable in the shell wins over `.env`. Three services on that host read `HOST`, which only the login shell exported |
| The contents of a mounted file | None, which is why R4 looks at the files as well |

## With hikifune

| | mizusaki | hikifune |
| -- | -- | -- |
| Keeps in line | The Compose configuration and mounted files in Git | The image behind each tag |
| Recreates a container when | Its configuration hash differs from Git | A newer image digest is out |
| Leaves alone | Image updates (R17) | Configuration: it copies everything but the image |
| Runs | On a push to Git, or by hand | On its daily schedule |

The two meet on the same containers, so R55 keeps them apart in time and R17 keeps them apart in what they change.

## Milestones

Proposed order. Each milestone ends when its "Done when" holds. Integration tests run against Docker-in-Docker containers, never the developer's own Docker.

### M0. Skeleton

- `go.mod`, `cmd/mizusaki`, `cmd/mizusaki-agent`, `internal/`, one Dockerfile with a server target and an agent target, `.env.example`.
- GitHub Actions: `go vet`, `go test` and both image builds on every push. Images go to GHCR on tags only.

Done when: CI passes on `dev` and both images build for amd64 and arm64.

### M1. Desired and live state, read only

- The agent keeps a clone, finds its stacks, and works out each stack's desired hash (R4).
- It reads the live state from the containers' labels and states, and the health (R5).
- `mizusaki-agent status` prints every stack as Synced or OutOfSync and its health. Nothing is changed.
- It compares the checkout as it is. How far that is behind its upstream is printed as of the last fetch.

Done when:

1. On one host, the services it calls OutOfSync are the ones `docker compose create --dry-run` would create or recreate, apart from init containers that are done. Changes to mounted files, which Compose does not see, are judged by R4.
2. Integration tests change the Compose file, an env file, the host `.env` and a mounted file, and remove, stop, break and crash containers, and find the right status each time.
3. Running it leaves the containers and the checkout as they were.

Left for later: a mounted file that a pull deletes (M3, with the recorded hash).

### M2. Server and web UI, read only

- The server dials the agents and shows the applications of every host with their status, health and the reasons, and the commits and the diff Git has for one that the host does not.
- The applications are the stacks each agent finds by the names of the directories. The settings directory in the repository (R2) comes with the first options that need it, in M4.
- Sign-in (R21).
- `make local` runs all of it on one machine, with throwaway Docker hosts and a repository of its own.

Done when:

1. On each host, the page shows what `mizusaki-agent status` prints there.
2. After a push that changes one stack, that stack shows as behind Git without anyone pulling, and no other does.
3. An agent that is down, has another token or speaks another protocol shows as such, and the other hosts show as before.
4. Without signing in, no state can be read.
5. No value from an `.env` file gets to a page, a log or an answer of an agent (R27).
6. The containers and the checkout stay as they were.

It is tried on one machine first. Before the first real host, the agent needs a read-only deploy key for the repository (R10) and an SSH client in its image.

### M3. Manual sync

- Sync one application from the web UI: the agent takes the lock, brings the checkout up to Git and runs Compose on the stack (R29). History is recorded on the agent (R30).
- What a sync deploys is recorded, and the status compares mounted files with it from then on (R31).
- The settings directory starts with the list of manual-only stacks (R32).

Done when:

1. In `make local`, an OutOfSync application synced from the web UI comes up Synced and Healthy, and the containers of the other applications stay as they were.
2. When only the mounted files of an application changed, a sync recreates the services that mount them and leaves the ones labelled `mizusaki.files: ignore`.
3. A second sync while one runs is refused as running, and a sync of an application that is already Synced changes nothing.
4. A checkout with uncommitted changes, on another branch or with commits Git does not have is refused with the reason, and is left as it was.
5. The history of syncs survives a restart of the agent and shows on the application's page. No value from an `.env` file is in it, in a log or in an answer of the agent (R27).
6. A sync that fails is recorded as Failed, with the reason on the page.
7. An application listed as manual only has no sync button, and the agent refuses to sync it.

Left for later: automatic sync, prune and rollback (M4).

### M4. Automatic sync

- The agent syncs the `auto` stacks after each fetch (R36), heals them (R37), keeps out of the sync windows (R38) and prunes where asked (R39).
- Automatic sync is paused and started again per application from the web UI (R40).
- A sync checks the env file against its example (R41).

Done when:

1. In `make local`, a commit to an `auto` application is deployed within one poll without anyone pressing Sync, and an application that is not `auto` only shows OutOfSync.
2. When several stacks change, they are synced one at a time in the order of their tiers. A failed sync is recorded and not started again on its own for the same commit.
3. A container removed by hand from an `auto` application comes back within one poll.
4. Within a sync window no automatic sync starts, and it starts once the window ends. A manual sync works within one.
5. With prune on, the container of a service removed from Git goes; with prune off it stays and shows as a container of no service.
6. An application paused from the web UI stays paused after the agent restarts, and is synced again once started.
7. A host whose env file lacks a key of its example is refused with the name of the key, and no value shows anywhere.
8. A manual-only application is never synced on its own.

### M5. Notifications

- A service's row opens what it is wired to and what Docker says of its containers (R35).
- Each agent sends Discord messages for its syncs, failures and applications that drift (R42).
- The sidebar gets Notifications, the messages each agent kept (R44), and Settings, how mizusaki is set up, read only (R43).

Done when:

1. In `make local`, a commit to an `auto` application brings one message within a poll, with the host, the application, the commits and the services recreated.
2. A sync that failed brings one message with the reason, and no other for the same commit.
3. A container removed by hand from an application that is not `auto` brings a message within two polls, and another once it is back.
4. A restart of the agent sends nothing by itself.
5. No message and no service page holds a value from an `.env` file.
6. When Discord does not answer, syncs go on, and the agent logs what it could not send.
7. A service's row opens its page, with what R35 lists and the `docker logs` command for each container.
8. Notifications lists each host's messages with what became of each, for a host without a webhook as well, and after its agent restarts.
9. Settings shows each agent's settings and what `.cd/mizusaki.json` matches on its host, and no token, secret or session key, a webhook's included.

### U1 to U4. A web UI in the shape of Argo CD

Before M6, the web UI takes the shape of Argo CD's screens, since that shape is what was wanted (see Why). Each screen starts from Argo CD's UI source (`argo-cd/ui`) and its documentation. `docs/mockup/ui.html` shows the target with made-up data; open it in a browser.

- U1. The application page: a status panel, the resource tree and a panel for the node picked in it. The agent sends the author and message of each commit (protocol 5).
- U2. The Sync panel with its options, and the status of a sync step by step. The node panel gets what Git has, what runs and the diff between them.
- U3. The application list: a summary on top, then a filter row and the applications by host. Tiles are an option.
- U4. A History panel with each sync's commit and a command that rolls the stack back, and a switch between English and Korean, as in ukai. The agent records the commit a sync deploys (protocol 7).

Logs stay out (R35), and the home page is the application list.

U1 is done when:

1. In `make local`, an application's page shows three panels: its health, with what is not healthy; its sync status, with the commit Git has, its author and message, and whether it syncs on its own; and its last sync, with the result, the commit and its message, and who asked.
2. The resource tree shows the application, its services, their containers, the files from Git they mount and the containers of no service. Each node shows its health and sync as icons where it has them, a file having no health and a container of no service no sync, and a container its age and restarts.
3. The tree grows from the application when the page opens. It folds and unfolds node by node and all at once, filters by name, moves by dragging and zooms from 100% to 200% with the wheel and buttons. A reload every 10 seconds keeps its place, zoom and folds.
4. A click on a node opens a panel from the right: for a service and a container what R35 lists, as Summary and Events, and for a file its mount. The address keeps the node, so a reload opens the panel again.
5. A list view shows the services as a table.
6. An agent of protocol 4 is refused with the message to run the same release of both.
7. No panel and no node holds a value from an `.env` file: paths stay as written and containers go by service and number.

U2 is done when:

1. In `make local`, the Sync panel shows the commit in Git with its author and message, Prune, Dry run and Force, and the services with all, out of sync and none. Prune starts checked for a stack listed under `prune` (R45).
2. A sync of one chosen service recreates it alone: its dependencies and the other services keep their containers. The rest stay OutOfSync, and an `auto` stack brings them at the next fetch.
3. Force recreates the chosen services when they are Synced as well. Prune lists the containers it removes and starts only once `prune` is typed.
4. A dry run changes no container and no file of the checkout, names the services a sync would recreate and the containers Prune would remove, and leaves nothing in the history (R47).
5. While a sync runs, Sync status shows its steps with their state and time and a duration that grows each second, and once it ends, what it did to each service. A sync that failed shows the step it failed at and why (R46).
6. A service's panel shows Live, Diff and Desired. Desired keeps `${...}` as written, and Diff shows what Git changes in its block and its mounted files (R48).
7. An agent of protocol 5 is refused with the message to run the same release of both.
8. No panel, step or answer holds a value from an `.env` file.

U3 is done when:

1. In `make local`, the home page shows the summary, the filters and the applications of both hosts by host, as a list and as tiles. The summary counts the applications of the hosts picked, and each host's part says how many of its applications show (R49, R50).
2. A click on a value of a legend, a filter or a search narrows the list, and the address keeps it: a reload, and the same address in another tab, show the same list. Each legend still counts its other values (R50, R51).
3. With one agent stopped, the page shows within about 5 seconds, that host as not answering in the summary, the sidebar and its own part, and the other host as usual (R49, R50).
4. The list reads again every 10 seconds, not while its tab is hidden, and once more when the tab is shown again.
5. A tile's Sync opens the application's page with its Sync panel open.
6. On an application's page, the resource tree fits whole at 100% when it opens, and its pane is at most 640px tall, as the mockup shows.
7. The protocol stays 6, and no row, tile, count or search result holds a value from an `.env` file.

U4 is done when:

1. In `make local`, History in an application's toolbar opens a panel from the right with every sync the agent keeps for the stack, newest first, failed ones too. Each entry shows when it started, how long it took, who started it, its result, how long its commit stayed deployed, and the commits from and to with the author, time and subject of the one deployed (R52).
2. A click on an entry opens Sync status of that run with its steps and services. The address keeps the panel and the run, so a reload opens them again.
3. An entry of a sync that succeeded and moved the commit offers the command of R53 to copy. In `make local`, that command run in a clone of the local repository, committed and pushed, then synced, brings the stack's files and containers back to the earlier commit, and leaves the other stacks' directories as they were.
4. The globe menu switches the whole web UI between English and Korean, including the parts that reload, a new tab and a page after signing in again. English shows when no cookie is set (R54).
5. The test of R54 passes, and fails on a template text or a Go text with no Korean entry, and on a Korean entry nothing uses.
6. API answers, logs and Discord messages are in English whichever language the web UI is in.
7. An agent of protocol 6 is refused with the message to run the same release of both. Runs recorded before show the commit IDs alone.
8. No entry, command or translated text holds a value from an `.env` file.

### M6. Release candidate

- One low-risk stack on one host first, then the rest of that host, then the other hosts.

The pieces go where hikifune's do. `web1` is the host with the server and `web2` the second one; the private Compose repository says which hosts they are.

| Piece | Where | How |
| -- | -- | -- |
| Server | web1 `50-apps`, on `10-edge` and `50-apps` | A public name through the tunnel, `MIZUSAKI_AUTH=oidc` with a provider in the authentik blueprints of `30-sso` |
| Agent | the `00-host` of web1 and web2, on the host network | Docker through the socket proxy (`tcp://127.0.0.1:2375`), the checkout and the host's Compose plugin mounted as in the README, a token of its own, a read-only deploy key (R10), listening on the host's tailnet address (R20) |
| First stack | web2 `40-monitoring` | Alloy alone: if a sync goes wrong, only that host's logs and metrics stop |

On a host, the clone goes to `/docker/gitops`, and `/docker/compose` is a link to the host's directory in it:

| Path | Whose | Setting |
| -- | -- | -- |
| `/docker/gitops` | mizusaki's. The agent compares against its own copy of GitHub (R24) and writes here only in a sync | `MIZUSAKI_AGENT_CLONE_DIR=/docker/gitops/<host>` |
| `/docker/compose` | People's, to read the files and to bring a stack up by hand | `MIZUSAKI_AGENT_DIR=/docker/compose` |

People and the agent both bring stacks up from `/docker/compose`, since Compose hashes that path as written ([why](#what-the-hash-depends-on)). Before the first agent starts, the repository is renamed from `compose-stack` to `gitops-compose`, the clones move to `/docker/gitops`, and the containers of web1 brought up from the clone's own path are brought up again from `/docker/compose`.

`00-host` and `02-socket` stay manual on every host (R14) until the services a sync runs through carry the label of R58. web1 `50-apps` need not be manual for the server in it: the agent does the work, and goes on while the server is made again. Every `auto` stack gets a window closed from 00:50 to 01:30, around hikifune's update at 01:00 (R55). Both images carry a healthcheck, and Compose sets its timeout to 10s, as for the other apps.

M6 is done when:

1. A tag `v0.1.0-rc.N` builds both images, and the server and the agents run the same one.
2. Each agent, started with no stack set `auto`, shows every stack of its host Synced without syncing anything. A stack that shows OutOfSync is explained before going on: another path or another Compose version changes the hash.
3. Signing in goes through authentik: a member of the allowed group gets in and anyone else is refused.
4. With web2 `40-monitoring` set `auto`, a commit that changes it alone is synced within one poll, Discord gets the message and the history keeps the run. A revert commit rolls it back the same way (R11).
5. A commit pushed while the window is closed is synced once it opens.
6. The rest of web2 is synced by hand from the web UI, then web1.
7. No panel, log line or Discord message holds a value from an `.env` file.

How each went with 0.1.0-rc.2:

| | Seen |
| -- | -- |
| 1 | The server and both agents ran `0.1.0-rc.2` |
| 2 | Every stack Synced but two, each with a service whose mounted file had changed since it started |
| 3 | A member got in. There was no second account to try, so the refusal was seen against a stand-in provider only: 403, with the page that says no access |
| 4 | The commit was synced 1 minute 46 seconds after it was pushed, and the sync took 13 seconds. The revert commit went the same way, with item 5. Discord got both messages |
| 5 | A commit pushed at 11:43 with a window closed until 12:00 showed as OutOfSync and was left alone, and its sync ran at 12:01. A sync of another stack by hand had moved the checkout at 12:00, so what was left for the automatic one was the container |
| 6 | The one stack left on web2 and six on web1 were synced from the web UI. Six of the seven had nothing to change and kept their containers, and one made again the service whose mounted file had changed |
| 7 | 44 values from the `.env` files of both hosts, looked for in every answer of the agents' API, the logs and the files they keep, and found nowhere |

What the first hosts taught:

- An empty named volume takes the owner its directory has in the image, so the agent could not write to `/data` until `volume.nocopy` was set.
- A firewall such as ufw drops what a container sends to its own host's address. The agent beside the server is therefore in the server's network, not in the host's.
- The agent mounts the checkout, so each sync made it show as OutOfSync itself. It carries `mizusaki.files: ignore` now, and the resource tree leaves out the mounts of a service with that label, as a change in them says nothing.
- An agent that syncs the stack it is in stops halfway: Compose stops its container, and the new one stays created and never starts. The same goes for the socket proxy it reaches Docker through. A person has to bring them up, which is what R58 keeps them for.
- Compose 5.5.0 and 5.6.1 stop the services they bring up when the definition of a network changed that a service left out still uses, and then fail, as the network cannot be removed. Compose 5.8.1 leaves the network and says so. A protected service is left running in each case, but the others of its stack can stay down until a person brings the whole stack up.
- `${HOST}` in a Compose file was set only in an interactive shell. The host names are written out now, and `MIZUSAKI_AGENT_COMPOSE_ENV` stays for those who need it.

The third host is a Synology NAS with Docker 24.0.2 on a 4.4 kernel, and its system ships Compose 2.20.1, which hashes every service differently. It joined after 0.1.0 with Compose 5.6.1 in `~/.docker/cli-plugins` of the person who brings stacks up, mounted into the agent as well. Every container was made again once with it, from the same images and on the same volumes. Root does not look in that directory, so a `sudo docker compose up` there would still make them again with the old one.

## Open questions

| # | Question | Notes |
| -- | -- | -- |
| 1 | Images in Git | Decided: tags only (R17) |
| 2 | Where secrets live after M3 | Decided: in the env file of each host, checked against its example before a sync (R41). Encrypting them in Git can come later, with rollback designed together |
| 3 | Polling interval | Decided: 3 minutes by default (R18) |
| 4 | Who pushes a rollback's revert commit | Decided: nothing pushes on its own, and a person makes the revert commit (R19) |
| 5 | How the server and the agents talk | Decided: the server dials each agent with a token per agent (R20) |
| 6 | How a person signs in to the first server | Decided: OpenID Connect inside the app, set with `MIZUSAKI_AUTH` (R21) |
| 7 | Where and in what form an agent keeps its deploy history | Decided: JSON files in the agent's data directory (R22) |
| 8 | "Done when" for M2 to M6, and for U1 to U4 | Decided: each is written when its milestone starts |

## Logo

[docs/logo/mizusaki.svg](logo/mizusaki.svg) is the logo for the README and other large sizes: a container ship coming up a channel between red and green buoys. [docs/logo/favicon.svg](logo/favicon.svg) keeps only the ship and one buoy of each color for 32 pixels and below. Both use the frame and colors of hikifune's logo.

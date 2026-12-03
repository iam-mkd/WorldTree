# DECISIONS

## 2026-11-26 — Narrow scope after Spike A (user approved "Narrow, run Spike B")
- Don't build a worktree manager; integrate with worktrunk hooks (`pre-start`, `pre-remove`) instead.
- Defer per-world DB cloning / Postgres slicing: compose-per-world already gives each world its own Postgres.
- Why: worktrunk-style hook + 25-line override covered ~85-90% of the pain in Spike A.

## 2026-11-26 — Rewrite via generated override, not by rewriting the file (Spike B)
- Normalise with `docker compose config --format json`, emit override with `!reset` / `!override`.
- Why: original stays authoritative (relative build contexts, env_file keep working); compose itself resolves
  include/extends/anchors/profiles; resolved secrets are only read in memory, never written.
- Cost: needs Compose >= 2.24.

## 2026-11-26 — Shipping: local CLI, single Go binary (user approved)
- GitHub Releases + Homebrew tap (+ `go install`); no daemon, server, GUI or Docker image.
- Why: everything reconciles from registry + Docker labels; nothing long-running to drift. Tool needs host
  git worktrees and port probing, so a container image doesn't fit; worktrunk has hooks, not plugins.
- Name `worldtree`: no Homebrew formula/cask; 119 GitHub repos contain the word, none a dev CLI. Binary is
  never `wt` (worktrunk's).

## 2026-11-26 — Architecture choices that differ from the brief (see ARCHITECTURE.md)
- Docker CLI (`--format json`), not the Engine API: compose has no Engine API; CLI honours Docker contexts.
- JSON + flock registry, not SQLite: tiny data, no cgo, hand-repairable.
- Windows: best-effort (build + unit tests in CI). ASSUMED — user develops on Windows but did not confirm.
- Third-party compose files (AGPL/GPL) not committed; licence check before using them as testdata.

## 2026-11-26 — Day 2: compose rewrite rules (refines Spike B's rewrite.py)
- Synthetic `shape-*` fixtures instead of the real immich/mastodon/paperless files: licence still open.
  Real-file coverage is Spike B's; swap them in once the licence is decided.
- Ports rendered in long syntax under `!override`, and unpublished (ephemeral) ports are kept.
  rewrite.py dropped them: `!override` replaces the whole list.
- Binds outside the project: writable dirs are remapped under `.worldtree/binds/` (start empty);
  **read-only binds and writable file binds are left shared** with a finding. Remapping a config file or
  cert dir would break the app (a missing source becomes an empty dir). rewrite.py remapped everything.
- Volumes/networks with an explicit `name:` are renamed to `<world project>_<key>`: otherwise every world
  shares them. Detected as `name != <config project>_<key>`.
- `network_mode: container:<x>` is an error (joins a container outside the world); `pid/ipc: host`,
  external_links, `volumes_from: container:` and the Docker socket are warnings.
- Override sets top-level `name:` to the world project, so it is self-contained even without `-p`.
- Lease keys are `service/host_ip/target/proto[#n]`, not list positions, so reordering ports keeps leases.
- `render` exits 1 when any finding is an error, so scripts and agents notice.

## 2026-11-27 — Day 3: registry and port allocation
- Registry at `$WORLDTREE_HOME`, else `~/.local/state/worldtree` (XDG), `~/Library/Application Support/worldtree`,
  `%LocalAppData%\worldtree`. One `registry.json`, plus a separate `registry.lock`: locking the data file itself
  would break on rename.
- Lock is non-blocking flock/LockFileEx polled up to 30 s, so a stuck holder gives a clear error, not a hang.
  The OS drops it on kill -9 (tested).
- A corrupt or newer-schema registry is refused, never overwritten.
- Leases are per port number (TCP and UDP together) and keyed per world by the compose port key. Re-leasing keeps
  existing ports *without re-probing them*, because the world's own containers hold them. Keys no longer requested
  are released.
- Probe: TCP + UDP bind on 127.0.0.1, ::1, 0.0.0.0, ::. A missing address family (no IPv6) is skipped; any other
  bind error, including Windows' excluded port ranges (WSAEACCES), counts as busy.
- Search starts at an FNV hash of the world id within 20000–29999. A recreated world tends to get its old block
  back, and worlds start far apart. That is the useful part of worktrunk's hash_port, without its collisions.
- `render` now asks the real allocator as a dry run (unlocked snapshot, nothing saved); `--port-base` bypasses it.
- Known gap: a port can be taken by another program between leasing and `compose up` (TOCTOU). `up` will surface
  compose's bind error and re-lease on retry (day 8 reconcile), rather than try to hold sockets open.

## 2026-11-27 — Licence: Apache-2.0 (user choice)
- `LICENSE` is the verbatim text from apache.org; copyright holder "The WorldTree Authors".
- Versus MIT it adds an explicit patent grant. Still open: whether the AGPL/GPL
  compose files from Spike B may be committed as testdata (they are not, today).

## 2026-11-27 — World environment lives in `.worldtree/env`, not `.env.worldtree` (Day 6)
- The brief named `<dir>/.env.worldtree`; that file would show as untracked in every user repo. `.worldtree/`
  already ignores itself and is deleted by `down`, so the env file goes there (mode 0600: it holds the
  Postgres password). `worldtree env` prints it as dotenv, sh or PowerShell.
- Spring Boot binds `SPRING_*` names only from real environment variables, so the shell formats are the
  supported way to feed a host-run Spring app; dotenv suits direnv/compose-style loaders.
- Detection is by image name (postgres/postgis/pgvector, redis/valkey/keydb) plus a published standard port.

## 2026-11-30 — Re-lease ports taken by other processes (Day 8)
- On `up`, a leased port that is busy and not published by the world's own running containers is released
  and re-leased (logged). Before, every re-run of `up` failed on it.
- "Free" has one definition: the allocator's probe (`ports.Free`, 4 addresses) is used both for this check
  and for picking, so they cannot disagree.
- Own ports = the `HostConfig.PortBindings` of the world's containers in state running, restarting, paused
  or created (via `docker inspect`), not `docker ps` output: after `up` is killed mid-start the daemon keeps
  starting containers, so a port can be bound before `docker ps` lists it (seen on Linux CI). Exited
  containers do not count, so a port stolen while the stack was stopped is still moved.
- Accepted edge: a crash between create and start *plus* another process taking that exact port makes
  `up` keep it and fail until `worldtree down && worldtree up`.
- Cost: a world whose port moved gets a new port for that service; `worldtree env` reflects it.

## 2026-12-01 — `gc` (Day 9)
- Orphan = (lock free) and one of: dir gone; phase `removing`; phase `creating` and never ready; labelled
  resources this registry has no record of; resources whose registry dir no longer exists; leases of no world.
  Differs from ARCHITECTURE's "creating past a timeout with no running containers": the world lock already
  says whether an `up` is running (the OS drops it on kill -9), and after kill -9 containers *are* running.
- New `ReadyAt` in the registry (kept across `Put`): `up` sets phase `creating` on every run, so a ready world
  whose re-`up` failed looked like a crashed first `up`. A world that was ready once is never gc'd while
  its dir exists: it may hold the agent's data.
- New label `dev.worldtree.home="<random registry id> <registry dir>"` on every resource and the cleanup
  container. The id (16 hex, `registry.id`, made once per registry dir) tells apart registries with the
  same path on one shared daemon (Docker Desktop with several WSL distros); the dir is for messages. Without it a
  `gc` with one WORLDTREE_HOME (a test run) would delete the worlds of another (the user's). Resources of
  another existing registry are reported and left alone; so are resources with no home label (made before
  it) whose world id this registry does not know. Unlabelled resources of a world this registry *does*
  know are removed with it: the id is the hash of a dir this registry recorded, and before the label
  existed there was no way to make them under another registry without sharing that dir (unsupported).
  Cross-registry removal is not coordinated: each registry has its own locks, by design (a test home
  must never block or see the user's).
- Resources of a registry dir that does not exist on this machine are reported, not removed: a Docker
  daemon can be shared (Docker Desktop with several WSL distros, a remote context), so a missing path is no
  proof the registry is gone. (First version removed them as "deleted registry".)
- World ids read from Docker labels are used only if they are plain [a-z0-9] (no separators, no dots): they name
  lock files.
- Known and accepted: a world left in `creating` by a failed re-`up` of a build older than `ReadyAt`
  (none was released), or rewritten by such a build, looks never-ready. gc lists it before removing;
  `--yes` is the user's call.
  A world id with resources of two registries (the same dir used with both) is skipped entirely: compose
  down goes by project name, which is the same in both. Checked again under the lock; the label sweep of
  an unregistered world is filtered by its home too. Explicit `down <dir>` is unchanged (it targets a dir).
  The gc label sweep reads each resource's home label in the listing it removes from, so it never removes
  another registry's resource; resources with no home label count as a registered world's own (they
  predate the label). Left open: `compose down -p` of a registered orphan goes by project name, so an `up`
  of the same dir under a second registry starting in the same instant could lose resources. Same dir
  under two registries is unsupported and enforced: `up` refuses a dir whose world has resources labelled
  by another registry, and gc skips it whenever it can see it. What is left is two *first* `up`s of one
  dir under two registries at the same instant (no shared lock, by design).
- A registry record from before `ReadyAt` with phase `ready` gets `ReadyAt = UpdatedAt` on its next `Put`.
- Windows: worldtree puts itself into the kill-on-close job, so docker and compose inherit it at creation
  (assigning each child after `Start` left a window in which the compose plugin could escape).
- `gc` re-checks each orphan under its world lock (taken without waiting) before removing it, so an `up` or
  `down` that starts after the scan wins. Dry run unless `--yes`.
- `docker compose` is tied to the worldtree process (Linux `Pdeathsig`, Windows job object with
  kill-on-close): after kill -9 of worldtree, compose stopped, so it cannot recreate containers after `gc`.
  macOS has no equivalent: documented, re-run `gc` once compose is done.

## 2026-12-01 — `doctor` (Day 10)
- New dependency `github.com/jackc/pgx/v5` (MIT) for the Postgres sentinel, as planned. Redis uses a
  100-line RESP2 client (`internal/resp`), no dependency.
- Plain `doctor` is read-only (ports, volumes); `--prove` adds the sentinels, which write into the
  worlds' databases. The sentinel is a table `worldtree_doctor_<token>` holding the token (another world
  looks for that table), dropped afterwards; in Redis a key `worldtree:doctor:<token>` with a 10-minute TTL.
- Checked worlds: this registry's, phase `ready`, dir present, at least one running container, lock
  free. Others are listed as skipped, not failed: a stopped world is not a leak.
- Ports: a leased port fails if no running container publishes it, if any container that is not this
  world's publishes it (all containers on the daemon are inspected, read-only), if it is leased to another
  world, or if a TCP connect to it fails. UDP is not probed.
- "Already reported as shared" is matched by (compose service, mount target), not by source path:
  `compose.Plan.Shared` lists the mounts behind the external-volume, system-bind, docker-socket,
  shared-readonly-bind and shared-file-bind findings. Docker reports bind sources in its own form
  (Docker Desktop rewrites Windows paths), so comparing with compose's paths would be fragile. A shared
  source passes only if every world mounting it reported it. Not covered: `volumes_from: container:x`
  (warned about at `up`; its mounts carry x's targets, so doctor flags them if two worlds share them).
- Connection settings come from re-analysing the compose project plus the registry's leases (the same
  `envfile.Build` that wrote `.worldtree/env`), not from reading that file.
- After review (PR #10): doctor holds the world locks of the worlds it checks until sentinel cleanup and
  re-reads registry and containers under them; a lease passes only with a publication of this world for
  the lease's protocol, container port and host address; a shared exception must match the live mount
  (kind, external volume name, read-only); `--prove` never connects to a world whose ports check
  failed (its port may lead to another listener: the Postgres password); `proved` in the JSON means at
  least one pair was compared (`prove_requested` is the flag); a miss counts only if the token is still
  readable in its own world; every sentinel operation has its own 15 s budget; the Postgres sentinel is
  created in one transaction. The RESP client caps reply lines at 4 KiB and bulk bodies at 64 KiB,
  honours cancellation, and refuses further use of a connection after a failed exchange.
- Second review: a lease's publication must come from the lease's compose service; `--prove` connects
  only to a host:port the ports check dialled successfully; `envfile` maps a `::`-only publication to
  `::1` (it said 127.0.0.1, which doctor did not verify). Doctor assumes a local daemon: with a remote
  Docker context, loopback on this machine is not where the worlds' ports are (as for `up`/`env`).
  Left as is: bind exemptions do not compare sources (Docker Desktop rewrites them); a killed doctor can
  leave a Postgres sentinel table (README); locks are held for the whole run, which is bounded.
- Not done: forcing TLS (`sslmode`) on the Postgres proof connection. The official image has no TLS, the
  port is the world's own (checked first), usually on loopback, and the password is the dev password
  that `.worldtree/env` already holds in clear.
- Doctor lives in `internal/world` (like gc) rather than `internal/doctor`: it needs `Analyse` and the
  docker wrapper, and the integration tests stay in one package.

## 2026-12-02 — `worldtree init` (Day 11)
- Checked against worktrunk docs (v0.83.0, worktrunk.dev/hook): `pre-start` runs blocking in the new
  worktree after `wt switch -c`; `pre-remove` runs blocking in the worktree before `wt remove` deletes it;
  `pre-*` failures abort the operation. So `init` writes the string form `pre-start = "worldtree up"`,
  `pre-remove = "worldtree down"`.
- Written to `.config/wt.toml` at the git top level (worktrunk's project config), not the user config:
  committed with the repo, so every clone and agent gets it. worktrunk asks to approve project hooks once.
- Text edit, no TOML library: the two keys go before the first table so they stay top-level; line
  endings and everything else are kept. A hook already defined with another command (string, table or
  pipeline) is an error with a pipeline example, not a merge: ordering someone's hooks is their call.
  Re-running is a no-op.

## 2026-12-03 — Release (Day 13)
- GoReleaser v2.20.3, run with `go run` (pinned, nothing installed); `release --snapshot` runs in CI on every
  PR, the real release on a `v*` tag. Targets: linux/darwin/windows x amd64/arm64, tar.gz (zip on Windows),
  `checksums.txt` (sha256). Same ldflags as the Makefile.
- Homebrew via `homebrew_casks` (GoReleaser deprecated `brews` for prebuilt binaries) in `iam-mkd/homebrew-tap`;
  `brew install iam-mkd/tap/worldtree`. Binary is not notarized, so a postflight step strips quarantine; it
  is guarded because the cask also installs on Linux, which has no xattr. Prereleases skip the tap.
- `go install` binaries get no ldflags: `version` falls back to the module version and VCS revision Go embeds.
  `go install ...@latest` fails through the module proxy until the first tag exists.
- The release job refuses a tag whose commit is not on `main` (reviewed PRs only) and runs one at a time
  (`concurrency: release`, `queue: max` so no pending tag is dropped), since it writes to this repo and the tap. That check lives in the tagged revision,
  so it only helps when the tagger is trusted: a tag ruleset limiting `v*` creation to the owner is required
  before the first release (ruleset "release tags", active since 2026-12-03; admins bypass).

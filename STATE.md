# STATE — WorldTree

## Approved / decided (details in DECISIONS.md)
- Spikes A and B done (Windows 11 + Docker Desktop). Reports: `spikes/a/REPORT.md`, `spikes/b/REPORT.md`.
- Scope narrowed: plug into worktrunk hooks; no worktree manager; no DB cloning/slicing in MVP.
- Rewrite = generated compose override (`!reset`/`!override`) from `docker compose config` JSON.
- Shipping: local CLI, single Go binary, GitHub Releases + Homebrew tap. Name `worldtree` is free on Homebrew.
- `ARCHITECTURE.md` + `PLAN.md` approved 2026-11-26 (incl. Windows = best-effort CI build + unit tests).
- Go 1.27.4 installed (official MSI, checksum verified). Lint = gofmt + go vet + staticcheck v0.8.2
  (not golangci-lint: prebuilt binaries lag new Go versions).

## Progress (PLAN.md)
- Day 1 (scaffold, cobra, `worldtree version`, Makefile, CI on 3 OSes, testdata) — merged (PR #1).
- Day 2 (`internal/compose`: plan + render + golden tests + real-compose acceptance test; `worldtree render`)
  — merged (PR #2).
- Day 3 (`internal/registry` JSON + flock + atomic write; `internal/ports` 4-address TCP/UDP probe + hashed-start
  allocator; `render` uses it as a dry run) — merged (PR #3).
- Day 4 (`up`; per-world lock; compose-go .env parsing; files resolved once; README; Apache-2.0) — merged (PR #4).
- Day 5 (`down` + `ps`; cleanup-container safety) — merged (PR #5).
- Day 6 (`.worldtree/env` + `worldtree env`; collision-free port keys; robust dotenv quoting) — merged (PR #6).
- Day 7 (real-Docker integration tests + ubuntu CI job; Linux fallback proven in CI) — merged (PR #7).
- Day 8 (reconcile: crash hook after each `up` step, re-run converges with same ports; stolen leased port is
  re-leased; integration: killed mid-`compose up` re-run is 3/3 ready, stolen app port moves) — merged (PR #8).
- Day 9 (`gc`: registry x labels x filesystem; `ReadyAt`; `dev.worldtree.home` label; compose tied to the
  worldtree process; kill -9 and rm -rf integration tests) — merged (PR #9, 2026-12-01).
- Day 10 (`doctor [--prove] [--json]`: ports, volumes/binds, Postgres sentinel via pgx, Redis via own RESP
  client; `compose.Plan.Shared`) — merged (PR #10, 2026-12-01). Left open: sslmode thread (no TLS in image).
- Day 11 (`worldtree init`: worktrunk `pre-start`/`pre-remove` in `.config/wt.toml`) — branch `day-11-init`.

## Workflow
- Repo: https://github.com/iam-mkd/WorldTree (public). Every change on a branch + PR; never push to `main`.

## Next
- Day 11: finish `init`, end-to-end with real worktrunk (install needs approval), PR.
- Day 12: unsupported-feature UX.

## Open questions
- Licence decided: Apache-2.0 (2026-11-27). Still open: may AGPL/GPL compose files be committed as testdata?
- Unverified on macOS and with real worktrunk. Day 2 ran on Linux (cloud container: Compose v5.7.1, no Docker daemon,
  so only `compose config` was exercised; containers were not started).

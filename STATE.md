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
- Days 1–9 merged (PRs #1–#9): scaffold+CI; compose plan/render; registry+ports; `up`; `down`/`ps`;
  `.worldtree/env`; real-Docker integration + ubuntu CI; reconcile after crash; `gc` (kill -9, rm -rf).
- Day 10 (`doctor [--prove] [--json]`: ports, volumes/binds, Postgres sentinel via pgx, Redis via own RESP
  client; `compose.Plan.Shared`) — merged (PR #10, 2026-12-01). Left open: sslmode thread (no TLS in image).
- Day 11 (`worldtree init`: worktrunk `pre-start`/`pre-remove` in `.config/wt.toml`; e2e with worktrunk v0.83.0
  on Windows passes: `wt switch -c` x2 → ready worlds, `doctor --prove` ok, `wt remove` tears down) — merged (PR #11).
- Day 12 (each error/warning carries a fix; `up` shows warnings too; profile-only refusals say so; README
  "What worldtree refuses" + test that every code has a fix and a README row; subnet remap stretch cut) — merged (PR #12).
- Day 13 (goreleaser: 6 targets, checksums, Homebrew cask; `release.yml` on `v*` tags) — merged (PR #13).

## Workflow
- Repo: https://github.com/iam-mkd/WorldTree (public). Every change on a branch + PR; never push to `main`.

## Next
- v0.1.0-rc.1 released 2026-12-03 (prerelease): 6 archives + checksums; Windows
  asset checksum OK, reports `0.1.0-rc.1 (17d7954)`; tap skipped as designed (first tap push = v0.1.0).
- Release setup 2026-12-03: tap iam-mkd/homebrew-tap; secret `HOMEBREW_TAP_TOKEN` (PAT, tap contents r/w);
  tag ruleset "release tags" (id 28660924): `v*` create/update/delete owner-only.
- Day 14 (branch `day-14-readme-demo`): `scripts/demo.sh` (2 copies of spring-notes -> up x2, ps, env,
  doctor --prove, down; trap cleans up) + README (v0.1.0 install first, "See it work" quickstart, roadmap).
  README restyled (centred header, badges, Features, `docs/demo.gif` from a recorded real run: rendered with
  Pillow from timestamped output, no screen recorder installed). Unit tests + lint pass.
  demo.sh passed on Windows + Docker 29.9.2 (doctor --prove ok, zero labelled leftovers). Left: merge PR,
  tag v0.1.0 (needs user OK), then `go install ...@latest` + `brew install iam-mkd/tap/worldtree` on macOS.

## Open questions
- Licence decided: Apache-2.0 (2026-11-27). Still open: may AGPL/GPL compose files be committed as testdata?
- Unverified on macOS; worktrunk verified on Windows only. Day 2 Linux run exercised `compose config` only (no daemon).

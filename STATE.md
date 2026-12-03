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
- Day 13 (`.goreleaser.yaml`: 6 targets, archives, sha256 checksums, Homebrew cask; `release.yml` on `v*` tags;
  CI `release-snapshot` job; `version` falls back to Go build info for `go install`) — PR open. Snapshot
  verified locally on Windows (all 6 archives + cask). Cask never installed (no brew here).

## Workflow
- Repo: https://github.com/iam-mkd/WorldTree (public). Every change on a branch + PR; never push to `main`.

## Next
- Day 13 merged (PR #13). v0.1.0-rc.1 released 2026-12-03 (prerelease): 6 archives + checksums; Windows
  asset checksum OK, reports `0.1.0-rc.1 (17d7954)`; tap skipped as designed (first tap push = v0.1.0).
- Release setup done 2026-12-03: tap repo iam-mkd/homebrew-tap (public, README on `main`); secret
  `HOMEBREW_TAP_TOKEN` (fine-grained PAT, contents r/w on the tap only) set on WorldTree.
- Done 2026-12-03: tag ruleset "release tags" (id 28660924, active): `v*` create/update/delete blocked
  except repo admins (owner).
- Day 14 (branch `day-14-readme-demo`): `scripts/demo.sh` (2 copies of spring-notes -> up x2, ps, env,
  doctor --prove, down; trap cleans up) + README (v0.1.0 install first, "See it work" quickstart, roadmap).
  Comparison table + security section already existed (kept). Unit tests + lint pass.
  Left: run demo.sh on real Docker (Docker Desktop engine would not start 2026-12-03), open PR, merge,
  tag v0.1.0 (needs user OK), then `go install ...@latest` + `brew install iam-mkd/tap/worldtree` on macOS.

## Open questions
- Licence decided: Apache-2.0 (2026-11-27). Still open: may AGPL/GPL compose files be committed as testdata?
- Unverified on macOS; worktrunk verified on Windows only. Day 2 Linux run exercised `compose config` only (no daemon).

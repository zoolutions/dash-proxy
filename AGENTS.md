# dash-proxy

**dash-proxy** (`zoolutions/dash-proxy`). Started as a fork of [basecamp/kamal-proxy](https://github.com/basecamp/kamal-proxy); the break is now clean — no upstream remote, no sync branch, their code arrives only by deliberate cherry-pick if ever. Carries the cert features they don't ship: SAN certificate batching and wildcard certs via DNS-01. Published as `ghcr.io/zoolutions/dash-proxy`; the Go module, binary, RPC service, socket, and image title label all stay `kamal-proxy` on purpose until the server-artifact rename ships a migration bridge. Consumed by the `dash` gem in `../kamal`.

Project instructions for every agent: Claude Code (`CLAUDE.md` imports this file), Grok, Cursor,
Copilot, Codex read it directly. Claude-only material (commands, settings) lives in `.claude/`.

## Tech Stack

- **Go**: version from `go.mod` (tracks upstream's toolchain bumps)
- **RPC**: net/rpc over a unix socket (`kamal-proxy.sock`) between CLI and server
- **Certs**: autocert + go-acme/lego (SAN batching, DNS-01 wildcard providers)
- **Image**: multi-arch (amd64+arm64) via buildx, published by CI on tag push

## Critical Rules

### Never Do

1. **NO renaming of the Go module path or the RPC service name** — the RPC name `kamal-proxy` is registered once in `internal/server/commands.go` and dialed by 9 client call sites; it is internal, spoken over a unix socket inside one container, and renaming it buys nothing. The module path `github.com/basecamp/kamal-proxy` is likewise deferred. Both have their own follow-up issue. The **binary, socket, image label, user and data directory DID move to `dash-proxy`** in stage 3c (zoolutions/dash#124) — do not "fix" those back
2. **NO upstream syncs** — the fork network is left and the `upstream` remote removed; `main` is this repo's only long-lived branch and everything lands there via PR
3. **NO suffix tags** like `v1.0.0-rc1` — the gem compares the image tag with `Gem::Version`, which reads a hyphen suffix as a prerelease sorting *below* the release it names
4. **NO publishing without the `org.opencontainers.image.title=kamal-proxy` label** — the dash gem prunes proxy images by it (set in `docker-publish.yml`); it stays `kamal-proxy` until the server-artifact rename ships a bridge
5. **NO pointing deploys at `:latest`** — kamal parses the image tag as a version; non-numeric tags crash the check
6. **NO `git push --tags`** — single-tag pushes only (`git push origin tag v1.0.0.0`)

### Always Do

1. **Four-segment tags** `vX.Y.Z.N` (e.g. `v1.0.0.0`) — the shape is unchanged, the meaning is not: all four segments are ours to choose. They used to be `<upstream-base>.<counter>`, derived from whatever basecamp had tagged; we own dash-proxy now, so the number reflects what shipped here
2. **Release via `bin/release`** — works out the next tag, validates the grammar, runs `gofmt`/`make test`, tags, pushes, and publishes the GitHub Release with generated notes; CI builds and publishes the image. Its grammar and `docker-publish.yml`'s tag filter must stay in step, or a tag pushes and nothing builds
3. **`go mod tidy` after merging main into cert branches** — take main's dep graph, keep lego
4. **`make test` + `gofmt -l` clean before pushing** — CI enforces formatting

## Commands

```bash
make build                                  # Build bin/kamal-proxy
make test                                   # go test ./...
make docker                                 # Local image build (smoke test)
bin/release                                 # Bump the 4th segment, tag, push, publish the release
bin/release minor --dry-run                 # Show the plan for any bump, publish nothing
bin/release list                            # Current version, next versions, tags with no release
bin/release backfill                        # Create GitHub Releases for tags that never got one
docker buildx imagetools inspect ghcr.io/zoolutions/dash-proxy:v1.0.0.0   # Verify multi-arch
```

Command output is condensed by rtk (PreToolUse hook) — `go`, `make`, `git`, `gh` and
`golangci-lint` are rewritten automatically; there is no `.rtk/filters.toml` here, every command
this repo runs is already terse or already condensed by rtk's built-in support. Write commands in
hook-rewritable shapes: no `for`/subshell wrappers, no `| head` on rtk-handled commands.

## Workflow

Facts the `flow` skills act on.

- **Verify:** `gofmt -l internal/ cmd/` (must print nothing) · `make build` · `make test` · `make lint` (install the golangci-lint version `ci.yml` pins, which `internal/toolchain/pins_test.go` keeps equal to this line: `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.11.3`) · `go test -race ./...` when `Router`, `LoadBalancer` or `PauseController` changed
- **Specs:** fast loop `go test ./internal/server -run <Name>`; full suite `make test` (no Docker, no network); two worktrees at once: yes; Takt jobs (`takt.yml`, image `.devcontainer/`, pinned to `go.mod` and `ci.yml` by `internal/toolchain/pins_test.go`) `takt run test`, `takt run lint`, `takt run verify`
- **CI:** required `build` and `GitHub Actions audit` (ruleset); `ci.yml` jobs `lint-actions` (actionlint, zizmor) and `build` (build, test, lint); `security.yml` runs on schedule or manual dispatch, not on PRs; full suite on the PR; failure report none
- **Review bot:** cubic (gitar-bot also comments)
- **Merge:** squash — `gh pr merge <PR> --squash --delete-branch` (no merge queue; ruleset needs linear history and resolved threads)
- **PR contract:** `## Summary` and `## Test plan`; exactly one `type` and at least one `area` label via `--label` (`bin/labels infer <paths>`, never `status`); screenshots only for `internal/pages/*.html`
- **Conflicts:** merge `main` forward, never rebase a published branch; `go.mod` — union of requires, main's toolchain and versions, keep `go-acme/lego/v4`, then `go mod tidy`; never hand-merge `go.sum`
- **Worktree setup:** none
- **Release:** `bin/release` tags `vX.Y.Z.N` and publishes the GitHub Release, CI builds the image (Release & image above); an agent never runs it unsupervised; changelog none (generated release notes)
- **Main health:** `gh run list --branch main --workflow ci.yml --limit 1 --json conclusion --jq '.[0].conclusion'`
- **Upstream:** libraries we own `zoolutions/*` (the `dash` gem in `../kamal`); scrub none
- **Bench:** `make bench` (`/perf` compares against `main`)

## Architecture

```
Layer 3: cmd/kamal-proxy           (main entry point)
Layer 2: internal/cmd              (cobra CLI; RPC client for deploy/remove/...)
Layer 1: internal/server           (Router, Service, LoadBalancer, cert managers, RPC server)
Layer 0: unix socket + state files (~/.config/kamal-proxy, kamal-proxy.sock)
```

## The mental model

> The binary has no version command. The image tag IS the version — the `dash` gem docker-inspects the running container and compares the tag with `Gem::Version`. Ship behavior in the image, meaning in the tag.

## Branch map

**`main` is the only long-lived branch** (since the 2026-08 clean break — it carries what the
`dash` branch used to). New work branches off `main` and PRs back into `main`. The historical
feature branches (`san-certificate-batching`, `wildcard-certs`) are merged and dormant;
`feat/loadbalancing` is superseded (upstream absorbed multi-target LB natively) and a candidate
for deletion.

## Release & image

Tag push (`vX.Y.Z.N`) → `.github/workflows/docker-publish.yml` → multi-arch build → `ghcr.io/zoolutions/dash-proxy:vX.Y.Z.N` + `:latest`. `GITHUB_TOKEN` authenticates; the ghcr package must stay PUBLIC (dash deploys and integration tests pull anonymously). The dash gem's `MINIMUM_VERSION` must always name a published tag — release here FIRST, then the gem. The old `ghcr.io/zoolutions/kamal-proxy` package stays published untouched — released gem versions still pull it.

## Go Conventions

- Files stay under 800 lines; `san_cert_manager.go` and `router_test.go` are already over it — split before adding. One concern per file (`san_cert_manager.go` / `_issuance.go` / `_dynamic.go` / `_import.go`); fork-only additions keep their own files or packages (`internal/server/acme/`), not upstream-shaped ones like `cert.go`
- Wrap errors with `fmt.Errorf("...: %w", err)`; compare sentinels from `internal/server/errors.go` with `errors.Is` (the one string-match is `isChunkedEncodingError`). RPC handlers return plain `error` over gob, so add enough context server-side to read standalone. No naked returns, no `//nolint` to silence a real finding
- Every mutable field reachable from several goroutines (router targets, load balancer list, pause state) sits behind a `sync.Mutex`/`RWMutex` and is touched only through locked methods
- New RPC verb: `<Verb>Args` in `internal/server/commands.go`, register the handler, add `internal/cmd/<verb>.go`; follow `deploy.go`/`DeployArgs`
- Commit scope is the package or area (`san-cert`, `wildcard-certs`, `router`, `rpc`); branches `feature/`, `fix/`, `refactor/`, `ci/`, `chore/`
- `bin/labels` and `.github/LABELS.md` are the shared labels kit (canonical copy in docs-kit): never edit them here

## Testing Rules

- Table-driven tests (one `t.Run` per case) for more than two cases; `testify` `assert`, and `require` for setup. Reuse `testRouter(t)`, `testBackend(t, body, status)`, `testLoadBalancerWithHandlers(t, ...)`; `t.TempDir()` + `t.Cleanup`, never a manual `os.RemoveAll`
- Unit tests only in `make test`: `httptest.Server`/`NewRecorder` for backends and clients, ACME against `LetsEncryptStaging` or a mocked directory (the config defaults to production), no live DNS-01 providers, no Docker, no real RPC socket, no files outside `t.TempDir()`. Test `internal/cmd` flag validation (`preRun`) directly
- 80% coverage minimum; 100% for `router.go`, `load_balancer.go`, `san_cert_manager.go`, `san_cert_issuance.go` + `acme/` (the allowlist and rate limit stop unbounded SNI-driven issuance), and `commands.go`
- Fork-only code (SAN batching, wildcard certs) has no upstream test suite: it needs its own tests, including ACME failure, RPC dial failure and expired or missing cert paths

## Performance Rules

- A change to a hot path (`Router.ServeHTTP`/`serviceForRequest`, `Target.ServeHTTP`, `LoadBalancer`/`NewTargetList`, `SANCertManager.GetCertificate`) needs a same-machine `make bench` before and after (ns/op and allocs/op, and say whether the proxy or the network layer moved), with the numbers in the PR body. No claim of a speedup without them; if the path has no `Benchmark*` nearby, add one in the same package
- Never optimize a cold path (`internal/cmd` runs once per CLI call), never trade routing, cert or health-check correctness for speed, never gate CI on a bench threshold (`make bench` is not in `ci.yml`)
- Gem side (`../kamal`): no unnecessary shelling or SSHKit round-trips in `lib/kamal/` command construction

## Agents

Point Explore agents at one layer, not the tree: `internal/cmd` (cobra, one file per command), `internal/server` (router, service, load balancer, `*_middleware.go`, cert managers, `domain_issuer.go`/`domain_renewal.go`), `internal/server/acme` (DNS-01 providers). Use Plan before a cert/ACME feature. Never hand `bin/release` or a tag push to an agent unsupervised; the proxy image ships before the gem's `MINIMUM_VERSION` bump.

## Testing

- `make test` — full Go suite, no Docker needed
- `make docker && docker run --rm kamal-proxy kamal-proxy -h` — image smoke test
- CI (`ci.yml`): build + test + golangci-lint + actionlint/zizmor on `main`

## Labels

Every pull request carries exactly one `type` label and at least one `area` label from `.github/labels.yml`, never a `status` label. The issue's `type` and `area` labels (or a `docs/plans/*.md` plan's `Labels:` line) carry over to the PR; with neither, the type comes from the conventional-commit prefix and the areas from `bin/labels infer $(git diff --name-only origin/main...HEAD)`. Labels change in the manifest and reach GitHub with `bin/labels sync`, never through the UI. Rules: `.github/LABELS.md`.

## Slash Commands

The delivery skills (`/flow:lfg`, `/flow:plan`, `/flow:tdd`, `/flow:review-pr`, `/flow:finish-prs`, `/flow:github-review-*`, `/flow:follow-through`) come from the `flow` plugin (`.claude/settings.json`) and read **Workflow** below. Local commands:

| Command | Purpose |
|---------|---------|
| `/architect` | Coordinate work across the cmd → RPC → server layers |
| `/security` | Audit TLS/cert handling, request parsing, header forwarding, ACME, the unix socket |
| `/perf` | Baseline vs `main` in a worktree via `make bench` on the real hot paths |

## Screenshots on PRs and issues

CLI/server repo — no UI of its own. The exception is `internal/pages/*.html` (404/413/502/503/504),
the maintenance/error pages served to end users. A change to one of those files ships with
before/after pictures **on the PR**, attached from the terminal, never a local path or "available
on request":

```bash
gh pr create --attach './after.png#503 page restyled' --label <type> --label <area> --title … --body …   # picture in hand already
gh pr comment <n> --attach './after.png#503 page restyled' --body 'Before/after for the 503 page.'
gh pr comment <n> --attach ./before.png --attach ./after.png               # repeat the flag, up to 50 files
```

Quote the whole argument — `<file>#<alt text>` sets the alt text, and the alt text may contain
spaces. Attach at create time when the picture already exists; comment when it comes later (e.g.
after a verification run). No `--attach` flag means an old `gh`: `brew upgrade gh`. Capture with
`agent-browser screenshot <file>` and save under the scratchpad, never in the repo.

## More Documentation

- `ROADMAP.md` — proxy-side roadmap with code anchors (strategy + sequencing in ../kamal/ROADMAP.md)
- `.claude/commands/` — the local slash commands above
- Gem fork: `../kamal/CLAUDE.md` — gem-side contract and release ordering

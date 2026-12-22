# AGENTS.md

## Project overview

A Claude Code `PreToolUse` hook that guards `go` CLI commands using a positive-list approach: known safe commands
(`go test`, `go vet`, `go build`, `go list`, `go version`, `go env`) are auto-allowed, everything else defers to the
host's normal permission flow. Stdlib-only Go — no runtime dependencies.

## Architecture

- `cmd/go-guard/main.go` — hook entrypoint. Reads JSON from stdin (`tool_input.command`), writes JSON to stdout using
  the `hookSpecificOutput` format. Outputs nothing when the command contains no `go` invocation (so normal permission
  rules apply) or when the decision is `ask` on Codex. Always exits 0 for well-formed input.
- `internal/guard/guard.go` — decision logic. `EvaluateCommand(command)` returns `"allow"` or `"ask"`.
    - `splitCompound` splits on `&&`, `||`, `;`, `|`, quote-aware, and returns the separators (pipeline tails may be
      read-only filters).
    - `tokenize` mirrors Python's `shlex.split` for the supported subset.
    - `hasUnmodeledSyntax` rejects newlines, `(`/`)`, `{`/`}`, and a single `&` outside quotes; command substitution
      (`$(...)`, backticks) always asks.
    - Env-var prefixes are stripped before evaluation, but `PATH`, `LD_*`, `DYLD_*`, `GOFLAGS`, `GOTOOLCHAIN`, `CC`,
      `CXX`, cache/path vars, and shell startup vars are denied.
    - Redirects: only `2>&1`, `>/dev/null`, `2>/dev/null`, `> /dev/null` are safe; any token containing `>` or `<`
      otherwise asks (catches `1>`, `3>`, `>>`, `>&`, `<>`).
    - Go flags `-exec`, `-toolexec`, `-vettool`, `-overlay`, `-modfile`, `-pkgdir` are denied; `-o` must target the
      working tree; `go env -w`/`-u` are denied.
    - Pipeline filters consume stdin only, with a per-filter flag allowlist (`filterRules`).
- Design principle: **fail closed**. Unknown commands, parse errors, and unrecognized flags all return `"ask"`.

## Development

```sh
go test ./...                 # tests
go vet ./...
golangci-lint run ./... ./.dagger/modules/ci/...
dagger call ci test           # CI test job, locally
dagger call ci lint --default-branch main  # CI lint job (MegaLinter), locally
dagger check --generated=true # dagger codegen freshness
```

MegaLinter (`.mega-linter.yml`): GO_GOLANGCI_LINT, SPELL_CSPELL, COPYPASTE_JSCPD, JSON_JSONLINT, YAML_PRETTIER,
YAML_YAMLLINT. Native mode via pre-commit. Rules for golangci come from `.golangci.yml`; yamllint from `.yamllint`.

Fast local lint: `npx mega-linter-runner@beta --native --trust-repo-commands --env CLEAR_REPORT_FOLDER=true` (seconds;
the container image is amd64-only, so `dagger call ci lint` on arm64 runs under emulation and takes minutes). One-time
setup: `npx mega-linter-runner@beta --install-linters --release beta`.

### Workflow

- Run all checks before submitting changes.

## Code conventions

- Go 1.27+, stdlib only for runtime code (`cmd/go-guard`, `internal/guard`).
- No comments unless the "why" is non-obvious.
- After changing the dagger module (`.dagger/modules/ci/main.go`), run `dagger generate -y` and commit the regenerated
  files. CI fails on stale codegen.

## Security model

- **Positive-list only**: commands must be explicitly listed as safe to be auto-allowed.
- **Fail closed**: any parse error, unknown command, unsafe redirect, or command substitution returns `"ask"` (prompts
  the user).
- `go test`/`go build` execute build-time code by design; document that trust level in the README.
- The hook never outputs `allow` for a command it cannot fully parse.
- Env prefixes may not override binary/loader resolution (`PATH`, `LD_*`, `DYLD_*`, `CC`, `CXX`) or toolchain execution
  config (`GOFLAGS`, `GOTOOLCHAIN`).
- Exec-capable go flags (`-exec`, `-toolexec`, `-vettool`, `-overlay`) and persisting `go env -w`/`-u` always ask.

## Dependabot / lockfiles

- Workflow action deps are pinned by `.github/workflows/actions.lock` (regenerate: `gh actions-lock`).
- After a Dependabot gomod update to `.dagger/modules/ci`, run `go work sync` if the root `go.work.sum` is stale.
- The dagger engine `version:` input in the workflow is not Dependabot-tracked; sync manually with `dagger.io/dagger` in
  `.dagger/modules/ci/go.mod`.

## Dagger CI

`.dagger/modules/ci` is a dagger module (Go SDK) with `Test` (golang container, `go test ./...`) and `Lint` (MegaLinter
full flavor, diff mode vs default branch). GitHub Actions calls the module via dagger-for-github; the same functions run
locally, so CI is decoupled from GitHub. Workflow action refs are pinned by `.github/workflows/actions.lock`
(`gh actions-lock`).

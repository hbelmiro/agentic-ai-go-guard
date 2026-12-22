# agentic-ai-go-guard

[![CI](https://github.com/hbelmiro/agentic-ai-go-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/hbelmiro/agentic-ai-go-guard/actions/workflows/ci.yml)

A [Claude Code](https://docs.anthropic.com/en/docs/claude-code) and Codex hook that auto-allows recognized safe `go`
commands. Claude Code prompts for every other command; Codex defers other approval requests to its normal flow.

## The problem

When using AI coding agents, `go test` runs constantly -- often with an env-var prefix and a pipe:

```sh
KUBUILDER_ASSETS="$HOME/Library/Application Support/io.kubebuilder.envtest/k8s/1.34.0-darwin-arm64" go test ./... -count=1 -run 'TestA|TestB' -v 2>&1 | tail -8
```

But you can't allowlist `go` broadly: `go run` executes arbitrary code, `go generate` runs directives from your source,
and `go get`/`go install` fetch and build remote code.

## How it works

This hook uses a **positive-list** approach:

- **Safe commands** (`go test`, `go vet`, `go build`, `go list`, `go version`, `go env`) are **auto-allowed** -- no
  permission prompt
- **Everything else** (`go run`, `go generate`, `go get`, `go install`, ...) triggers the **normal permission prompt**
  so you can approve or deny case-by-case
- **Fail closed** -- unknown commands, parse errors, unsafe redirects, and command substitution all prompt for
  permission

```
go test ./...                                --> auto-allowed
FOO=bar go test ./... -run TestX -v          --> auto-allowed
go test ./... 2>&1 | tail -8                 --> auto-allowed
go run ./cmd/server                          --> prompts you
go get example.com/pkg                       --> prompts you
```

### Details

- **Env-var prefixes** (`VAR=value` before the command) are allowed, except `PATH`, `SHELL`, `BASH_ENV`, `ENV`, `CC`,
  `CXX`, `GOFLAGS`, `GOTOOLCHAIN`, `GOCACHE`, `GOMODCACHE`, `GOPATH`, `LD_*`, and `DYLD_*` -- overriding binary or
  loader resolution, or toolchain behavior, prompts.
- **Pipelines**: the tail of a pipeline may be a read-only filter (`tail`, `head`, `wc`, `cat`, `grep`, `sort`, `uniq`)
  with a small flag set, consuming stdin only. Anything else -- `tee`, `sed -i`, `xargs`, filter flags like `sort -o` or
  `grep -f` -- prompts.
- **Redirections**: only `2>&1`, `>/dev/null`, `2>/dev/null`, and `> /dev/null` are allowed. Any other redirect
  (including `1>file`, `3>file`, `>>file`, `>&file`) or stdin redirect prompts.
- **Go flags**: `-exec`, `-toolexec`, `-vettool`, `-overlay`, `-modfile`, and `-pkgdir` prompt (they run external code),
  and `-o` must target the working tree. `go env -w`/`go env -u` prompt (they persist global toolchain config).
- **Compound commands** (`&&`, `||`, `;`, `|`): each part is evaluated independently. If **any** part is not safe, the
  entire command prompts.
- **Unmodeled shell syntax** -- command substitution (`$(...)`, backticks), newlines, a single `&`, subshell
  parentheses, braces -- always prompts.
- **No `go` at all**: the hook outputs no decision, so Claude Code's normal permission rules (including your own
  allowlists) apply unchanged.

## Installation

### 1. Clone and build

```sh
git clone https://github.com/hbelmiro/agentic-ai-go-guard.git
cd agentic-ai-go-guard
go build -o /usr/local/bin/go-guard ./cmd/go-guard
```

No runtime dependencies -- stdlib only, single static binary.

### 2. Configure Claude Code

Add the hook to your Claude Code settings:

- **Global** (all projects): `~/.claude/settings.json`
- **Project-level** (single repo): `.claude/settings.json`

See [`settings.json.example`](settings.json.example). Replace the path with wherever you installed the binary.

The matcher is `Bash` (not `Bash(go *)`) because env-var-prefixed commands don't match prefix matchers. Commands with no
`go` invocation get no decision from the hook, so they follow your normal permission flow.

### 3. Configure Codex

Copy [`codex-hooks.json.example`](codex-hooks.json.example) to one of Codex's hook locations:

- **Global** (all projects): `~/.codex/hooks.json`
- **Project-level** (single repo): `.codex/hooks.json`

Replace `/absolute/path/to/go-guard` with the binary's absolute path. Codex runs the hook for Bash approval requests. It
auto-allows an approval only when the command is a recognized safe `go` command. For every other request, it makes no
decision and Codex shows its normal approval prompt.

Codex requires review and trust for non-managed hooks. Run `/hooks` in Codex to review and trust the configured hook.

## Allowed commands

| Command      | Notes                                                    |
|--------------|----------------------------------------------------------|
| `go test`    | any flags/args                                           |
| `go vet`     | any flags/args                                           |
| `go build`   | any flags/args (writes only build cache and `-o` target) |
| `go list`    | any flags/args                                           |
| `go version` | any flags/args                                           |
| `go env`     | any flags/args                                           |

`go test` and `go build` can execute code under test or via build-time hooks -- the same trust level as running your own
test suite. If that's too much, fork and trim the list.

## How hooks work

This is a Claude Code [PreToolUse hook](https://code.claude.com/docs/en/hooks). When Claude tries to run a Bash command:

1. The hook receives the command as JSON on stdin
2. It evaluates whether the command is safe
3. It outputs a JSON decision using the [`hookSpecificOutput` format](https://code.claude.com/docs/en/hooks) -- or
   nothing, when the command involves no `go` invocation
4. Claude Code either auto-allows or shows the normal permission prompt

The hook only runs when **Claude** uses a command -- it does not affect commands you run directly in your terminal.

## Logging

The hook logs decisions to `~/.agentic-ai-go-guard/logs/go_guard.log`.

The `--log-level` flag is required and accepts: `debug`, `info`, `warning`, `error`, `critical`.

## Development

### Setup

```sh
go build ./...
```

### Running checks

CI runs through a [Dagger](https://dagger.io) module (`.dagger/modules/ci`), so the same pipeline runs locally and on
any CI provider:

```sh
dagger call ci test                       # go test ./...
dagger call ci lint --default-branch main # MegaLinter (diff mode)
dagger check --generated=true             # dagger codegen freshness
```

Local equivalents:

```sh
go test ./...
go vet ./...
golangci-lint run ./... ./.dagger/modules/ci/...
```

MegaLinter also runs natively on the host (seconds instead of minutes -- the container image is amd64-only and slow
under arm64 emulation):

```sh
npx mega-linter-runner@beta --native --trust-repo-commands --env CLEAR_REPORT_FOLDER=true
```

Dependabot updates are grouped by ecosystem (gomod for the root module and the dagger module, github-actions) and
auto-merge once checks pass via [dependabot-automerge](https://github.com/hbelmiro/dependabot-automerge). Workflow
action dependencies are pinned by the lockfile at `.github/workflows/actions.lock`
([workflow dependency lockfiles](https://docs.github.com/en/actions/concepts/security/workflow-dependency-lockfiles));
regenerate with `gh actions-lock`.

Notes:

- After a Dependabot gomod update to the dagger module, run `go work sync` locally if the root `go.work.sum` is stale
  (CI `go test` runs in workspace mode).
- The dagger engine version in `.github/workflows/ci.yml` (`version:` input) is not tracked by Dependabot or the
  lockfile; keep it in sync with `dagger.io/dagger` in `.dagger/modules/ci/go.mod` manually.

## License

[Apache License 2.0](LICENSE)

## Sponsor

If you find this useful, consider [sponsoring](https://github.com/sponsors/hbelmiro).

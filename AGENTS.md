# Slate - AI Agent Context

For the user-facing surface (commands, flags, `slate.yml` shape, scaffolds, global config) read **`README.md`** first. This file covers internals, design decisions, and roadmap that aren't appropriate in the README.

## Overview

Slate is a CLI tool for creating isolated, ephemeral dev workspaces using Docker containers and git worktrees.

**Primary motivation:** blast-radius reduction against supply-chain attacks. All package installs (composer, npm, pip, bundle) and code execution run inside containers with no access to the host's `~/.ssh`, cloud credentials, browser password stores, etc.

**Stack:** Go (cobra for CLI, `embed` for scaffolds, lipgloss for table output), Docker Compose for orchestration, Caddy (containerised) for HTTPS proxy.

**Repo:** `github.com/devtime-ltd/slate`

## Architecture

```
slate (Go binary)
├── cmd/              Cobra commands (one file per command)
├── internal/
│   ├── config/       Global config + project config + project registry
│   ├── workspace/    Git worktree management, name validation, path resolution
│   ├── compose/      Docker Compose orchestration wrapper
│   ├── proxy/        Caddy container proxy + route registration
│   └── scaffold/     Scaffold interface + per-scaffold implementations
├── scaffolds/        go:embed'd scaffolds (laravel, nextjs)
└── main.go
```

**Per-project bootstrap:** just `slate.yml` (created by `slate init <scaffold>`). Docker infrastructure (compose.yaml, Dockerfile, Dockerfile.dockerignore) is generated at runtime into `.slate/` (gitignored) from the embedded scaffold, or from the project's committed compose file when `scaffold:` is an inline map (see README).

**Key internal conventions:**
- Compose project: `slate__{project}--{workspace}` (double underscore)
- Workspaces dir: `{project}/.slate/workspaces/{name}`
- Caches per workspace: `.slate/composer/` and `.slate/npm-cache/` (bind-mounted, not Docker volumes)
- DB name: `sanitised_workspace[_label]_6charhash` (max 44 chars, safe across all databases)
- Password derivation: `HMAC-SHA256(secret_key, "project:workspace:salt")` truncated to 24 base64url chars
- Per-workspace state derived from git, Docker, and the Caddy API at runtime (no extra state files).

**State files** (all under `~/.config/slate/` and `~/.local/share/slate/`):
- `~/.config/slate/config.yml`: global config (ports, TLS, secret key, editor, auto_cd)
- `~/.config/slate/projects`: project registry (one `name=path` line per project)
- `~/.local/share/slate/entrypoint.sh`: bind-mounted into containers
- `~/.local/share/slate/slate-ca.crt`: extracted Caddy CA after `slate proxy trust`

## Background provisioning (`--bg`)

`slate new|up --bg` forks a hidden `_provision` subcommand with `Setsid` so it survives the parent shell closing. The forked worker:
1. Writes `.slate/<workspace>/.slate/provisioning` with its PID.
2. Runs the slow phase (optional `compose down -v`, `compose up`, workers
   stopped, lifecycle script, workers started, proxy register). Workers
   (`workerServices`, the app-like services beyond the primary) are paused
   around the lifecycle because a live `queue:work` polls the database each
   loop iteration and deadlocks against migrations; on a no-lifecycle up they
   are restarted instead, since they don't hot-reload code. `slate exec
   --pause-workers` (`pauseWorkers`) offers the same pause for ad-hoc
   destructive commands, stopping only workers that were running and
   restoring exactly those. Both hold SIGINT (`holdInterrupts`) while workers
   are stopped, so a Ctrl-C ends the command under them and slate still
   starts the workers again; a start that fails warns and names `slate up`.
3. On success removes the lock; on error renames it to `.slate/provisioning.failed`.

`slate ls` consults the lockfile (PID liveness via `signal(0)`, Unix-only) to render yellow "provisioning" or red "failed". `slate up`/`restart` refuse while a live lock exists; `slate rm` SIGTERMs the lock pid as the escape hatch.

The foreground `runWorkspaceLifecycle` writes the same lock, so concurrent `slate ls` calls see in-flight foreground runs too.

## Tool System

The Scaffold interface exposes a `Tools() map[string]config.Tool` method. `Tool` is an interface with two concrete implementations:

- **`ExecTool{Service, Command}`**: runs a command inside a container (composer, artisan, npm, etc.)
- **`DBTool{Service, Port, Scheme, User, PasswordSalt}`**: generates a DB connection URL (mysql, psql, etc.) with `--open` and `--url` flags

User-defined tools in `slate.yml` are always exec tools. Scaffolds can mix both. `ProjectConfig.ResolvedTools` layers the project's `tools:` over the scaffold's, same name wins.

An exec tool is either the single `service` + `command` form or a `steps:` list (`ExecStep`), never both (`ExecTool.Validate`, reported when the tool runs so a bad entry still shows up as a command). `ExecTool.Plan` resolves an invocation: CLI args append to the single command, or to each step with `args: true`, and are refused when no step opts in. `runExecPlan` (cmd/exec.go) runs the plan in order and stops at the first failure.

## Agent (`agent:`) + new/up hooks (`new:`/`up:`)

`agent:` is the command `slate agent [name]` runs in the worktree: a single
command or a `[first-run, thereafter]` pair (first-run picked on the
workspace's first entry: no `.slate/agent-started` marker yet, plus the
first-run debt `slate new` records, or the legacy SLATE_FRESH=1/bare
fallbacks). Two hooks fire it (or anything else):
`new:` runs straight after `slate new`'s fast phase and its presence
auto-backgrounds provisioning (the point: enter an agent session while
containers come up); `up:` runs after provisioning finishes before dropping
to the shell, and is never run on the bg path. Both sit behind the
auto_cd/--cd TTY gate, and all three commands run through `sh -c` with
{{WORKSPACE}}/{{PROJECT}}/{{HOSTNAME}} expanded and
SLATE_WORKSPACE/SLATE_PROJECT/SLATE_FRESH/SLATE_PROVISIONING set
(PROVISIONING=1 when the lockfile shows a live bg provision at launch).
They execute on the HOST by design (the user's own login/skills/MCPs/git
apply), so all three fields are pinned to the MAIN checkout's slate.yml: the
worktree copy is container-writable and must never drive host execution.
Workspace-side edits to them are inert and surface a note
(`config.HostExecPinned`).

The per-developer overlay `slate.local.yml` (main checkout root only, same
trust level and sourcing rule as the main slate.yml) joins that trusted path
in `config.LoadMainProject`, the loader for anything consuming host-exec
config from the main checkout. It may set only the host-side keys - `agent`,
`brief`, `doctor`, `new`, `up`, the single `config.LocalOverridableKeys`
list, which future host-side keys join - each replacing the committed value
wholesale; any other key errors. A worktree copy of the file is never read
and surfaces a note. `doctor:` (named checks appended to `slate doctor` as
pass/warn, never affecting its result) and `brief:` (stdout appended to
`slate brief` under `## Project notes`, omitted with a stderr warning on
failure) run through `runCapturedHook` (cmd/doctor.go) with a 10s timeout
(`hookTimeout`); doctor has no workspace context, so only `{{PROJECT}}`
expands there.

`slate agent` splits its args at `ArgsLenAtDash`: at most one positional
(workspace name) before `--`, everything after passed through to the agent
command, both variants, the first-run retry included. Args are spliced as
single-quote-escaped literal words (`shellQuoteAll`), never via `"$@"`
positional params: the script's own `set --`/`shift` or a function's scope
would silently replace those. `{{ARGS}}` pins where they land (the exact
quoted spellings normalise), and `maskQuotedAndComments` walks POSIX quoting
and comments to refuse a placeholder buried where args can't land (quoted
text, a comment) plus any here-document, whose body needs a real lexer to
judge. Without the placeholder, args append only when the command has no
shell-structure characters at all (`|&;()<>#`, newline, or a trailing
backslash). Anything structured is refused rather than guessed at, because an
append can land on the wrong pipeline stage, run as its own command, or
vanish into a trailing comment.

`slate agent` distrusts a command that returns too fast to have hosted a
session, because such a command can still exit 0 and so reads as a clean quit:
`runHostCommandDetail` times the run and `hostRun.bailed()` compares it against
`agentMinRuntime()` (3s; SLATE_AGENT_MIN_RUNTIME overrides, 0 disables). A
bailed launch skips the agent-started marker, so the failure isn't baked into
the next entry's variant choice; a failed first-run launch re-writes
`firstRunPendingMarker` (`.slate/agent-first-run-pending`), the same debt
`createWorkspace` records at creation and the first session that runs clears.
`agentFresh` honours it ahead of SLATE_FRESH, which only the hooks carry, and
bareness, which a provisioned workspace no longer has: a `slate agent` started
from a tmux session or a later shell has neither, and the owed first-run entry
would otherwise fall through to the thereafter variant. The marker's content
is the baseline (`firstRunDebt`: HEAD and `worktreeFingerprint`, a hash over
each tracked path that differs from HEAD and each untracked path, with its
size, mode, mtime and first megabyte read through `safeio.OpenFileAt` so
nothing container-sized is buffered, with symlinks by target
(`safeio.ReadlinkAt`), unreadable or deleted files by metadata
(`safeio.StatAt`), directories git could not open (its LC_ALL=C warning,
parsed by `unopenedDirectory`; a name holding a newline spreads the warning
over two lines, so a warning the parser cannot account for fails every
listing that saw it, the teardown status included,
`TestUnopenableDirectoryWithANewlineFailsClosed`) by mtime and an untracked embedded repository
(listed as `name/`) by its own commit like a submodule
(`TestFingerprintSeesEmbeddedRepositoryCommits`), every lookup through the pinned
worktree fd; taken when the debt was recorded,
after `--adopt` has copied changes in, and re-taken after a lifecycle by the
closure `provisioningBaselineRefresh` hands out beforehand, when the debt was
outstanding and either its `provisioning` window is still open (set at a
non-bare creation or by that closure when it finds the tree untouched, closed
by `markProvisioned` once a lifecycle fully succeeds or by the refresh itself,
so an attempt that fails part way leaves the retry free to refresh) or the tree
was untouched at that point, so a lifecycle
hook's files are not a session's work while out-of-band work already present
keeps its evidence; the background provisioner refreshes only when launched
without a hook alongside (`_provision --refresh-debt`) or when that hook
returned inside the launch floor and so hosted no session (`noteHookOutcome`
leaves `.slate/agent-hook-bailed` for `provisionRefreshWanted`, and refreshes
itself when the provisioner has already gone), and otherwise only closes the
window. A first entry with no baseline yet takes one before its command runs. A failed first-run launch keeps a recorded
baseline for the same reason. `agentFresh` treats a `.slate` it cannot open
safely, or anything planted at a marker's name, as non-fresh; only a
genuinely absent directory falls back to `SLATE_FRESH`, and even then a worked
tree wins). A submodule in the listing is hashed by its own commit only, read
from its files through the pinned descriptors (`submoduleHead`: the `.git`
pointer, then `HEAD` and its ref or `packed-refs`). The pointer is
container-written, so the git dir it names may only lie under the worktree's
registered git dir, where git keeps a linked worktree's submodules, or a main
checkout's own `.git`, and is descended from that root with pinned opens
(`submoduleGitDir`; `TestFingerprintRefusesASubmodulePointerEscape`); git never runs inside it,
because a submodule's config is container-writable and `core.fsmonitor` names
a command for git to execute, so the fingerprint's listings and the legacy
status pass `--ignore-submodules=dirty` and every git slate runs carries
`-c core.fsmonitor=false` (`TestFingerprintRunsNothingFromASubmodule` proves
nothing executes). The debt marker is published atomically
(`replaceWorkspaceMarker`: `safeio.ReplaceFileAt` writes a sibling created
exclusively for the call, so two publishes never share one and nothing
planted at a predictable name beside the marker blocks it), a first entry or
first-run retry baselines before
its command runs and never after, and the foreground and background refreshes
run as `provisionOpts.landed` inside the provisioning lock; the one refresh
after the lock is for a hook that bailed after the in-lock decision
(`provisionSecondLook`, which consults nothing else), and the in-lock
decision consumes the licence whatever the launch, so one left by a
provisioning that failed before its second look never reaches a later one's.
A baseline that cannot be taken still records the provisioning window
(`TestRecordFirstRunDebtKeepsTheWindowWithoutABaseline`). Uncommitted changes inside a submodule are therefore not
evidence for the variant choice, by design. `worktreeStatusRaw`, which guards
`slate done`'s teardown, keeps git's default submodule handling so that dirty
submodule work stays visible there (`TestDirtyWorktreeSummarySeesDirtySubmodules`)
and lists a directory git warned it could not open as untracked
(`TestDirtyWorktreeSummarySeesUnopenableDirectories`). With the debt still
recorded `agentWorked` flips the choice to the thereafter variant when HEAD,
the HEAD reflog's length (a commit later reset away still grew it; a pruned
log is a mismatch too), the staged entries (`--cached --raw`, so a restaged
blob counts) or the fingerprint has changed since, or when git's output,
stderr included, outgrows `gitOutputLimit`, the content the fingerprint reads
outgrows `fingerprintBudget` (a gibibyte in all, whatever the container has
listed; `TestAgentWorkedFailsClosedOnAHugeTree`), HEAD cannot be named, the marker
is corrupt, the reflog cannot be read or the baseline was taken with no reflog
at all (`core.logAllRefUpdates` off leaves a worktree none, and a commit reset
back would then leave no trace; `TestAgentFreshWithoutAReflogFailsClosed`): a
tree too large or too broken to judge reads as work. The reflog is read from the registered git dir's
`logs/HEAD` (`headReflog`), since `git reflog show HEAD` falls through to the
branch's log when the worktree has none. The creation hook's own entry,
`SLATE_FRESH=1` with the provisioning window still open, is the first entry
whatever the concurrent provisioner has written so far: an agent session slate didn't launch leaves no
marker, and the bail retry covers a worked worktree with nothing to continue.
A marker without a baseline (written before there was one) falls back to the
worktree's own HEAD reflog (`headMoved`: any entry away from the checkout
commit, so a commit later reset back still counts, and no reflog fails closed
the same way), a dirty tree and any
directory git warned it could not open. Both reads go
through `registeredGitDir`/`gitFor`, the main checkout's registration of the
worktree, never its container-writable `.git` pointer (a worktree the main
checkout does not register gets no baseline and reads as worked,
`TestAgentFreshFailsClosedWithoutARegistration`), and run git with the
worktree as its working directory, since `ls-files --others` lists only the
subtree under git's own cwd and relative to it
(`TestFingerprintIgnoresTheProcessDirectory`); `worktreeStatusRaw`
pins `--untracked-files=normal` and drops the generated `.env.container` and
`.slate/`. `agentFresh` judges marker presence through a pinned `.slate` fd
(`safeio.RegularFileAt`, no symlink following), and `--continue`/`--fresh`
force a variant, skip that scan entirely and disable the retry (`forced` in
`runAgent`). A bail of the thereafter variant retries the
first-run one once (the stale `claude --continue` shape: it presumed a session
the workspace hasn't got, and exits 0 or 1 depending on the claude build);
signal deaths and 126/127 don't retry, the first being the launch stopped from
outside, the second a config problem whose surfaced error a retry would mask. Every run's outcome lands in the
workspace's `.slate/agent-last-run` (`recordAgentRun`). An exit outside the
bail window is a clean quit only when its code says so: a plain non-zero exit
(1-128) after the floor is a crashed session and holds the workspace open with
the code, duration and command, while exit 0 and signal deaths (the user
quitting or stopping it) still tear down normally; the agent-started marker is
written either way, because the session existed and the next entry should
continue it. All host-side `.slate` marker writes and removals go
through a pinned directory fd (`openSlateDir`: O_NOFOLLOW, then
openat/unlinkat that never re-walk the path), because the worktree is
container-writable and a planted or concurrently-swapped link could otherwise
redirect the operation to files outside the workspace. `holdWorkspaceOpen` then leaves a
shell in the workspace rather than returning, because the documented tmux
recipe makes `slate agent` the session's only command and a return would take
the session and the diagnostic with it; `--no-hold` and non-TTY invocations
return the error instead. The same hold covers an unusable `agent:`
(`agentUnconfiguredError`, which names the main checkout's slate.yml and calls
out a workspace-only `agent:`), and `hookNeedsAgentNote` warns when a hook
shells out to `slate agent` with none configured.

Sessions entered mid-provision stay safe via `cmd/wait.go`: `slate wait`
blocks on the provisioning lockfile and reports the outcome (log tail on
failure), and exec/shell/tool commands call `awaitProvision` before touching
containers. A stale `.failed` marker deliberately doesn't block those
commands (debugging a half-provisioned workspace is legitimate); only a live
or died-in-flight provision does.

Related trust rule: `scaffold:`, `files:`, `database:`, `env:`, `node_image:`,
`php_version:`, `apt_packages:`, `php_extensions:`, and `php_ini:` (host-reaching config: they
can mount host files, choose or define containers, interpolate into compose
files via the `--env-file` role of .env.container, or become root build steps
in a container's Dockerfile) resolve from the workspace branch's
committed slate.yml via the main .git (`workspace.CommittedFile`; containers
can't commit because the .git mount is read-only), falling back to the main
checkout. The worktree's working copy is never trusted for them
(`config.trustedConfig` / `config.TrustPinned`).

## Scaffold interface checklist

When adding a new scaffold, implement every method on `internal/scaffold.Scaffold` plus the generation half (`FS`/`FileMap`/`RenderDockerfile`, the unexported `embeddedScaffold` interface). The non-obvious one:

- **`AppLikeServices() []string`** lists compose services that share the `/app` bind (the workspace dir bind-mounted into the container). First entry is the primary; `GenerateFileMounts` puts `/app/*` file mount targets on it alone and shared (non-`/app`) mounts on every listed service. Laravel returns `["app", "queue"]`, nextjs returns `["app"]`. nil is reserved for inline scaffolds and means "derive from the rendered compose file" (`compose.AppLikeServices`); built-ins must return a non-empty list.

## File mount handling

`GenerateFileMounts` writes a compose override (`.slate/compose.files.yaml`) declaring bind mounts for each `DefaultFiles` + user `files:` entry. Two rules worth knowing:

- **`/app/*` targets only attach to `AppLikeServices()[0]`.** `/app` is bind-mounted on every app-like service, so the same host file backs the mountpoint in every container; declaring the same `/app/*` mount on more than one races at container-create time.
- **Symlink defenses are layered.** Before any write, `.slate`, `compose.files.yaml`, and `.slate/files` are `Lstat`-checked and refused if any is a symlink. `.slate/files` is then `RemoveAll`'d before re-creation so any pre-existing `file_N` symlink can't redirect the subsequent `WriteFile`.

## Inline compose resolution

An inline scaffold's compose file is still copied from committed content into `.slate/compose.yaml`, but compose runs with `--project-directory` set to the directory the file sits in within the worktree (`scaffold.ComposeProjectDir`, carried on `compose.Env.ProjectDir`), so its relative paths mean what they mean under plain `docker compose`. `compose.NewEnv` takes that directory from `config.TrustedScaffold`, which never reads the worktree's slate.yml: the value steers host paths, and a container must not be able to move it or break teardown by corrupting the working copy. Two consequences:

- **`compose.files.yaml` mounts are absolute**, in long form so a path's own characters cannot break the entry. Every `-f` file resolves against the project directory, which is no longer `.slate`.
- **`--env-file` is always passed, for every scaffold.** Without one, compose interpolates from the project directory's `.env`, a container-writable file; `os.DevNull` stands in while `.env.container` is absent.
- **`include:` and `extends: file:` are refused** when the file is generated (`refuseExternalComposeFiles`). They resolve against the project directory too, so they would load compose files from the working copy, and compose runs a service's `provider.type` as a host binary.
- **Mount sources inside the workspace may not pass through a symlink** (`compose.CheckMountSources`, before `compose up` in `runWorkspaceLifecycle` and before `slate restart`, for every scaffold). Docker resolves a bind source on the host at each container start, a plain `docker restart` included, so a link planted from a container would mount host files. The check reads `docker compose config` (binds, file-backed secrets and configs) plus the project directory itself. It cannot cover a restart docker performs by itself (a `restart:` policy), nor build contexts and `env_file` paths.
- **`NewEnv` only warns when the trusted scaffold cannot be read**, and keeps compose's default directory, so `down`, `rm`, `logs` and `exec` survive a broken main slate.yml.

`env:` values expand `{{URL}}`, `{{URL:sub}}`, `{{HOST}}` and `{{HOST:sub}}` (`expandHosts`) against the scaffold's subdomains when `.env.container` is generated; an unknown subdomain fails the generation. `slate new` rolls the worktree back, with the branch it created, when generation fails: a workspace left behind would have its next `slate up` skip the fresh hook.

## Current State

Implemented commands match the README. Status notes beyond what the README covers:

- `--project <name>` works from anywhere on disk (including outside any git repo).
- No end-to-end CI tests against Docker yet.
- The `attach` command (TUI log viewer) is not yet implemented; see Roadmap.

## Roadmap

### P1 - Embedded Caddy

Current state: external Caddy container managed by slate, auto-detected on `proxy start`.

**Goal:** embed Caddy as a Go library (`github.com/caddyserver/caddy/v2`) so the slate binary IS the proxy. No external container, no docker dep for the proxy itself.

- Reverse proxy routing via Caddy's in-process API
- Automatic local CA (like mkcert built-in)
- `slate setup` installs CA trust
- Falls back to external Caddy detection if the user already has one running

**DNS resolution:** done — `slate setup` runs a dnsmasq container (`slate-dns`) on
`127.0.0.1:53` answering `*.test` → `127.0.0.1`, and on macOS writes `/etc/resolver/test`
(see `cmd/dns.go`). Skipped when `*.test` already resolves. Linux still needs the user to
point their system resolver at `127.0.0.1`. A future embedded resolver could fold this into
the binary.

### P2 - Additional Scaffolds

Each new scaffold is a new file under `internal/scaffold/` implementing the Scaffold interface. No edits to other packages required.

Suggested order:
1. **`rails`** - Ruby + Puma, PostgreSQL, Redis, Sidekiq
2. **`django`** - Python + gunicorn, PostgreSQL, Redis, Celery
3. **`wordpress`** - PHP + Apache, MySQL
4. **`go-service`** - Go + air, PostgreSQL
5. **`static`** - Just a web server

### P2.5 - Configuration Depth

- [ ] **Configurable hostname format** (global + per-project): default `{{.Project}}--{{.Workspace}}.test`; allow custom TLDs like `.localhost`, `.dev`, real domains.
- [ ] **Custom TLS certs** for non-local TLDs.
- [ ] **Entrypoint hooks**: per-project script that runs on every container start, before the main process.

### P3 - Developer Experience

- [ ] `slate attach` - bubbletea TUI tabbed log viewer with shell windows
- [ ] `slate status` - rich overview of current workspace
- [x] `slate exec` - generic exec into any service (`-s <service>`, `-i` for TTY)
- [ ] Shell completions (cobra generates these)
- [ ] Progress bars / spinners during long operations

### P4 - Distribution

- [ ] GitHub releases with cross-compiled binaries (goreleaser)
- [ ] Homebrew tap: `brew install devtime-ltd/tap/slate`
- [ ] `slate self-update` command
- [ ] AUR package for Arch Linux

### P5 - Advanced

- [ ] `slate clone <repo-url>` - clone + init + new in one command
- [ ] `slate snapshot` / `slate restore` - DB state
- [ ] Multi-project workspaces (frontend + backend as linked services)
- [ ] CI mode: `slate ci` runs tests in a fresh workspace
- [ ] Remote workspaces (spin up on a remote Docker host)

## Design Decisions

| Decision | Rationale |
|----------|-----------|
| Git worktrees (not clones) | Instant creation, shared `.git/`, lightweight |
| Workspaces under `.slate/workspaces/` | Co-located with the project, no external dirs |
| `.slate/` generated at runtime | Projects only commit `slate.yml`, Docker infra managed by slate |
| Caches in `.slate/` (not Docker volumes) | Avoids root-ownership issues with named volumes on non-existent paths |
| Tool interface (ExecTool, DBTool) | Type-safe, no mixed fields, extensible for new tool kinds |
| Scaffold-defined tools | Each scaffold owns its commands; adding a scaffold doesn't touch other code |
| Project registry with stable names | Names assigned at registration time, survive removals |
| Caddy container (now) → embedded Caddy (P1) | Container removes Caddy install dep today; embedded removes container too |
| Per-installation secret key for passwords | Same workspace name gives different passwords across installations |
| Worktree slate.yml authoritative, `project:` pinned to main | Branches can test config changes before merging without forking a workspace's identity mid-life |
| Agent/new/up run host-side (no in-container agent) | The user's own tooling/credentials apply; slate stays vendor-neutral; containers keep isolating app code and deps |
| Hash-suffix on DB names | Safe across all databases (max 63 chars), unique per project+workspace+label |
| `--bg` fast/slow split | Fast phase (worktree+scaffold) runs inline so editing starts immediately; slow phase (build+lifecycle) detaches with `Setsid` and survives parent close |
| New workspaces fork from the default branch | The main checkout's HEAD is wherever the last task left it, so it was an arbitrary base picked by accident; `base_branch`/`base_from_head` and `--base`/`--base-head` cover the deliberate exceptions |
| Lockfile-driven status (not in-memory) | Survives slate restarts, visible across shells, single source of truth for concurrency guards |

## Coding Conventions

- Go standard project layout. `internal/` for non-exported packages.
- cobra for CLI commands. Each command in its own file under `cmd/`.
- Errors returned, not panicked. User-facing errors should be clear and actionable.
- Scaffolds are embedded via `go:embed`. New scaffolds add a directory under `scaffolds/` and an embed var in `scaffolds/embed.go`. Inline scaffolds (`scaffold:` as a map in slate.yml) resolve through `scaffold.Resolve`, never the registry.
- Unit tests for pure functions (config, scaffold, workspace). CI runs `go test + go vet + go build`.
- Commit messages follow Conventional Commits (feat/fix/refactor/docs/chore).
- Do not duplicate the README. If user-facing content needs updating, edit `README.md` and link from here.

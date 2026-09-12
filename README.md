# chuckpi

Wrapper around the [pi coding agent](https://www.npmjs.com/package/@earendil-works/pi-coding-agent)
that points it at chuck (the home llama-server behind `llm.sherick.me`):
wakes chuck if it is suspended, writes the `chuck` provider into
`~/.pi/agent/`, then execs `pi` with all remaining arguments.

```
LLM_API_KEY=... chuckpi --model 'Qwen3.6-27B-UD-Q6_K_XL' -p "hello"
```

## Flags (everything else is passed through to pi)

- `--base-url URL` — chuck endpoint (default `https://llm.sherick.me`)
- `--model ID` — skip the model picker
- `--docker` — run in a sandboxed container (below)
- `--mount DIR` — bind-mount a directory read-write into the sandbox
  (repeatable, requires `--docker`)
- `--copy PATH` — copy a file/dir into the sandbox workspace (repeatable, requires `--docker`)
- `--no-wake` — disable the wake-on-send extension for this run (see below)
- `--docker-rebuild` — force a rebuild of the sandbox image
- `--view` — browse past sandbox runs and open a transcript in pi
- `--brave-search` — enable the [pi-brave-search](https://www.npmjs.com/package/pi-brave-search)
  extension for this run (disabled by default; see below). Not available
  under `--docker` on its own — use `--brave-search-unsafe`.
- `--brave-search-unsafe` — like `--brave-search`, but also works under
  `--docker` by trading the chuck-only egress lockdown for general web
  egress (see below)
- `--help` — this list, followed by pi's own help

## Wake on send

chuck auto-suspends when idle, so during a long interactive session you
can step away, chuck falls asleep, and your next message would hit a
sleeping server. chuckpi loads the bundled **chuck-wake** extension
(`extensions/chuck-wake/index.ts`) via pi's `-e` flag on every run: it
hooks pi's `before_agent_start` event — which pi awaits before starting
the agent loop — so each time you send a message it first checks
chuck's `/health` and, if chuck is asleep, sends a wake packet and blocks
the turn until chuck is back up (mirroring the same wake/poll logic
chuckpi already does at startup).

It only wakes on demand: no keepalive, no background polling. When chuck
is already up the hook is a single fast `/health` round-trip. The
extension reads `CHUCKPI_BASE_URL` (exported by chuckpi) and `LLM_API_KEY`
from the environment. Disable it for a run with `--no-wake` (or set
`CHUCKPI_NO_WAKE`). It works under `--docker` too — the extension is baked
into the sandbox image and the wake endpoint lives on chuck's already-
allowed IP:port, so no egress change is needed.

## Brave web search

`pi-brave-search` gives the agent web search (`brave_search` tool) and a
grounded Q&A tool (`brave_grounding`), plus a manual `/ws <query>`
command. It's installed globally (`~/.pi/agent/settings.json` packages
list) but disabled by default there — the package entry uses
`"extensions": []` so plain `pi` never auto-loads it. `--brave-search`
loads it just for that one chuckpi run via pi's `-e` flag.

Requires `BRAVE_API_KEY` in the environment (get one at
https://api-dashboard.search.brave.com/app/keys — the free tier is
fine). Optional: `BRAVE_API_KEY_PAID` for automatic fallback on
quota/auth errors, `BRAVE_API_KEY_AI_GROUNDING` for the grounding tool.
Add whichever you use to your shell rc file, e.g. in `~/.zshrc`:

```bash
export BRAVE_API_KEY=your-key-here
```

then `source ~/.zshrc` (or open a new shell) so it's picked up.

```
chuckpi --brave-search --model 'Qwen3.6-27B-UD-Q6_K_XL' -p "what's new in the pi coding agent?"
```

Under `--docker`, the sandbox's egress is normally locked to chuck's IP
only (see below), which blocks Brave's API and every page the extension
would try to fetch. `--brave-search` alone still refuses to run there;
`--brave-search-unsafe` opens general web egress (DNS + HTTP/HTTPS to
any host) for that run instead, while filesystem isolation
(`--mount`/`--copy`) stays exactly as strict as always.

## loop-guard config patch

The [loop-guard](https://www.npmjs.com/package/@isr4el-silv4/loop-guard)
extension has no config-file override — only a hardcoded
`DEFAULT_CONFIG` in its `config.ts` and an in-session `/loop-guard
config` command. Every run, chuckpi rewrites three fields in the
installed copy (`~/.pi/agent/npm/node_modules/@isr4el-silv4/loop-guard/config.ts`)
back to our preferred defaults, since a plain hand-edit gets clobbered
whenever the package is reinstalled/updated:

- `resultStagnationThreshold`: 10
- `blockAfter`: 5
- `blockBeforeTerminate`: 10

No-op if the extension isn't installed. See `loopGuardOverrides` in
`main.go` to change the values.

## Docker sandbox mode

`chuckpi --docker` runs the whole thing inside a throwaway Linux
container that can reach **only** chuck's endpoint, so the agent can be
left running unattended with full tool access:

- Egress is iptables default-deny; only TCP to the resolved base-url
  IP:port is allowed. The entrypoint verifies the lockdown and refuses
  to run if it fails. DNS is disabled (`--add-host` + `--dns 127.0.0.1`).
  `--brave-search-unsafe` opts a single run out of this: it adds
  general TCP 80/443 + DNS egress on top of the chuck allowlist (no
  lockdown verification in that mode, since it's intentionally open).
  Filesystem isolation (`--mount`/`--copy`) is unchanged either way.
- The firewall is installed as root, then chuckpi runs as the non-root
  `agent` user (`no-new-privileges`), which cannot undo it.
- Two ways to feed it files:
  - `--mount DIR` bind-mounts a directory **read-write** at
    `/workspace/<name>` — the agent works on your real files in place,
    but cannot see anything outside the directory. Symlinks inside it
    that point elsewhere on the host dangle inside the container, so
    they cannot be used to escape. The agent can modify or delete
    anything in the mounted dir, so prefer git-tracked dirs.
  - `--copy PATH` copies a file/dir into the workspace instead, leaving
    the original untouchable. `@file` attachment arguments are copied
    in automatically (and rewritten to the in-container path).
- Each run gets `~/.chuckpi/runs/<timestamp>/`:
  - `workspace/` — mounted rw at `/workspace` (the container workdir);
    anything the agent produces lands here. (`--mount` dirs appear as
    empty placeholders — those changes are in your real directory.)
  - `sessions/` — mounted at pi's session dir, so run history survives
    the container.
- The sandbox gets a disposable copy of `~/.pi` (settings, keybindings,
  themes, trust config) so pi behaves like it does on the host.
  `~/.pi` is mounted read-only and copied at startup; `agent/auth.json`
  (other-provider keys, unreachable anyway since egress is locked to
  chuck), `agent/bin` (host-platform binaries), and `agent/sessions`
  are excluded. Writes inside affect only the sandbox's copy.
- The image (`chuckpi:pi-<version>`) is built automatically from this
  repo on first use and rebuilt whenever the host's pi version changes.
  Set `CHUCKPI_REPO` if the checkout is not at `~/code/chuckpi`.
- Docker Desktop is started automatically if the daemon is down.
- The image includes python3, node/npm/npx, git, ripgrep, fd, jq, and a
  globally-installed `prettier` (so `npx prettier` resolves offline —
  `npx <anything else>` will fail since egress is locked to chuck, no
  npm registry access).

Typical unattended run:

```
chuckpi --docker --model 'Qwen3.6-27B-UD-Q6_K_XL' \
  --mount ~/code/someproject \
  -xt ask_question \
  -p "Fix the failing tests in someproject and write a summary to RESULT.md"
```

Debugging: `CHUCKPI_SHELL=1 chuckpi --docker` drops you into a bash
shell inside the sandbox (still firewalled, still non-root).

To review what happened afterward: `chuckpi --view` lists past sandbox
run sessions (newest first, with a snippet of the first prompt) and
opens the one you pick in pi, cwd'd to that run's workspace so relative
paths from the transcript resolve.

Known limits: filtering is by IP, so every vhost on the same server as
`llm.sherick.me` is reachable at the TCP level; sessions from sandbox
runs are viewable as files in the run dir but do not appear in the host
pi session picker (they are keyed by the in-container cwd).

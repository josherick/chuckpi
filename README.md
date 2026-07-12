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
- `--docker-rebuild` — force a rebuild of the sandbox image
- `--view` — browse past sandbox runs and open a transcript in pi
- `--help` — this list, followed by pi's own help

## Docker sandbox mode

`chuckpi --docker` runs the whole thing inside a throwaway Linux
container that can reach **only** chuck's endpoint, so the agent can be
left running unattended with full tool access:

- Egress is iptables default-deny; only TCP to the resolved base-url
  IP:port is allowed. The entrypoint verifies the lockdown and refuses
  to run if it fails. DNS is disabled (`--add-host` + `--dns 127.0.0.1`).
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

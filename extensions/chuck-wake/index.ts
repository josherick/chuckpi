/**
 * chuck-wake — chuckpi's wake-on-send extension.
 *
 * chuck (the llama-server behind llm.sherick.me) auto-suspends when idle.
 * During a long interactive session you can step away, chuck falls asleep,
 * and your next message would otherwise hit a sleeping server. This
 * extension hooks `before_agent_start` — which pi awaits before starting
 * the agent loop — so every time you send a message it first checks
 * chuck's health and, if chuck is asleep, sends a wake packet and blocks
 * the turn until chuck is back up (or a timeout is reached).
 *
 * It only wakes on demand: no keepalive, no background polling. When chuck
 * is already up the hook is a single fast /health round-trip.
 *
 * Config comes from the environment chuckpi execs pi with:
 *   CHUCKPI_BASE_URL  chuck endpoint (default https://llm.sherick.me)
 *   LLM_API_KEY       bearer token (the same one chuckpi requires)
 *
 * The health/wake contract and timings mirror chuckpi's main.go.
 */
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const DEFAULT_BASE_URL = "https://llm.sherick.me";
const HEALTH_TIMEOUT_MS = 8_000;
const WAKE_TIMEOUT_MS = 15_000;
const BOOT_TIMEOUT_MS = 5 * 60_000; // matches wakeTimeout in main.go
const POLL_INTERVAL_MS = 10_000; // matches pollInterval in main.go
const STATUS_KEY = "chuck-wake";

export default function (pi: ExtensionAPI) {
  const baseURL = (process.env.CHUCKPI_BASE_URL || DEFAULT_BASE_URL).replace(/\/+$/, "");
  const key = process.env.LLM_API_KEY || "";

  pi.on("before_agent_start", async (_event, ctx: ExtensionContext) => {
    // Without a token we can neither check health nor wake; let pi proceed
    // and surface its own auth/connection error if chuck is down.
    if (!key) return;

    // Fast path: chuck is already awake, add ~one round-trip and move on.
    if (await healthOK(baseURL, key)) return;

    ctx.ui.notify("chuck is asleep — sending wake packet…", "info");
    if (ctx.hasUI) ctx.ui.setStatus(STATUS_KEY, "waking chuck…");

    await sendWake(baseURL, key, ctx);

    const deadline = Date.now() + BOOT_TIMEOUT_MS;
    let up = false;
    while (Date.now() < deadline && !ctx.signal?.aborted) {
      await sleep(POLL_INTERVAL_MS, ctx.signal);
      if (ctx.signal?.aborted) break;
      if (await healthOK(baseURL, key)) {
        up = true;
        break;
      }
    }

    if (ctx.hasUI) ctx.ui.setStatus(STATUS_KEY, undefined);
    if (up) {
      ctx.ui.notify("chuck is awake", "info");
    } else if (ctx.signal?.aborted) {
      ctx.ui.notify("wake cancelled", "warning");
    } else {
      ctx.ui.notify("chuck did not wake in time — is it plugged in?", "error");
    }
    // We deliberately don't cancel the turn: if chuck came up the request
    // succeeds; if not, pi surfaces the connection error as it normally would.
  });
}

async function healthOK(baseURL: string, key: string): Promise<boolean> {
  try {
    const resp = await fetchWithTimeout(
      baseURL + "/health",
      { headers: { Authorization: "Bearer " + key } },
      HEALTH_TIMEOUT_MS,
    );
    if (!resp.ok) return false;
    const body = (await resp.json()) as { status?: string };
    return body.status === "ok";
  } catch {
    return false;
  }
}

async function sendWake(baseURL: string, key: string, ctx: ExtensionContext): Promise<void> {
  try {
    const resp = await fetchWithTimeout(
      baseURL + "/admin/api/wake",
      { method: "POST", headers: { Authorization: "Bearer " + key } },
      WAKE_TIMEOUT_MS,
    );
    if (resp.status === 429) {
      ctx.ui.notify("(wake already sent recently — just waiting)", "info");
    }
  } catch (e) {
    ctx.ui.notify("wake request failed: " + errMsg(e), "warning");
  }
}

function fetchWithTimeout(url: string, init: RequestInit, timeoutMs: number): Promise<Response> {
  const ctrl = new AbortController();
  const t = setTimeout(() => ctrl.abort(), timeoutMs);
  return fetch(url, { ...init, signal: ctrl.signal }).finally(() => clearTimeout(t));
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal?.aborted) return resolve();
    const t = setTimeout(resolve, ms);
    signal?.addEventListener(
      "abort",
      () => {
        clearTimeout(t);
        resolve();
      },
      { once: true },
    );
  });
}

function errMsg(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

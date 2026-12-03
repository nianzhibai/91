import type { ShortsWatchEventInput } from "../videos.js";

export const SHORTS_TELEMETRY_BATCH_SIZE = 8;
export const SHORTS_TELEMETRY_MAX_BATCH = 32;
export const SHORTS_TELEMETRY_FLUSH_INTERVAL_MS = 5_000;

const COMPLETE_WATCH_RATIO = 0.85;
const SKIP_WATCH_RATIO = 0.15;
const SKIP_MIN_WATCH_MS = 2_500;
const MAX_PLAYBACK_STEP_SEC = 2.5;
const LOOP_HEAD_THRESHOLD_SEC = 0.5;
// A jump back to the head counts as a loop only after playback reached this
// share of a known duration; earlier jumps are replays or seeks, not loops.
const LOOP_MIN_END_RATIO = 0.8;

export type ShortsWatchEventKind = ShortsWatchEventInput["kind"];

/**
 * Classifies one completed watch session into complete / partial / skip.
 * Used by the backend's positive-only recommender: complete and partial contribute
 * positive affinity while skip only marks the current cycle seen without penalizing
 * topic affinity.
 */
export function classifyShortsWatch(input: {
  watchMs: number;
  durationMs: number;
  loopCount: number;
}): ShortsWatchEventKind {
  const watchMs = Math.max(0, Math.round(input.watchMs));
  const durationMs = Math.max(0, Math.round(input.durationMs));
  const loopCount = Math.max(0, Math.floor(input.loopCount));

  if (loopCount > 0) {
    return "complete";
  }
  if (durationMs > 0) {
    const ratio = watchMs / durationMs;
    if (ratio >= COMPLETE_WATCH_RATIO) return "complete";
    if (ratio <= SKIP_WATCH_RATIO || watchMs < SKIP_MIN_WATCH_MS) return "skip";
    return "partial";
  }
  if (watchMs < SKIP_MIN_WATCH_MS) return "skip";
  return "partial";
}

export type ShortsTelemetrySender = (
  events: ShortsWatchEventInput[],
  options: { keepalive: boolean }
) => Promise<unknown> | void;

export type ShortsTelemetryOptions = {
  send: ShortsTelemetrySender;
  /** Optional event origin ("shorts" by default on the server, or "detail" for the video detail page). */
  source?: ShortsWatchEventInput["source"];
  /**
   * Optional synchronous observer called when a watch session finalizes into a
   * classified event, before batching or flushing over the network.
   */
  onFinalize?: (event: Readonly<ShortsWatchEventInput>) => void;
  batchSize?: number;
  flushIntervalMs?: number;
};

type ActiveSession = {
  videoId: string;
  durationMs: number;
  watchMs: number;
  loopCount: number;
  presented: boolean;
  lastMediaSec: number | null;
};

/**
 * Framework-independent playback telemetry collector for the shorts feed.
 *
 * - Counts only real playing media time (pauses, seeks, and background tabs are
 *   excluded).
 * - Requires the active item to have presented a frame (or emitted timeupdate)
 *   before recording a skip, preventing stalled network loads from polluting
 *   cooldown while still capturing genuine rapid swipes after first frame.
 * - Flushes in batches, on a periodic interval, and with keepalive on pagehide.
 */
export function createShortsTelemetry(options: ShortsTelemetryOptions) {
  const batchSize = Math.max(1, Math.min(options.batchSize ?? SHORTS_TELEMETRY_BATCH_SIZE, SHORTS_TELEMETRY_MAX_BATCH));
  const flushIntervalMs = options.flushIntervalMs ?? SHORTS_TELEMETRY_FLUSH_INTERVAL_MS;

  let active: ActiveSession | null = null;
  let queue: ShortsWatchEventInput[] = [];
  let timer: ReturnType<typeof globalThis.setTimeout> | null = null;
  let disposed = false;

  function clearTimer() {
    if (timer !== null) {
      globalThis.clearTimeout(timer);
      timer = null;
    }
  }

  function scheduleFlush() {
    if (disposed || timer !== null || flushIntervalMs <= 0 || queue.length === 0) {
      return;
    }
    timer = globalThis.setTimeout(() => {
      timer = null;
      flush({ keepalive: false });
    }, flushIntervalMs);
  }

  function finalizeActive() {
    if (!active) return;
    const current = active;
    active = null;
    if (!current.presented && current.watchMs <= 0 && current.loopCount <= 0) {
      return;
    }
    const watchMs = Math.max(0, Math.round(current.watchMs));
    const durationMs = Math.max(0, Math.round(current.durationMs));
    const loopCount = Math.max(0, current.loopCount);
    const event: ShortsWatchEventInput = {
      videoId: current.videoId,
      kind: classifyShortsWatch({ watchMs, durationMs, loopCount }),
      watchMs,
    };
    if (options.source) event.source = options.source;
    if (durationMs > 0) event.durationMs = durationMs;
    if (loopCount > 0) event.loopCount = loopCount;
    try {
      options.onFinalize?.({ ...event });
    } catch {
      // Finalize observers must never drop telemetry or interrupt playback.
    }
    queue.push(event);
    if (queue.length >= batchSize) {
      flush({ keepalive: false });
    } else {
      scheduleFlush();
    }
  }

  function activate(videoId: string, durationSeconds?: number) {
    if (disposed) return;
    const trimmed = videoId.trim();
    if (active && active.videoId === trimmed) {
      if (durationSeconds && Number.isFinite(durationSeconds) && durationSeconds > 0 && active.durationMs === 0) {
        active.durationMs = Math.round(durationSeconds * 1000);
      }
      return;
    }
    finalizeActive();
    if (!trimmed) return;
    const durationMs = durationSeconds && Number.isFinite(durationSeconds) && durationSeconds > 0
      ? Math.round(durationSeconds * 1000)
      : 0;
    active = {
      videoId: trimmed,
      durationMs,
      watchMs: 0,
      loopCount: 0,
      presented: false,
      lastMediaSec: null,
    };
  }

  function markPresented() {
    if (active) {
      active.presented = true;
    }
  }

  function onTimeUpdate(currentTimeSec: number, durationSec?: number, playing = true) {
    if (!active || !Number.isFinite(currentTimeSec) || currentTimeSec < 0) return;
    active.presented = true;
    if (durationSec && Number.isFinite(durationSec) && durationSec > 0) {
      active.durationMs = Math.round(durationSec * 1000);
    }
    if (!playing) {
      active.lastMediaSec = null;
      return;
    }
    const prev = active.lastMediaSec;
    active.lastMediaSec = currentTimeSec;
    if (prev === null) return;

    const delta = currentTimeSec - prev;
    if (delta > 0 && delta <= MAX_PLAYBACK_STEP_SEC) {
      active.watchMs += delta * 1000;
      return;
    }
    // Without a duration a loop cannot be told apart from a seek, and a loop
    // classifies the session as complete, so unknown durations never loop.
    if (
      active.durationMs > 0 &&
      currentTimeSec <= LOOP_HEAD_THRESHOLD_SEC &&
      prev > LOOP_HEAD_THRESHOLD_SEC &&
      prev >= (active.durationMs / 1000) * LOOP_MIN_END_RATIO
    ) {
      active.loopCount += 1;
    }
  }

  function onPause() {
    if (active) {
      active.lastMediaSec = null;
    }
  }

  function flush(opts: { keepalive?: boolean; finalizeCurrent?: boolean } = {}) {
    if (opts.finalizeCurrent) {
      finalizeActive();
    }
    clearTimer();
    if (queue.length === 0) return;
    while (queue.length > 0) {
      const batch = queue.splice(0, SHORTS_TELEMETRY_MAX_BATCH);
      try {
        const result = options.send(batch, { keepalive: Boolean(opts.keepalive) });
        if (result && typeof (result as Promise<unknown>).catch === "function") {
          (result as Promise<unknown>).catch(() => {
            // Telemetry is fire-and-forget; never interrupt playback on errors.
          });
        }
      } catch {
        // Ignore synchronous transport failures.
      }
    }
  }

  function dispose() {
    if (disposed) return;
    flush({ keepalive: true, finalizeCurrent: true });
    disposed = true;
  }

  return {
    activate,
    markPresented,
    onTimeUpdate,
    onPause,
    flush,
    dispose,
  };
}

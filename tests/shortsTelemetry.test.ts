import assert from "node:assert/strict";
import test from "node:test";
import { readShortsFeedMode, withShortsFeedMode } from "../sdk/src/shorts/feed.ts";
import { classifyShortsWatch, createShortsTelemetry } from "../sdk/src/shorts/telemetry.ts";
import type { ShortsWatchEventInput } from "../sdk/src/videos.ts";

test("shorts feed modes and watch classification cover all backend categories", () => {
  for (const mode of ["recommend", "random", "liked", "latest", "hot"] as const) {
    assert.equal(readShortsFeedMode(withShortsFeedMode(new URLSearchParams(), mode)), mode);
  }
  assert.equal(readShortsFeedMode(new URLSearchParams("feed=unknown")), "recommend");

  assert.equal(classifyShortsWatch({ watchMs: 1000, durationMs: 10000, loopCount: 1 }), "complete");
  assert.equal(classifyShortsWatch({ watchMs: 8500, durationMs: 10000, loopCount: 0 }), "complete");
  assert.equal(classifyShortsWatch({ watchMs: 5000, durationMs: 10000, loopCount: 0 }), "partial");
  assert.equal(classifyShortsWatch({ watchMs: 1200, durationMs: 10000, loopCount: 0 }), "skip");
  assert.equal(classifyShortsWatch({ watchMs: 2000, durationMs: 0, loopCount: 0 }), "skip");
  assert.equal(classifyShortsWatch({ watchMs: 4000, durationMs: 0, loopCount: 0 }), "partial");
});

test("createShortsTelemetry tracks playback time, loops, skips, stalled loads, source tags, and onFinalize isolation", () => {
  const sent: Array<{ events: ShortsWatchEventInput[]; keepalive: boolean }> = [];
  const finalized: ShortsWatchEventInput[] = [];
  const telemetry = createShortsTelemetry({
    source: "detail",
    batchSize: 8,
    flushIntervalMs: 0,
    onFinalize: (event) => {
      finalized.push(event);
      (event as { videoId: string }).videoId = "mutated";
      if (finalized.length === 1) throw new Error("observer error");
    },
    send: (events, options) => { sent.push({ events, keepalive: options.keepalive }); },
  });

  // Stalled load (never presented, no timeupdate) must not emit or call onFinalize.
  telemetry.activate("stalled-load", 20);
  telemetry.activate("rapid-skip", 20);
  assert.equal(finalized.length, 0);

  // Presented first frame then swiped immediately -> emits skip.
  telemetry.markPresented();
  telemetry.activate("watched-loop", 10);
  assert.equal(finalized.length, 1);

  // Real playback time + pause + loop wrap -> complete with loopCount=1.
  telemetry.onTimeUpdate(0.2, 10, true);
  telemetry.onTimeUpdate(2.2, 10, true);
  telemetry.onPause();
  telemetry.onTimeUpdate(5.0, 10, false);
  telemetry.onTimeUpdate(5.0, 10, true);
  telemetry.onTimeUpdate(7.0, 10, true);
  telemetry.onTimeUpdate(9.0, 10, true);
  telemetry.onTimeUpdate(0.1, 10, true);

  // Seeking back before the end or without duration is not a loop.
  telemetry.activate("seek-back", 60);
  telemetry.onTimeUpdate(0.2, 60, true);
  telemetry.onTimeUpdate(1.8, 60, true);
  telemetry.onTimeUpdate(0.1, 60, true);

  telemetry.activate("unknown-duration");
  telemetry.onTimeUpdate(0.2, undefined, true);
  telemetry.onTimeUpdate(2.2, undefined, true);
  telemetry.onTimeUpdate(0.1, undefined, true);

  telemetry.dispose();

  assert.equal(finalized.length, 4);
  assert.equal(sent.length, 1);
  assert.equal(sent[0].keepalive, true);
  assert.deepEqual(sent[0].events, [
    { videoId: "rapid-skip", source: "detail", kind: "skip", watchMs: 0, durationMs: 20000 },
    { videoId: "watched-loop", source: "detail", kind: "complete", watchMs: 6000, durationMs: 10000, loopCount: 1 },
    { videoId: "seek-back", source: "detail", kind: "skip", watchMs: 1600, durationMs: 60000 },
    { videoId: "unknown-duration", source: "detail", kind: "skip", watchMs: 2000 },
  ]);
});

import assert from "node:assert/strict";
import test from "node:test";
import { classifyShortsWatch, createShortsTelemetry } from "../sdk/src/shorts/telemetry.ts";
import type { ShortsWatchEventInput } from "../sdk/src/videos.ts";

test("classifyShortsWatch categorizes complete, loop, partial, and skip sessions", () => {
  assert.equal(classifyShortsWatch({ watchMs: 1000, durationMs: 10000, loopCount: 1 }), "complete");
  assert.equal(classifyShortsWatch({ watchMs: 8500, durationMs: 10000, loopCount: 0 }), "complete");
  assert.equal(classifyShortsWatch({ watchMs: 5000, durationMs: 10000, loopCount: 0 }), "partial");
  assert.equal(classifyShortsWatch({ watchMs: 1200, durationMs: 10000, loopCount: 0 }), "skip");
  assert.equal(classifyShortsWatch({ watchMs: 2000, durationMs: 0, loopCount: 0 }), "skip");
  assert.equal(classifyShortsWatch({ watchMs: 4000, durationMs: 0, loopCount: 0 }), "partial");
});

test("createShortsTelemetry tracks real playback time, loops, rapid post-frame skips, and ignores stalled loads", () => {
  const sent: Array<{ events: ShortsWatchEventInput[]; keepalive: boolean }> = [];
  const telemetry = createShortsTelemetry({
    batchSize: 8,
    flushIntervalMs: 0,
    send: (events, options) => {
      sent.push({ events, keepalive: options.keepalive });
    },
  });

  // 1) Stalled load (never presented, no timeupdate) must not emit an event.
  telemetry.activate("stalled-load", 20);
  telemetry.activate("rapid-skip", 20);

  // 2) Presented first frame then swiped immediately -> emits skip.
  telemetry.markPresented();
  telemetry.activate("watched-loop", 10);

  // 3) Real playback time + pause + loop wrap -> emits complete with loopCount=1.
  telemetry.onTimeUpdate(0.2, 10, true);
  telemetry.onTimeUpdate(2.2, 10, true); // +2.0s
  telemetry.onPause();
  telemetry.onTimeUpdate(5.0, 10, false); // paused: ignored
  telemetry.onTimeUpdate(5.0, 10, true); // baseline after resume
  telemetry.onTimeUpdate(7.0, 10, true); // +2.0s (total 4.0s)
  telemetry.onTimeUpdate(9.0, 10, true); // +2.0s (total 6.0s)
  telemetry.onTimeUpdate(0.1, 10, true); // wrapped to start after reaching the end -> loopCount=1

  // 4) Replaying or seeking back to the head before the end is not a loop.
  telemetry.activate("seek-back", 60);
  telemetry.onTimeUpdate(0.2, 60, true);
  telemetry.onTimeUpdate(1.8, 60, true); // +1.6s
  telemetry.onTimeUpdate(0.1, 60, true); // back to start at 3% of the video

  // 5) Without a known duration a jump to the head cannot be a loop.
  telemetry.activate("unknown-duration");
  telemetry.onTimeUpdate(0.2, undefined, true);
  telemetry.onTimeUpdate(2.2, undefined, true); // +2.0s
  telemetry.onTimeUpdate(0.1, undefined, true);

  telemetry.dispose();

  assert.equal(sent.length, 1);
  assert.equal(sent[0].keepalive, true);
  assert.deepEqual(sent[0].events, [
    { videoId: "rapid-skip", kind: "skip", watchMs: 0, durationMs: 20000 },
    { videoId: "watched-loop", kind: "complete", watchMs: 6000, durationMs: 10000, loopCount: 1 },
    { videoId: "seek-back", kind: "skip", watchMs: 1600, durationMs: 60000 },
    { videoId: "unknown-duration", kind: "skip", watchMs: 2000 },
  ]);
});

test("createShortsTelemetry tags events with configured source when provided", () => {
  const sent: ShortsWatchEventInput[] = [];
  const telemetry = createShortsTelemetry({
    source: "detail",
    batchSize: 8,
    flushIntervalMs: 0,
    send: (events) => {
      sent.push(...events);
    },
  });

  telemetry.activate("detail-v1", 20);
  telemetry.onTimeUpdate(0, 20, true);
  telemetry.onTimeUpdate(2, 20, true);
  telemetry.onTimeUpdate(4, 20, true);
  telemetry.dispose();

  assert.deepEqual(sent, [
    { videoId: "detail-v1", source: "detail", kind: "partial", watchMs: 4000, durationMs: 20000 },
  ]);
});

test("createShortsTelemetry invokes onFinalize immediately with an isolated event copy and tolerates observer errors", () => {
  const finalized: ShortsWatchEventInput[] = [];
  const sent: ShortsWatchEventInput[] = [];
  const telemetry = createShortsTelemetry({
    batchSize: 8,
    flushIntervalMs: 0,
    onFinalize: (event) => {
      finalized.push(event);
      (event as { videoId: string }).videoId = "mutated";
      if (finalized.length === 1) {
        throw new Error("observer error");
      }
    },
    send: (events) => {
      sent.push(...events);
    },
  });

  // Stalled load never invokes onFinalize.
  telemetry.activate("stalled-v", 10);
  telemetry.activate("v-1", 10);
  assert.equal(finalized.length, 0);

  // Moving away from presented v-1 invokes onFinalize synchronously before any flush.
  telemetry.markPresented();
  telemetry.onTimeUpdate(0.2, 10, true);
  telemetry.onTimeUpdate(2.5, 10, true);
  telemetry.onTimeUpdate(4.5, 10, true);
  telemetry.activate("v-2", 10);
  assert.equal(finalized.length, 1);
  assert.equal(sent.length, 0);

  // finalizeCurrent also invokes onFinalize before send.
  telemetry.markPresented();
  telemetry.flush({ finalizeCurrent: true });
  assert.equal(finalized.length, 2);
  assert.deepEqual(sent, [
    { videoId: "v-1", kind: "partial", watchMs: 4300, durationMs: 10000 },
    { videoId: "v-2", kind: "skip", watchMs: 0, durationMs: 10000 },
  ]);
});

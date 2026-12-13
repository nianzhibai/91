import assert from "node:assert/strict";
import test from "node:test";
import {
  createClient,
  APIResponseError,
  UnauthorizedError,
  ConfigConflictError,
  isAPIErrorStatus,
  hasAPIErrorCode,
} from "../sdk/src/index";

const original = { id: "original", label: "原画", kind: "original", protocol: "file", status: "ready", url: "/p/upload/demo" };

test("independent clients isolate origins/credentials and reject unsafe or foreign targets", async () => {
  const calls: { url: string; init?: RequestInit }[] = [];
  const fetch: typeof globalThis.fetch = async (url, init) => { calls.push({ url: String(url), init }); return Response.json({ authenticated: true }); };
  const first = createClient({ baseURL: "https://one.example/", fetch });
  const second = createClient({ baseURL: "https://two.example", fetch });
  await first.auth.login("owner", "secret");
  await second.auth.me();
  assert.deepEqual(calls.map(c => c.url), ["https://one.example/api/auth/login", "https://two.example/api/auth/me"]);
  assert.ok(calls.every(c => c.init?.credentials === "include"));
  assert.equal(first.resourceURL("/p/thumb/a?v=1"), "https://one.example/p/thumb/a?v=1");
  assert.equal(first.resourceURL("https://cdn.example/video.mp4"), "https://cdn.example/video.mp4");

  for (const baseURL of ["file:///tmp", "https://owner:secret@example.com", "https://example.com/prefix", "https://example.com/?token=x"]) {
    assert.throws(() => createClient({ baseURL }));
  }
  let called = false;
  const guarded = createClient({ baseURL: "https://api.example", fetch: async () => { called = true; return Response.json({}); } });
  for (const path of ["//other.example/api", "/\\other.example/api", "/\n/other.example/api", "https://other.example/api"]) {
    await assert.rejects(guarded.http.request(path));
  }
  await assert.rejects(guarded.playback.resolve("https://other.example/api/video/a/playback"));
  assert.throws(() => guarded.resourceURL("javascript:alert(1)"));
  assert.equal(called, false);
});

test("HTTP errors, ETag config conflicts, and empty/untyped JSON responses preserve protocol semantics", async () => {
  const client = createClient({ fetch: async () => Response.json({ code: "forbidden", error: "Administrator required" }, { status: 403 }) });
  await assert.rejects(client.admin.listUsers(), error => {
    assert.ok(error instanceof APIResponseError);
    assert.equal(isAPIErrorStatus(error, 403), true);
    assert.equal(hasAPIErrorCode(error, "forbidden", 403), true);
    assert.equal(hasAPIErrorCode(error, "forbidden", 409), false);
    assert.equal(error.message, "Administrator required");
    return true;
  });
  await assert.rejects(createClient({ fetch: async () => new Response("unauthorized", { status: 401 }) }).videos.list(1, 12), UnauthorizedError);

  const cfgCalls: RequestInit[] = [];
  const cfgClient = createClient({ baseURL: "https://api.example", fetch: async (_url, init) => {
    cfgCalls.push(init!);
    return init?.method === "PUT"
      ? Response.json({ error: "Changed" }, { status: 409 })
      : new Response("server: {}\n", { headers: { ETag: '"revision-1"' } });
  } });
  const doc = await cfgClient.admin.getConfigYAML();
  assert.equal(doc.version, "revision-1");
  await assert.rejects(cfgClient.admin.updateConfigYAML(doc.content, doc.version), ConfigConflictError);
  assert.equal(new Headers(cfgCalls[1].headers).get("If-Match"), '"revision-1"');

  assert.equal(await createClient({ fetch: async () => new Response(null, { status: 204 }) }).admin.hideVideo("demo"), undefined);
  assert.deepEqual(await createClient({ fetch: async () => new Response('{"items":[],"total":0}') }).videos.list(1, 12), { items: [], total: 0 });
});

test("uploads preserve multipart boundaries and binary bodies, and playback validates duplicate sources", async () => {
  const calls: { url: string; init: RequestInit }[] = [];
  const client = createClient({ fetch: async (url, init) => { calls.push({ url: String(url), init: init! }); return Response.json({}); } });
  const file = new File(["sample"], "sample.mp4", { type: "video/mp4" });
  await client.admin.uploadVideo({ file, title: "Sample", tags: ["one", "two"] });
  assert.ok(calls[0].init.body instanceof FormData);
  assert.deepEqual(calls[0].init.body.getAll("tags"), ["one", "two"]);
  assert.equal(new Headers(calls[0].init.headers).has("Content-Type"), false);
  await client.admin.putBackupUploadChunk("session", 0, file);
  assert.equal(calls[1].init.body, file);
  assert.equal(new Headers(calls[1].init.headers).get("Content-Type"), "application/octet-stream");

  const playbackClient = createClient({ baseURL: "https://api.example", fetch: async () => new Response(JSON.stringify({ sources: [original] })) });
  assert.deepEqual((await playbackClient.playback.get("video/one", { refresh: true })).sources, [original]);
  await assert.rejects(createClient({ fetch: async () => Response.json({ sources: [original, original] }) }).playback.get("demo"), /无效数据/);
});

test("retries apply once to transient reads, never to writes, and abort/timeout interrupt headers and streaming bodies", { timeout: 5000 }, async (t) => {
  let reads = 0;
  const flaky = createClient({ fetch: async () => (++reads === 1 ? new Response("busy", { status: 503 }) : Response.json({ items: [], total: 0 })) });
  assert.deepEqual(await flaky.videos.list(1, 12), { items: [], total: 0 });
  assert.equal(reads, 2);

  let writes = 0;
  const failing = createClient({ fetch: async () => { writes++; return new Response("unavailable", { status: 503 }); } });
  await assert.rejects(failing.admin.createTag("demo"));
  assert.equal(writes, 1);

  let abortedCalls = 0;
  const preAborted = new AbortController();
  preAborted.abort();
  await assert.rejects(createClient({ fetch: async () => { abortedCalls++; return Response.json({}); } }).videos.list(1, 12, {}, { signal: preAborted.signal }), { name: "AbortError" });
  assert.equal(abortedCalls, 0);

  const stalledBodyFetch: typeof globalThis.fetch = async (_url, init) => {
    const body = new ReadableStream({ start(c) { init!.signal!.addEventListener("abort", () => c.error(init!.signal!.reason)); } });
    return new Response(body, { headers: { "Content-Type": "application/json" } });
  };
  const bodyAbort = new AbortController();
  const bodyRead = createClient({ fetch: stalledBodyFetch }).videos.list(1, 12, {}, { signal: bodyAbort.signal });
  await new Promise((resolve) => setImmediate(resolve));
  bodyAbort.abort();
  await assert.rejects(bodyRead, { name: "AbortError" });

  t.mock.timers.enable({ apis: ["setTimeout"] });
  const timedOut = createClient({ fetch: stalledBodyFetch }).admin.listLogs();
  await new Promise((resolve) => setImmediate(resolve));
  t.mock.timers.tick(15_000);
  await assert.rejects(timedOut, { name: "TimeoutError" });
});

test("SSE streams, QR logins, frontend uploads, and setReaction 2-arg/3-arg calls use expected protocols", async (t) => {
  const prevES = Object.getOwnPropertyDescriptor(globalThis, "EventSource");
  const esCalls: { url: string; init?: EventSourceInit }[] = [];
  class FakeEventSource {
    constructor(url: string, init?: EventSourceInit) { esCalls.push({ url, init }); }
    addEventListener() {}
    close() {}
  }
  Object.defineProperty(globalThis, "EventSource", { configurable: true, value: FakeEventSource });
  t.after(() => { if (prevES) Object.defineProperty(globalThis, "EventSource", prevES); else Reflect.deleteProperty(globalThis, "EventSource"); });

  const calls: { url: string; method: string; body: unknown; type: string | null }[] = [];
  const client = createClient({ baseURL: "https://api.example", fetch: async (input, init) => {
    calls.push({ url: String(input), method: init?.method || "GET", body: init?.body, type: new Headers(init?.headers).get("Content-Type") });
    return Response.json({ reaction: "like", likes: 1, dislikes: 0, state: "waiting", intervalMs: 2000, frontends: [] });
  } });

  client.admin.subscribeDriveSnapshots("drive/one", () => {}, () => {}, () => {}).close();
  assert.deepEqual(esCalls, [{ url: "https://api.example/admin/api/drives/drive%2Fone/events", init: { withCredentials: true } }]);

  await client.admin.startDriveLogin("p115");
  await client.frontend.upload(new Blob(["archive"]));
  await client.videos.setReaction("vid/1", "like");
  await client.videos.setReaction("vid/1", "legacy-visit", "dislike");
  assert.deepEqual(calls.map(c => [c.method, c.url, c.type]), [
    ["POST", "https://api.example/admin/api/drive-logins", "application/json"],
    ["POST", "https://api.example/admin/api/frontend/upload", "application/gzip"],
    ["PUT", "https://api.example/api/video/vid%2F1/reaction", "application/json"],
    ["PUT", "https://api.example/api/video/vid%2F1/reaction", "application/json"],
  ]);
  assert.deepEqual(JSON.parse(String(calls[2].body)), { reaction: "like" });
  assert.deepEqual(JSON.parse(String(calls[3].body)), { visitId: "legacy-visit", reaction: "dislike" });
});

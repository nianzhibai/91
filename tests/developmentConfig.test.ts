import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { parse, parseDocument } from "yaml";

const root = fileURLToPath(new URL("..", import.meta.url));
const prepare = join(root, "scripts/prepare-dev-config.mjs");
const template = join(root, "backend/config.example.yaml");
const launcher = join(root, "start.sh");

test("prepare-dev-config isolates defaults, preserves edits, and rejects invalid inputs without clobbering", (t) => {
  const directory = mkdtempSync(join(tmpdir(), "91-dev-config-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const path = join(directory, "config.dev.yaml");
  const prepareConfig = (port: string) => {
    const result = spawnSync(process.execPath, [prepare, template, path, port], { encoding: "utf8" });
    assert.equal(result.status, 0, result.stderr);
    return parse(readFileSync(path, "utf8"));
  };
  const first = prepareConfig("9192");
  assert.equal(first.server.listen, "127.0.0.1:9192");
  assert.deepEqual(first.storage, { data_dir: "./data-dev", db_dir: "" });
  assert.equal(statSync(path).mode & 0o777, 0o600);

  const edited = parseDocument(readFileSync(path, "utf8"));
  edited.setIn(["preview", "enabled"], false);
  writeFileSync(path, edited.toString());
  const second = prepareConfig("19292");
  assert.equal(second.server.listen, "127.0.0.1:19292");
  assert.equal(second.preview.enabled, false);

  const invalidPath = join(directory, "broken.yaml");
  writeFileSync(invalidPath, "server: [\n");
  for (const port of ["9192", "0", "65536", "abc"]) {
    assert.notEqual(spawnSync(process.execPath, [prepare, template, invalidPath, port], { encoding: "utf8" }).status, 0);
    assert.equal(readFileSync(invalidPath, "utf8"), "server: [\n");
  }
});

test("development launcher refuses to stop or restart another service occupying its port", async (t) => {
  const child = spawn(process.execPath, ["-e", `const s = require('node:http').createServer((_q, r) => r.end('ok')); s.listen(0, '127.0.0.1', () => console.log(s.address().port));`], { stdio: ["ignore", "pipe", "inherit"] });
  t.after(() => child.kill());
  const lines = createInterface({ input: child.stdout! });
  const [port] = await once(lines, "line");
  lines.close();
  for (const action of ["start", "--stop"]) {
    const res = spawnSync("bash", [launcher, action], {
      env: { ...process.env, FRONTEND_PORT: String(port), BACKEND_PORT: port === "9192" ? "9193" : "9192" },
      encoding: "utf8", timeout: 5000,
    });
    assert.notEqual(res.status, 0);
    assert.equal(await (await fetch(`http://127.0.0.1:${port}/`)).text(), "ok");
  }
});

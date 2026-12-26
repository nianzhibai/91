import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, lstatSync, mkdirSync, readFileSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { parse } from "yaml";
import { fixture, freshDeployment, requiresCompose, script, service, succeeded } from "./helpers/dockerDeploymentFixture.ts";

function selfUpdatingManager(t: TestContext, f = fixture(t)) {
  const manager = join(f.root, "91-docker.sh"), download = join(f.root, "downloaded-script.sh");
  const original = readFileSync(script, "utf8"), updated = original + "\n# Updated fixture\n";
  writeFileSync(manager, original, { mode: 0o640 });
  writeFileSync(download, updated);
  writeFileSync(join(f.root, "bin/curl"), `#!${process.execPath}
const { readFileSync, writeFileSync, copyFileSync } = require("node:fs"), { join } = require("node:path");
const root = process.env.TEST_DEPLOYMENT, args = process.argv.slice(2), p = join(root, "engine.json");
const state = JSON.parse(readFileSync(p, "utf8")); state.calls.push(["script-download", ...args]); writeFileSync(p, JSON.stringify(state));
const out = args[args.indexOf("-o") + 1];
if (process.env.TEST_DOWNLOAD_FAIL === "1") { writeFileSync(out, "partial"); process.exit(22); }
copyFileSync(join(root, "downloaded-script.sh"), out);
`, { mode: 0o755 });
  return {
    ...f, manager, download, original, updated,
    runManager(args: string[], overrides: Record<string, string> = {}, path = manager) {
      return spawnSync("bash", [path, ...args], { cwd: f.root, encoding: "utf8", timeout: 15_000, input: "7\n", env: { ...f.env, SELF_UPDATE: "1", VIDEO_SKIP_SELF_UPDATE: "0", DOCKER_SCRIPT_URL: "", ...overrides } });
    },
  };
}

test("script self-update replaces once preserving args, permissions, and symlinks", requiresCompose, (t) => {
  const f = selfUpdatingManager(t);
  const link = join(f.root, "manager link.sh");
  symlinkSync(f.manager, link);
  const before = statSync(f.manager);
  succeeded(f.runManager(["update", "--image", "ghcr.io/example/91:v-next"], { DOCKER_SCRIPT_URL: "https://mirror.example/91-docker.sh", COMPOSE_PROJECT_NAME: "self-proj" }, link));
  assert.equal(lstatSync(link).isSymbolicLink(), true);
  assert.equal(readFileSync(f.manager, "utf8"), f.updated);
  assert.equal(statSync(f.manager).mode, before.mode);
  assert.equal(f.state().calls.filter(a => a[0] === "script-download").length, 1);
  assert.equal(f.state().starts[0].name, "self-proj");
  assert.equal(f.state().starts[0].services[service].image, "ghcr.io/example/91:v-next");
});

test("script self-update falls back safely on bad downloads and skips when disabled or non-update", requiresCompose, (t) => {
  for (const [label, body, fail] of [["download failure", "", "1"], ["invalid syntax", "#!/bin/bash\nif then\n", "0"], ["not a script", "Not Found\n", "0"]] as const) {
    const f = selfUpdatingManager(t);
    if (body) writeFileSync(f.download, body);
    succeeded(f.runManager(["update"], { TEST_DOWNLOAD_FAIL: fail }));
    assert.equal(readFileSync(f.manager, "utf8"), f.original, label);
    assert.equal(f.state().starts.length, 1, label);
  }
  const f = selfUpdatingManager(t);
  succeeded(f.runManager(["update"], { VIDEO_SKIP_SELF_UPDATE: "1" }));
  succeeded(f.runManager(["reset-password"]));
  assert.equal(f.state().calls.some(a => a[0] === "script-download"), false);
});

test("uninstall deletes owned data, custom compose/overlays, symlinks, and named volumes while keeping external mounts", requiresCompose, (t) => {
  const f = fixture(t);
  const config = parse(readFileSync(f.target, "utf8"));
  config.services[service].volumes.push("./library:/videos:ro");
  writeFileSync(f.target, JSON.stringify(config));
  mkdirSync(join(f.root, "storage")); mkdirSync(join(f.root, "library"));
  writeFileSync(join(f.root, "storage/db"), "owned");
  writeFileSync(join(f.root, "library/video.mp4"), "external");
  symlinkSync(join(f.root, "storage"), join(f.root, "data"), "dir");
  writeFileSync(join(f.root, ".env"), "WEB_PORT=9191\n");
  writeFileSync(`${f.target}.bak-20261018.123456`, "bak");

  succeeded(f.run(["uninstall"]));
  const down = f.state().calls.find(a => a.includes("down"))!;
  assert.deepEqual(down.slice(down.indexOf("down")), ["down", "--remove-orphans", "--volumes", "--rmi", "all"]);
  for (const p of [f.target, join(f.root, "storage"), join(f.root, ".env")]) assert.equal(existsSync(p), false, p);
  assert.deepEqual(f.backups(), []);
  assert.equal(readFileSync(join(f.root, "library/video.mp4"), "utf8"), "external");

  // Remote named-volume uninstall succeeds without host bind cleanup.
  const remote = fixture(t);
  const rc = parse(readFileSync(remote.target, "utf8"));
  rc.services[service].volumes = ["app-data:/opt/91/data"];
  rc.volumes = { "app-data": {} };
  writeFileSync(remote.target, JSON.stringify(rc));
  succeeded(remote.run(["uninstall"], { DOCKER_HOST: "ssh://docker-host" }));
  assert.equal(existsSync(remote.target), false);
});

test("uninstall rejects unsafe/remote bind paths, held locks, missing deployments, and preserves files on failure", requiresCompose, (t) => {
  for (const storage of ["/", ".", "./unsafe-link"]) {
    const f = fixture(t);
    const cfg = parse(readFileSync(f.target, "utf8"));
    cfg.services[service].volumes = [`${storage}:/opt/91/data`];
    writeFileSync(f.target, JSON.stringify(cfg));
    if (storage === "./unsafe-link") symlinkSync(f.root, join(f.root, "unsafe-link"), "dir");
    assert.notEqual(f.run(["uninstall"]).status, 0);
    assert.equal(f.state().uninstalls, undefined);
  }
  const remote = fixture(t);
  assert.notEqual(remote.run(["uninstall"], { DOCKER_HOST: "ssh://docker-host" }).status, 0);
  assert.equal(remote.state().uninstalls, undefined);

  const locked = fixture(t);
  assert.notEqual(locked.functions('exec {L}< "$TEST_DEPLOYMENT"; flock -n "$L"; bash "$1" uninstall').status, 0);
  assert.equal(existsSync(locked.target), true);

  const failed = fixture(t);
  mkdirSync(join(failed.root, "data"));
  writeFileSync(join(failed.root, "data/db"), "keep");
  failed.changeState({ uninstallExit: 23 });
  assert.equal(failed.run(["uninstall"]).status, 23);
  assert.equal(readFileSync(join(failed.root, "data/db"), "utf8"), "keep");
  assert.notEqual(freshDeployment(t).run(["uninstall"]).status, 0);
});

test("password reset and frontend management delegate to running container without modifying deployment", requiresCompose, (t) => {
  const f = fixture(t);
  const original = readFileSync(f.target, "utf8");
  succeeded(f.run(["frontend", "install", "--repository", "owner/web", "--version", "v1.2.0"]));
  succeeded(f.run(["reset-password"], {}, "7\n"));
  assert.equal(f.state().resetInput, "7");
  assert.equal(readFileSync(f.target, "utf8"), original);
  assert.deepEqual(f.state().starts, []);

  f.changeState({ resetExit: 23 });
  assert.equal(f.run(["reset-password"], {}, "7\n").status, 23);
  f.changeState({ existingContainer: false, resetExit: 0 });
  assert.notEqual(f.run(["reset-password"]).status, 0);
  assert.notEqual(freshDeployment(t).run(["reset-password"]).status, 0);
});

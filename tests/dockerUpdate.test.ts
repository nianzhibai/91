import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import test from "node:test";
import { fixture, freshDeployment, oldImage, requiresCompose, script, service, succeeded } from "./helpers/dockerDeploymentFixture.ts";

test("CLI syntax, help, and invalid/retired arguments never invoke Docker or create files", requiresCompose, (t) => {
  succeeded(spawnSync("bash", ["-n", script], { encoding: "utf8" }));
  const f = freshDeployment(t);
  succeeded(f.run());
  for (const action of ["install", "update", "uninstall", "reset-password", "gpu"]) succeeded(f.run([action, "--help"]));
  for (const args of [
    ["telegram"], ["gpu", "nvidia"], ["gpu", "--image", "main"], ["reset-password", "--image", "main"],
    ["install", "--image"], ["install", "--port", "8181"], ["--image", "main"], ["configure"],
  ]) {
    assert.notEqual(f.run(args).status, 0, args.join(" "));
  }
  assert.equal(existsSync(f.target), false);
  assert.deepEqual(f.state().calls, []);
});

test("install deploys defaults and tag shorthands while honoring custom overlays and refusing conflicts", requiresCompose, (t) => {
  const f = freshDeployment(t);
  succeeded(f.run(["install"]));
  const s = f.raw().services[service];
  assert.equal(s.image, "ghcr.io/nianzhibai/91:stable");
  assert.equal(s.environment.VIDEO_RESTART_MANAGED, "true");
  assert.equal(f.raw().services["telegram-bot-api"], undefined);
  assert.equal(statSync(f.target).mode & 0o777, 0o600);
  assert.notEqual(f.run(["install"]).status, 0);

  // Tag shorthand & custom overlay via .env.
  const custom = freshDeployment(t);
  writeFileSync(join(custom.root, "custom.yml"), 'name: new-project\nservices:\n  "91":\n    ports: !override ["8183:9191"]\n');
  writeFileSync(join(custom.root, ".env"), "COMPOSE_FILE=application.yml:custom.yml\n");
  succeeded(custom.run(["install", "--image", "main"]));
  assert.equal(existsSync(join(custom.root, "application.yml")), true);
  assert.equal(custom.state().starts[0].services[service].image, "ghcr.io/nianzhibai/91:main");
  assert.equal(custom.state().starts[0].services[service].ports[0].published, "8183");

  // Rejects concurrent file appearance and existing orphan containers.
  const orphan = freshDeployment(t);
  orphan.changeState({ existingContainer: true });
  assert.notEqual(orphan.run(["install"]).status, 0);
  const raced = freshDeployment(t);
  raced.changeState({ createConfigDuringPull: true });
  assert.notEqual(raced.run(["install"]).status, 0);

  // Failed first startup keeps config/data for retry.
  const retry = freshDeployment(t);
  retry.changeState({ failStart: true });
  assert.notEqual(retry.run(["install"]).status, 0);
  assert.equal(existsSync(retry.target), true);
  retry.changeState({ failStart: false, existingContainer: true });
  succeeded(retry.run(["update"]));
});

test("update preserves custom YAML/env/GPU settings, rejects missing/corrupt inputs, and rolls back failed starts", requiresCompose, (t) => {
  const f = fixture(t);
  writeFileSync(f.target, `name: \${STACK_NAME:-private-stack}
services:
  "91":
    image: \${VIDEO_IMAGE:-ghcr.io/nianzhibai/91:stable}
    container_name: customized-name
    ports: ["127.0.0.1:\${WEB_PORT:-8181}:9191"]
    volumes: ["./private data:/opt/91/data"]
    env_file: ./service.env
    environment: {CUSTOM: "\${LOCAL_VALUE:-keep}", ESCAPED: "$$TOKEN"}
    runtime: nvidia
  sidecar:
    image: busybox:1
`);
  writeFileSync(join(f.root, "service.env"), "PRIVATE_SECRET=not-for-compose\n");
  succeeded(f.functions('detect_host_gpu() { exit 92; }; main update'));
  const text = readFileSync(f.target, "utf8");
  assert.match(text, /\$\{WEB_PORT:-8181\}/);
  assert.match(text, /\$\$TOKEN/);
  assert.doesNotMatch(text, /not-for-compose/);
  const { services } = f.raw();
  assert.equal(services[service].runtime, "nvidia");
  assert.ok(services.sidecar);
  assert.partialDeepStrictEqual(f.state().starts[0].services[service].volumes, [
    { type: "bind", source: join(f.root, "private data"), target: "/opt/91/data" },
  ]);

  // Pull failure & concurrent edit leave config untouched.
  for (const scenario of ["pull", "concurrent"] as const) {
    const u = fixture(t);
    const before = readFileSync(u.target, "utf8");
    u.changeState(scenario === "pull" ? { failPull: true } : { changeDuringPull: true });
    assert.notEqual(u.run(["update"]).status, 0);
    assert.equal(readFileSync(u.target, "utf8"), scenario === "concurrent" ? `# concurrent edit\n${before}` : before);
    assert.deepEqual(u.state().starts, []);
  }

  // Startup failure rolls back original bytes and previous image.
  const rb = fixture(t);
  const original = readFileSync(rb.target, "utf8");
  rb.changeState({ failStart: true });
  assert.notEqual(rb.run(["update"], { TEST_READY_GPU: "nvidia" }).status, 0);
  assert.equal(readFileSync(rb.target, "utf8"), original);
  assert.equal(rb.state().starts.length, 2);
  assert.equal(rb.state().starts[1].services[service].image, oldImage);
});

test("missing jq is auto-installed with sudo when needed and aborts cleanly on failure", requiresCompose, (t) => {
  const mkJq = () => {
    const f = fixture(t);
    const bin = join(f.root, "bin"), log = join(f.root, "pkgs.jsonl");
    const realJq = spawnSync("bash", ["-c", "command -v jq"], { encoding: "utf8" }).stdout.trim();
    const inst = `#!${process.execPath}
const { appendFileSync, writeFileSync } = require("node:fs"), { basename, join } = require("node:path"), { spawnSync } = require("node:child_process");
const mgr = basename(process.argv[1]), args = process.argv.slice(2);
appendFileSync(process.env.TEST_PKG_LOG, JSON.stringify({mgr, args}) + "\\n");
if (mgr === "sudo") process.exit(spawnSync(args[0], args.slice(1), { stdio: "inherit" }).status ?? 1);
if (process.env.TEST_INSTALL_FAIL === "1") process.exit(1);
if (!args.includes("update")) writeFileSync(join(process.env.TEST_DEPLOYMENT, "bin/jq"), "#!/bin/sh\\nexec \\"$TEST_REAL_JQ\\" \\"$@\\"\\n", {mode: 0o755});
`;
    for (const n of ["apt-get", "apk", "sudo"]) writeFileSync(join(bin, n), inst, { mode: 0o755 });
    const setup = `command() { if [[ "$1" == -v ]]; then case "$2" in jq) [[ -x "$TEST_DEPLOYMENT/bin/jq" ]] || return 1 ;; apt-get|apk) [[ "$2" == "$TEST_PKG_MGR" ]]; return ;; sudo) [[ "$TEST_HAVE_SUDO" == 1 ]]; return ;; esac; fi; builtin command "$@"; }; id() { printf '%s\\n' "$TEST_UID"; }`;
    return {
      ...f,
      calls: () => (existsSync(log) ? readFileSync(log, "utf8").trim().split("\n").map(l => JSON.parse(l)) : []),
      runJq: (overrides: Record<string, string> = {}) => f.functions(`${setup}\ndetect_host_gpu() { GPU_CHOICES="[]"; }; main update`, { TEST_PKG_LOG: log, TEST_PKG_MGR: "apt-get", TEST_REAL_JQ: realJq, TEST_UID: "1000", TEST_HAVE_SUDO: "1", ...overrides }),
    };
  };
  const ok = mkJq();
  succeeded(ok.runJq());
  assert.ok(ok.calls().some(c => c.mgr === "sudo") && ok.calls().some(c => c.mgr === "apt-get"));
  assert.equal(ok.state().starts.length, 1);

  const fail = mkJq();
  assert.notEqual(fail.runJq({ TEST_INSTALL_FAIL: "1" }).status, 0);
  assert.deepEqual(fail.state().starts, []);
});

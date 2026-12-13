import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, renameSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";
import { parse } from "yaml";

const repository = fileURLToPath(new URL("../", import.meta.url));
const script = join(repository, "91-docker.sh");
const service = "91";
const oldImage = `sha256:${"a".repeat(64)}`;
const newImage = `sha256:${"b".repeat(64)}`;
const oldTelegramImage = `sha256:${"c".repeat(64)}`;
const vaapiDevice = "/dev/dri/renderD128";
const nvidiaDevice = "GPU-11111111-1111-1111-1111-111111111111";
const secondNvidiaGPU = { mode: "nvidia" as const, device: "GPU-22222222-2222-2222-2222-222222222222", label: "NVIDIA RTX 4090" };
type GPUChoice = { mode: "vaapi" | "nvidia" | "rockchip"; device: string; label: string; devices?: string[] };
const defaultGPUs: Record<string, GPUChoice> = {
  rockchip: { mode: "rockchip", device: "/dev/mpp_service", label: "Rockchip MPP / RGA", devices: ["/dev/mpp_service", "/dev/dri", "/dev/dma_heap", "/dev/rga"] },
  vaapi: { mode: "vaapi", device: vaapiDevice, label: "Intel GPU" },
  nvidia: { mode: "nvidia", device: nvidiaDevice, label: "NVIDIA RTX 4060" },
};
const dockerPath = spawnSync("bash", ["-c", "command -v docker"], { encoding: "utf8" }).stdout?.trim();
const composeHelp = dockerPath && spawnSync(dockerPath, ["compose", "config", "--help"], { encoding: "utf8" });
const hasCompose = composeHelp && composeHelp.status === 0 && composeHelp.stdout.includes("--no-env-resolution");
const hasJq = spawnSync("jq", ["--version"]).status === 0;
const requiresCompose = { skip: !hasJq || !hasCompose ? "jq and Docker Compose with raw config support are required" : false };
const requiresMigration = { skip: requiresCompose.skip || (spawnSync("python3", ["-c", "import yaml"]).status !== 0 && "Python PyYAML is required") };

type EngineState = {
  pulled: boolean;
  calls: string[][];
  starts: any[];
  failPull?: boolean;
  failStart?: boolean;
  failRollback?: boolean;
  changeDuringPull?: boolean;
  existingContainer?: boolean;
  localImageChanged?: boolean;
  createConfigDuringPull?: boolean;
  resetExit?: number;
  resetInput?: string;
  uninstalls?: any[];
  uninstallExit?: number;
  missingCurrentTemplates?: boolean;
  oldDatabaseFilename?: string;
  newDatabaseFilename?: string;
  info: { Runtimes: Record<string, unknown>; OperatingSystem: string; SecurityOptions?: string[] };
};

const dockerProbe = `#!${process.execPath}
const { readFileSync, readSync, writeFileSync, copyFileSync } = require("node:fs");
const { basename, join } = require("node:path");
const { spawnSync } = require("node:child_process");
const args = process.argv.slice(2);
const root = process.env.TEST_DEPLOYMENT;
const path = join(root, "engine.json");
const state = JSON.parse(readFileSync(path, "utf8"));
state.calls.push(args);
const save = () => writeFileSync(path, JSON.stringify(state));
const output = (v) => process.stdout.write(v + "\\n");
const exit = (code = 0) => { save(); process.exit(code); };
if (args[0] === "compose") {
  let i = 1;
  while (["--project-directory", "--project-name", "-p", "-f", "--file"].includes(args[i])) i += 2;
  const cmd = args[i];
  if (cmd === "config") { save(); process.exit(spawnSync(process.env.TEST_REAL_DOCKER, args, { stdio: "inherit" }).status ?? 1); }
  if (cmd === "exec") {
    if (state.existingContainer === false) { process.stderr.write("service 91 is not running\\n"); exit(1); }
    const values = args.slice(i + 1).filter((v) => v !== "-T");
    if (["91", "video-site-91"].includes(values[0]) && values[1] === "docker-entrypoint.sh" && values[2] === "./server" && values[3] === "frontend") { output(JSON.stringify({active: "owner-web@1.2.0"})); exit(); }
    if (values.length !== 4 || !["91", "video-site-91"].includes(values[0]) || values[1] !== "docker-entrypoint.sh" || values[2] !== "./server" || values[3] !== "reset-password") exit(2);
    process.stdout.write("User ID to reset: ");
    const buf = Buffer.alloc(1); let input = "";
    while (readSync(0, buf, 0, 1, null)) { if (buf[0] === 10) break; input += buf.toString(); }
    state.resetInput = input;
    if (!input.trim()) exit(1);
    if (state.resetExit) { process.stderr.write("server rejected\\n"); exit(state.resetExit); }
    output("New password: Generated123"); exit();
  }
  if (cmd === "ps") { if (state.existingContainer !== false && args.at(-1) !== "telegram-bot-api") output("existing-container"); exit(); }
  if (cmd === "rm" || cmd === "stop") exit();
  if (cmd === "up" || cmd === "down") {
    const cfg = spawnSync(process.env.TEST_REAL_DOCKER, [...args.slice(0, i), "config", "--format", "json"], { encoding: "utf8" });
    if (cfg.status) { process.stderr.write(cfg.stderr); exit(cfg.status); }
    if (cmd === "down") { (state.uninstalls ??= []).push(JSON.parse(cfg.stdout)); exit(state.uninstallExit ?? 0); }
    state.starts.push(JSON.parse(cfg.stdout));
    exit((state.starts.length === 1 && state.failStart) || (state.starts.length > 1 && state.failRollback) ? 1 : 0);
  }
} else if (args[0] === "info") { output(args.includes("{{.OperatingSystem}}") ? state.info.OperatingSystem : JSON.stringify(state.info)); exit(); }
else if (args[0] === "context") { output("unix:///var/run/docker.sock"); exit(); }
else if (args[0] === "inspect") { output(args.at(-1) === "existing-telegram" ? process.env.TEST_OLD_TELEGRAM_IMAGE : process.env.TEST_OLD_IMAGE); exit(); }
else if (args[0] === "pull") {
  state.pulled = true;
  if (state.changeDuringPull) writeFileSync(join(root, "docker-compose.yml"), "# concurrent edit\\n" + readFileSync(join(root, "docker-compose.yml"), "utf8"));
  if (state.createConfigDuringPull) writeFileSync(join(root, "docker-compose.yml"), "# created\\nservices: {}\\n");
  exit(state.failPull ? 1 : 0);
} else if (args[0] === "image" && args.includes('{{ index .Config.Labels "io.91.database-filename" }}')) {
  output((args.at(-1) === process.env.TEST_OLD_IMAGE ? state.oldDatabaseFilename : state.newDatabaseFilename) ?? "91.db"); exit();
} else if (args[0] === "image" && args.includes('{{ index .Config.Labels "io.91.media-variant" }}')) { output(process.env.TEST_MEDIA_VARIANT ?? "standard"); exit(); }
else if (args[0] === "image") { output(state.pulled || state.localImageChanged ? process.env.TEST_NEW_IMAGE : process.env.TEST_OLD_IMAGE); exit(); }
else if (args[0] === "create") { output("template-container"); exit(); }
else if (args[0] === "cp") {
  if (state.missingCurrentTemplates && args[1].includes("/usr/local/share/91/deploy/")) exit(1);
  try { copyFileSync(join(root, "templates", basename(args[1])), args[2]); exit(); } catch { exit(1); }
} else if (args[0] === "rm") { output("template-container"); exit(); }
else if (args[0] === "run" && args.includes("/usr/local/share/91/migrate-compose.py")) {
  save();
  process.exit(spawnSync("python3", [process.env.TEST_COMPOSE_MIGRATOR, ...args.slice(args.indexOf("/usr/local/share/91/migrate-compose.py") + 1)], { stdio: "inherit" }).status ?? 1);
}
process.stderr.write("Unexpected Docker command: " + JSON.stringify(args));
exit(1);
`;

function fixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), "91-shell-docker-update-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const bin = join(root, "bin");
  mkdirSync(bin); mkdirSync(join(root, "templates"));
  const target = join(root, "docker-compose.yml");
  copyFileSync(join(repository, "docker-compose.yml"), target);
  for (const name of ["docker-compose.yml", "docker-compose.gpu-nvidia.yml", "docker-compose.gpu-vaapi.yml", "docker-compose.gpu-rockchip.yml"]) {
    copyFileSync(join(repository, name), join(root, "templates", name));
  }
  writeFileSync(join(bin, "docker"), dockerProbe, { mode: 0o755 });
  writeFileSync(join(bin, "rm"), `#!/bin/bash\nfor p in "$@"; do case "$p" in -*|"$TEST_DEPLOYMENT"/*) ;; *) exit 97 ;; esac; done\nexec /bin/rm "$@"\n`, { mode: 0o755 });
  writeFileSync(join(bin, "nvidia-smi"), `#!/bin/sh\n[ "$TEST_NVIDIA_MODE" = ready ] && printf '%s\\n' "\${TEST_NVIDIA_DEVICES:-${nvidiaDevice}, NVIDIA RTX 4060}" || exit 1\n`, { mode: 0o755 });
  writeFileSync(join(bin, "timeout"), '#!/bin/sh\n[ "$TEST_NVIDIA_MODE" = timeout ] && exit 124\nexec /usr/bin/timeout "$@"\n', { mode: 0o755 });
  const cleanEnv = Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith("COMPOSE_") && !["DOCKER_HOST", "DOCKER_CONTEXT", "STACK_NAME", "VIDEO_IMAGE", "WEB_PORT", "LOCAL_VALUE", "CUSTOM_VALUE", "PRIVATE_FROM_HOST"].includes(k)));
  const env = { ...cleanEnv, SELF_UPDATE: "0", PATH: `${bin}:${process.env.PATH ?? ""}`, TEST_DEPLOYMENT: root, TEST_COMPOSE_MIGRATOR: join(repository, "scripts/migrate-compose.py"), TEST_REAL_DOCKER: dockerPath!, TEST_OLD_IMAGE: oldImage, TEST_NEW_IMAGE: newImage, TEST_OLD_TELEGRAM_IMAGE: oldTelegramImage, TEST_GPU_CHOICES: "[]", TEST_NVIDIA_MODE: "none" };
  const stateFile = join(root, "engine.json");
  writeFileSync(stateFile, JSON.stringify({ pulled: false, calls: [], starts: [], info: { Runtimes: { nvidia: {} }, OperatingSystem: "Debian" } } satisfies EngineState));
  return {
    root, target, env,
    state: () => JSON.parse(readFileSync(stateFile, "utf8")) as EngineState,
    changeState(update: Partial<EngineState>) { writeFileSync(stateFile, JSON.stringify({ ...this.state(), ...update })); },
    backups: () => readdirSync(root).filter((n) => n.includes(".bak-")),
    raw() {
      const res = spawnSync(dockerPath!, ["compose", "--project-directory", root, "-f", target, "config", "--format", "json", "--no-interpolate", "--no-path-resolution", "--no-normalize", "--no-env-resolution"], { cwd: root, env, encoding: "utf8" });
      assert.equal(res.status, 0, res.stderr);
      return JSON.parse(res.stdout);
    },
    run(args: string[] = [], overrides: Record<string, string> = {}, input?: string) {
      const choices = overrides.TEST_GPU_CHOICES ?? JSON.stringify((overrides.TEST_READY_GPU ?? "").split(/\s+/).filter(Boolean).map((m) => defaultGPUs[m]));
      return spawnSync("bash", ["-c", 'source "$1"; detect_host_gpu() { GPU_CHOICES="$TEST_GPU_CHOICES"; }; main "${@:2}"', "bash", script, ...args], { cwd: root, env: { ...env, ...overrides, TEST_GPU_CHOICES: choices }, encoding: "utf8", timeout: 30_000, input });
    },
    functions(program: string, overrides: Record<string, string> = {}) {
      return spawnSync("bash", ["-c", `source "$1"\n${program}`, "bash", script], { cwd: root, env: { ...env, ...overrides }, encoding: "utf8", timeout: 15_000 });
    },
  };
}

const succeeded = (r: ReturnType<typeof spawnSync>) => { assert.ifError(r.error); assert.equal(r.status, 0, `${r.stdout}\n${r.stderr}`); };
function freshDeployment(t: TestContext) { const f = fixture(t); rmSync(f.target); f.changeState({ existingContainer: false }); return f; }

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

test("GPU selection, switching, idempotency, cancellation, and overlay conflict rejection work safely", requiresCompose, (t) => {
  // Interactive selection retries invalid input and cleans stale GPU keys.
  const f = fixture(t);
  const cfg = parse(readFileSync(f.target, "utf8"));
  Object.assign(cfg.services[service], { devices: ["/dev/fuse:/dev/fuse", "/dev/dri:/dev/dri"], runtime: "nvidia", gpus: "all" });
  writeFileSync(f.target, JSON.stringify(cfg));
  chmodSync(f.target, 0o600);
  succeeded(f.run(["gpu"], { TEST_READY_GPU: "vaapi nvidia" }, "\ninvalid\n2\n"));
  const s = f.raw().services[service];
  assert.equal(s.runtime, undefined);
  assert.deepEqual(s.deploy.resources.reservations.devices[0].device_ids, [nvidiaDevice]);
  assert.equal(s.environment.NVIDIA_DRIVER_CAPABILITIES, "compute,video,utility");
  assert.equal(statSync(f.target).mode & 0o777, 0o600);

  // Repeated matching detection is a no-op; switching to VAAPI cleans NVIDIA; no GPU removes stale access.
  const beforeNoop = readFileSync(f.target, "utf8");
  const startsBefore = f.state().starts.length;
  succeeded(f.run(["gpu"], { TEST_READY_GPU: "nvidia" }));
  assert.equal(readFileSync(f.target, "utf8"), beforeNoop);
  assert.equal(f.state().starts.length, startsBefore);

  succeeded(f.run(["gpu"], { TEST_READY_GPU: "vaapi" }));
  assert.deepEqual(f.raw().services[service].devices.map((d: any) => d.source).sort(), [vaapiDevice, "/dev/fuse"]);
  assert.equal(f.raw().services[service].deploy, undefined);

  // Subsequent CPU fallback on the same deployment works after NVIDIA -> VAAPI cleanup.
  succeeded(f.run(["gpu"]));
  assert.equal(f.raw().services[service].deploy, undefined);
  assert.deepEqual(f.raw().services[service].devices.map((d: any) => d.source), ["/dev/fuse"]);

  // Leaving NVIDIA preserves sibling deploy settings, removes empty devices lists, and self-heals Compose v2 null reservation devices.
  const keepOut = f.functions(`json -n '{
      pruned: ({devices:["/dev/dri:/dev/dri"],deploy:{resources:{limits:{cpus:"2"},reservations:{devices:[{driver:"nvidia"}]}}}} | remove_gpu),
      healed: ({services:{"91":{deploy:{resources:{reservations:{devices:null}}}}}} | configure_gpu("keep";"";[];{}))
    }'`);
  succeeded(keepOut);
  const parsed = JSON.parse(keepOut.stdout);
  assert.equal(parsed.pruned.devices, undefined);
  assert.deepEqual(parsed.pruned.deploy, { resources: { limits: { cpus: "2" } } });
  assert.equal(parsed.healed.services[service].deploy, undefined);

  // EOF/q aborts without changes.
  const cancel = fixture(t);
  const orig = readFileSync(cancel.target, "utf8");
  assert.notEqual(cancel.run(["gpu"], { TEST_READY_GPU: "vaapi nvidia" }, "q\n").status, 0);
  assert.equal(readFileSync(cancel.target, "utf8"), orig);
  assert.deepEqual(cancel.state().starts, []);

  // Overlay overriding GPU aborts without touching files.
  const ov = fixture(t);
  const overlay = join(ov.root, "gpu-overlay.yml");
  writeFileSync(overlay, JSON.stringify({ services: { [service]: { privileged: true, deploy: { resources: { reservations: { devices: [{ driver: "nvidia", device_ids: [secondNvidiaGPU.device], capabilities: ["gpu"] }] } } } } } }));
  writeFileSync(join(ov.root, ".env"), `COMPOSE_FILE=${ov.target}:${overlay}\n`);
  assert.notEqual(ov.run(["gpu"], { TEST_READY_GPU: "nvidia" }).status, 0);
  assert.deepEqual(ov.state().starts, []);
});

test("host GPU detection checks NVIDIA runtime, VAAPI/Rockchip rootless access, and rejects remote hosts", requiresCompose, (t) => {
  const probeHost = `rockchip_devices() { printf '%s\\n' "\${TEST_ROCKCHIP_DEVICES:-}"; }; list_render_devices() { printf '%s\\n' "\${TEST_RENDER_DEVICES:-}"; }; render_vendor() { printf '%s\\n' "\${TEST_RENDER_VENDOR:-0x8086}"; }; render_device_name() { printf 'Intel GPU\\n'; }; pci_gpu_vendors() { printf '%s\\n' "\${TEST_PCI_VENDORS:-}"; }; docker info --format '{{json .}}' > "$TEST_DEPLOYMENT/info.json"; detect_host_gpu "$TEST_DEPLOYMENT/info.json"; printf '%s\\n' "$GPU_CHOICES"`;
  const f = fixture(t);
  const both = f.functions(probeHost, { TEST_RENDER_DEVICES: vaapiDevice, TEST_NVIDIA_MODE: "ready" });
  succeeded(both);
  assert.deepEqual(JSON.parse(both.stdout.trim()), [defaultGPUs.vaapi, defaultGPUs.nvidia]);

  const rk = f.functions(probeHost, { TEST_ROCKCHIP_DEVICES: defaultGPUs.rockchip.devices!.join("\n") });
  succeeded(rk);
  assert.deepEqual(JSON.parse(rk.stdout.trim()), [defaultGPUs.rockchip]);

  f.changeState({ info: { Runtimes: {}, OperatingSystem: "Debian", SecurityOptions: ["name=rootless"] } });
  const rootless = f.functions(probeHost, { TEST_RENDER_DEVICES: "/missing-render", TEST_NVIDIA_MODE: "ready" });
  succeeded(rootless);
  assert.match(rootless.stdout, /\[\]\s*$/);

  assert.notEqual(f.functions(probeHost, { DOCKER_HOST: "ssh://example.test" }).status, 0);
});

test("Rockchip variant maps devices, enforces variant/image parity, switches cleanly, and rolls back on failure", requiresCompose, (t) => {
  const fresh = freshDeployment(t);
  succeeded(fresh.run(["install", "--image", "stable-rockchip"]));
  assert.equal(fresh.raw().services[service].image, "ghcr.io/nianzhibai/91:stable-rockchip");

  // Standard image cannot attach Rockchip devices.
  assert.notEqual(fixture(t).run(["gpu"], { TEST_READY_GPU: "rockchip" }).status, 0);

  // Rockchip image attaches devices and blocks switching to standard image while devices remain.
  const rk = fixture(t);
  const cfg = parse(readFileSync(rk.target, "utf8"));
  cfg.services[service].image = "ghcr.io/nianzhibai/91:stable-rockchip";
  cfg.services[service].devices = ["/dev/fuse:/dev/fuse"];
  writeFileSync(rk.target, JSON.stringify(cfg));
  succeeded(rk.run(["gpu"], { TEST_READY_GPU: "rockchip", TEST_MEDIA_VARIANT: "rockchip" }));
  assert.deepEqual(rk.raw().services[service].devices.map((d: any) => d.source), ["/dev/fuse", ...defaultGPUs.rockchip.devices!]);
  assert.notEqual(rk.run(["update", "--image", "stable"]).status, 0);

  // Switching to VAAPI strips Rockchip devices.
  succeeded(rk.run(["gpu"], { TEST_READY_GPU: "vaapi" }));
  assert.deepEqual(rk.raw().services[service].devices.map((d: any) => d.source), ["/dev/fuse", vaapiDevice]);

  // Startup failure rolls back Rockchip changes.
  const fail = fixture(t);
  const fcfg = parse(readFileSync(fail.target, "utf8"));
  fcfg.services[service].image = "ghcr.io/nianzhibai/91:stable-rockchip";
  writeFileSync(fail.target, JSON.stringify(fcfg));
  const orig = readFileSync(fail.target, "utf8");
  fail.changeState({ failStart: true });
  assert.notEqual(fail.run(["gpu"], { TEST_READY_GPU: "rockchip", TEST_MEDIA_VARIANT: "rockchip" }).status, 0);
  assert.equal(readFileSync(fail.target, "utf8"), orig);
});

function legacyDeployment(t: TestContext) {
  const f = fixture(t);
  const cfg = parse(readFileSync(f.target, "utf8"));
  const app = cfg.services[service];
  delete cfg.services[service];
  app.container_name = "video-site-91";
  app.ports = ["8181:9191"];
  app.volumes = ["./private data:/opt/video-site-91/data"];
  cfg.services["video-site-91"] = app;
  cfg.services.sidecar = { image: "busybox", depends_on: { "video-site-91": { condition: "service_started" } } };
  writeFileSync(f.target, JSON.stringify(cfg));
  mkdirSync(join(f.root, "private data"));
  writeFileSync(join(f.root, "private data/video-site.db"), "original database");
  return f;
}

test("legacy Compose migration renames service, preserves overlays/anchors/networks, and rejects unsafe states", requiresCompose, (t) => {
  // Rejects anonymous data, simultaneous services, and old target images before touching containers.
  const anon = legacyDeployment(t);
  const ac = parse(readFileSync(anon.target, "utf8"));
  ac.services["video-site-91"].volumes = ["/opt/video-site-91/data"];
  writeFileSync(anon.target, JSON.stringify(ac));
  assert.notEqual(anon.run(["update"]).status, 0);
  assert.deepEqual(anon.state().starts, []);

  const both = legacyDeployment(t);
  const bc = parse(readFileSync(both.target, "utf8"));
  bc.services[service] = { image: "busybox" };
  writeFileSync(both.target, JSON.stringify(bc));
  assert.notEqual(both.run(["update"]).status, 0);

  const oldImg = legacyDeployment(t);
  oldImg.changeState({ missingCurrentTemplates: true });
  assert.notEqual(oldImg.run(["update"]).status, 0);
});

test("legacy Compose migration migrates service/overlays/anchors and handles startup and DB-filename failures", requiresMigration, (t) => {
  const f = legacyDeployment(t);
  writeFileSync(f.target, `x-common: &common\n  networks: {private: {}}\nservices:\n  video-site-91:\n    <<: *common\n    image: ghcr.io/nianzhibai/91:stable\n    container_name: video-site-91\n    volumes: ["./private data:/opt/video-site-91/data"]\n  sidecar:\n    <<: *common\n    image: busybox\n    depends_on: {video-site-91: {condition: service_started}}\nnetworks:\n  private: {}\n`);
  const overlay = join(f.root, "docker-compose.override.yml");
  writeFileSync(overlay, 'services:\n  video-site-91:\n    ports: !override ["8282:9191"]\n');
  succeeded(f.run(["update"]));
  const services = f.state().starts[0].services;
  assert.equal(services["video-site-91"], undefined);
  assert.equal(services[service].container_name, "91");
  assert.equal(services[service].ports[0].published, "8282");
  assert.partialDeepStrictEqual(services[service].volumes, [
    { type: "bind", source: join(f.root, "private data"), target: "/opt/video-site-91/data" },
  ]);
  assert.equal(readFileSync(join(f.root, "private data/video-site.db"), "utf8"), "original database");
  assert.ok(services[service].networks.private.aliases.includes("video-site-91"));
  assert.equal(services.sidecar.networks.private.aliases?.includes("video-site-91") ?? false, false);
  assert.equal(services.sidecar.depends_on[service].condition, "service_started");

  // Failed DB filename upgrade keeps new deployment stopped rather than rolling back to incompatible image.
  const dbFail = legacyDeployment(t);
  dbFail.changeState({ failStart: true, oldDatabaseFilename: "<no value>", newDatabaseFilename: "91.db" });
  assert.notEqual(dbFail.run(["update"]).status, 0);
  assert.equal(dbFail.state().starts.length, 1);
  assert.ok(dbFail.raw().services[service]);
  dbFail.changeState({ failStart: false, oldDatabaseFilename: "91.db" });
  succeeded(dbFail.run(["update"]));

  // Regular startup failure restores previous compose & image.
  const rb = legacyDeployment(t);
  const before = readFileSync(rb.target, "utf8");
  rb.changeState({ failStart: true });
  assert.notEqual(rb.run(["update"]).status, 0);
  assert.equal(readFileSync(rb.target, "utf8"), before);
  assert.equal(rb.state().starts[1].services["video-site-91"].image, oldImage);
});

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";

export const repository = fileURLToPath(new URL("../../", import.meta.url));
export const script = join(repository, "91-docker.sh");
export const service = "91";
export const oldImage = `sha256:${"a".repeat(64)}`;
export const newImage = `sha256:${"b".repeat(64)}`;
export const oldTelegramImage = `sha256:${"c".repeat(64)}`;
export const vaapiDevice = "/dev/dri/renderD128";
export const nvidiaDevice = "GPU-11111111-1111-1111-1111-111111111111";
export const secondNvidiaGPU = { mode: "nvidia" as const, device: "GPU-22222222-2222-2222-2222-222222222222", label: "NVIDIA RTX 4090" };

export type GPUChoice = { mode: "vaapi" | "nvidia" | "rockchip"; device: string; label: string; devices?: string[] };
export const defaultGPUs: Record<string, GPUChoice> = {
  rockchip: { mode: "rockchip", device: "/dev/mpp_service", label: "Rockchip MPP / RGA", devices: ["/dev/mpp_service", "/dev/dri", "/dev/dma_heap", "/dev/rga"] },
  vaapi: { mode: "vaapi", device: vaapiDevice, label: "Intel GPU" },
  nvidia: { mode: "nvidia", device: nvidiaDevice, label: "NVIDIA RTX 4060" },
};

const dockerPath = spawnSync("bash", ["-c", "command -v docker"], { encoding: "utf8" }).stdout?.trim();
const composeHelp = dockerPath && spawnSync(dockerPath, ["compose", "config", "--help"], { encoding: "utf8" });
const hasCompose = composeHelp && composeHelp.status === 0 && composeHelp.stdout.includes("--no-env-resolution");
const hasJq = spawnSync("jq", ["--version"]).status === 0;
export const requiresCompose = { skip: !hasJq || !hasCompose ? "jq and Docker Compose with raw config support are required" : false };
export const requiresMigration = { skip: requiresCompose.skip || (spawnSync("python3", ["-c", "import yaml"]).status !== 0 && "Python PyYAML is required") };

export type EngineState = {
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

export function fixture(t: TestContext) {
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

export const succeeded = (r: ReturnType<typeof spawnSync>) => {
  assert.ifError(r.error);
  assert.equal(r.status, 0, `${r.stdout}\n${r.stderr}`);
};

export function freshDeployment(t: TestContext) {
  const f = fixture(t);
  rmSync(f.target);
  f.changeState({ existingContainer: false });
  return f;
}

import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const installer = fileURLToPath(new URL("../install.sh", import.meta.url));
const serverProbe = `#!/usr/bin/env node
console.log(JSON.stringify({args: process.argv.slice(2), cwd: process.cwd(), config: process.env.VIDEO_CONFIG}));
process.exit(Number(process.env.RESET_PROBE_EXIT ?? 0));
`;

test("installer prepares config once without creating legacy telegram.yml", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-telegram-settings-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const configuration = 'telegram: {enabled: false, api_id: 12345}\n';
  writeFileSync(join(root, "config.example.yaml"), configuration);
  const prepare = () => {
    const result = spawnSync("bash", ["-c", 'source "$1" help >/dev/null; prepare_config', "bash", installer], {
      encoding: "utf8", env: { ...process.env, INSTALL_PATH: root },
    });
    assert.equal(result.status, 0, result.stderr);
  };
  prepare();
  assert.equal(existsSync(join(root, "telegram.yml")), false);
  const custom = configuration.replace("12345", "54321");
  writeFileSync(join(root, "config.yaml"), custom);
  prepare();
  assert.equal(readFileSync(join(root, "config.yaml"), "utf8"), custom);
});

test("native and Docker password reset forward arguments, config, exit codes, and skip writes", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-password-reset-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  writeFileSync(join(root, "server"), serverProbe, { mode: 0o700 });
  const customConfig = join(root, "custom.yaml");
  for (const exitCode of [0, 23]) {
    const result = spawnSync("bash", ["-c", 'source "$1" help >/dev/null; reset_password --user-id 7', "bash", installer], {
      encoding: "utf8",
      env: { ...process.env, INSTALL_PATH: root, VIDEO_CONFIG: customConfig, RESET_PROBE_EXIT: String(exitCode) },
    });
    assert.equal(result.status, exitCode, result.stderr);
    assert.deepEqual(JSON.parse(result.stdout), { args: ["reset-password", "--user-id", "7"], cwd: root, config: customConfig });
  }

  const entrypoint = join(root, "entrypoint.sh");
  writeFileSync(entrypoint, readFileSync(new URL("../docker-entrypoint.sh", import.meta.url), "utf8").replace('APP_DIR="/opt/91"', `APP_DIR="${root}"`));
  const dockerConfig = join(root, "data", "config.yaml");
  for (const exitCode of [0, 23]) {
    const result = spawnSync("sh", [entrypoint, "./server", "reset-password", "--user-id", "4"], {
      cwd: root, encoding: "utf8",
      env: { ...process.env, VIDEO_CONFIG: dockerConfig, VIDEO_DATA_DIR: join(root, "data"), VIDEO_VERSION_FILE: join(root, "version"), VIDEO_IMAGE_VERSION: "test", RESET_PROBE_EXIT: String(exitCode) },
    });
    assert.equal(result.status, exitCode, result.stderr);
    assert.deepEqual(JSON.parse(result.stdout), { args: ["reset-password", "--user-id", "4"], cwd: root, config: dockerConfig });
    assert.equal(existsSync(join(root, "data")), false);
    assert.equal(existsSync(join(root, "version")), false);
  }
});

const runYTDLPToolsInstall = (root: string, fixtures: string, mode: string) => {
  const temp = join(root, "tmp");
  const dest = join(root, "bin");
  mkdirSync(temp, { recursive: true });
  mkdirSync(dest, { recursive: true });
  const script = `source "$1" help >/dev/null
download_file() { cp -- "$FIXTURES/$(basename "$1")" "$2" 2>/dev/null; }
install() { cp -- "\${@: -2:1}" "$DEST/$(basename "\${@: -1}")"; }
ARCH=amd64; PACKAGE_FILE=""
outer() { install_ytdlp_tools; }
outer
echo after-install`;
  const result = spawnSync("bash", ["-c", script, "bash", installer], {
    encoding: "utf8",
    env: { ...process.env, TMPDIR: temp, FIXTURES: fixtures, DEST: dest, INSTALL_YTDLP: mode },
  });
  return { result, leftovers: readdirSync(temp), installed: readdirSync(dest).sort() };
};

test("yt-dlp and deno installation verifies checksums, installs both, and honors auto vs required failures", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-ytdlp-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const sha256 = (path: string) => createHash("sha256").update(readFileSync(path)).digest("hex");

  // Missing downloads: auto skips cleanly, required aborts cleanly.
  const optMissing = runYTDLPToolsInstall(join(root, "opt-miss"), join(root, "missing"), "auto");
  assert.equal(optMissing.result.status, 0, optMissing.result.stderr);
  assert.match(optMissing.result.stdout, /after-install/);
  assert.deepEqual(optMissing.leftovers, []);

  const reqMissing = runYTDLPToolsInstall(join(root, "req-miss"), join(root, "missing"), "1");
  assert.notEqual(reqMissing.result.status, 0);
  assert.doesNotMatch(reqMissing.result.stdout, /after-install/);
  assert.deepEqual(reqMissing.leftovers, []);

  // Verified yt-dlp + valid deno zip installs both.
  const fixtures = join(root, "fixtures");
  mkdirSync(fixtures);
  writeFileSync(join(fixtures, "yt-dlp_linux"), "fake yt-dlp\n");
  writeFileSync(join(fixtures, "SHA2-256SUMS"), `${sha256(join(fixtures, "yt-dlp_linux"))}  yt-dlp_linux\n`);
  const denoZip = join(fixtures, "deno-x86_64-unknown-linux-gnu.zip");
  assert.equal(spawnSync("python3", ["-c", "import sys, zipfile\nwith zipfile.ZipFile(sys.argv[1], 'w') as z: z.writestr('deno', 'fake deno\\n')", denoZip]).status, 0);
  writeFileSync(`${denoZip}.sha256sum`, `${sha256(denoZip)}  deno-x86_64-unknown-linux-gnu.zip\n`);
  const ok = runYTDLPToolsInstall(join(root, "ok"), fixtures, "auto");
  assert.equal(ok.result.status, 0, ok.result.stderr);
  assert.deepEqual(ok.installed, ["deno", "yt-dlp"]);
  assert.deepEqual(ok.leftovers, []);

  // Corrupt deno zip skips in auto mode and fails in required mode.
  writeFileSync(denoZip, "not-a-zip");
  writeFileSync(`${denoZip}.sha256sum`, `${sha256(denoZip)}  deno-x86_64-unknown-linux-gnu.zip\n`);
  const badAuto = runYTDLPToolsInstall(join(root, "bad-auto"), fixtures, "auto");
  assert.equal(badAuto.result.status, 0, badAuto.result.stderr);
  assert.deepEqual(badAuto.installed, ["yt-dlp"]);
  assert.notEqual(runYTDLPToolsInstall(join(root, "bad-req"), fixtures, "1").result.status, 0);
});

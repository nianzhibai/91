import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";

const installSource = readFileSync(
  new URL("../install.sh", import.meta.url),
  "utf8"
);

test("installer bypasses proxy settings for local service health checks", () => {
  assert.match(
    installSource,
    /local_service_curl\(\) \{[\s\S]*?curl --disable --noproxy '\*' "\$@"/
  );
  assert.match(
    installSource,
    /if local_service_curl -fsS --connect-timeout 2 --max-time 5 "\$url"/
  );
  assert.doesNotMatch(
    installSource,
    /if curl -fsS --connect-timeout 2 --max-time 5 "\$url"/
  );
});

test("installer distinguishes readiness failures from process start failures", () => {
  assert.match(
    installSource,
    /service process is active, but its local health endpoint is unreachable/
  );
  assert.match(
    installSource,
    /listener\(s\) found on port \$port/
  );
  assert.match(
    installSource,
    /service readiness check failed; see diagnostics above/
  );
  assert.doesNotMatch(installSource, /die "service failed to start"/);
});

test("installer preserves website Telegram settings without a separate deployment", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-telegram-settings-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const configuration = 'telegram: {enabled: false, api_id: 12345, api_hash: "0123456789abcdef0123456789abcdef"}\n';
  writeFileSync(join(root, "config.example.yaml"), configuration);
  const installer = fileURLToPath(new URL("../install.sh", import.meta.url));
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

test("password reset delegates to the server without prompting for a password", () => {
  const start = installSource.indexOf("reset_password() {");
  const end = installSource.indexOf("\nshow_menu()", start);
  const resetSource = installSource.slice(start, end);
  assert.match(resetSource, /\.\/server reset-password "\$@"/);
  assert.doesNotMatch(resetSource, /python3|hash-password|new_pass|systemctl|read -r/);
});

const serverProbe = `#!/usr/bin/env node
console.log(JSON.stringify({args: process.argv.slice(2), cwd: process.cwd(), config: process.env.VIDEO_CONFIG}));
process.exit(Number(process.env.RESET_PROBE_EXIT ?? 0));
`;

test("installer reset forwards arguments, config, working directory and errors", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-password-reset-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  writeFileSync(join(root, "server"), serverProbe, { mode: 0o700 });
  const installer = fileURLToPath(new URL("../install.sh", import.meta.url));
  for (const exitCode of [0, 23]) {
    const customConfig = join(root, "custom.yaml");
    const result = spawnSync("bash", ["-c", 'source "$1" help >/dev/null; reset_password --user-id 7', "bash", installer], {
      encoding: "utf8",
      env: { ...process.env, INSTALL_PATH: root, VIDEO_CONFIG: customConfig, RESET_PROBE_EXIT: String(exitCode) },
    });
    assert.equal(result.status, exitCode, result.stderr);
    assert.deepEqual(JSON.parse(result.stdout), { args: ["reset-password", "--user-id", "7"], cwd: root, config: customConfig });
  }
});

test("Docker password reset bypasses configuration and version writes", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-docker-reset-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  writeFileSync(join(root, "server"), serverProbe, { mode: 0o700 });
  const config = join(root, "data", "config.yaml");
  const entrypoint = join(root, "entrypoint.sh");
  writeFileSync(entrypoint, readFileSync(new URL("../docker-entrypoint.sh", import.meta.url), "utf8")
    .replace('APP_DIR="/opt/91"', `APP_DIR="${root}"`));
  for (const server of ["./server", join(root, "server")]) {
    for (const exitCode of [0, 23]) {
      const result = spawnSync("sh", [entrypoint, server, "reset-password", "--user-id", "4"], {
        cwd: root,
        encoding: "utf8",
        env: {
          ...process.env,
          VIDEO_CONFIG: config,
          VIDEO_DATA_DIR: join(root, "data"),
          VIDEO_VERSION_FILE: join(root, "version"),
          VIDEO_IMAGE_VERSION: "test-version",
          RESET_PROBE_EXIT: String(exitCode),
        },
      });
      assert.equal(result.status, exitCode, result.stderr);
      assert.deepEqual(JSON.parse(result.stdout), { args: ["reset-password", "--user-id", "4"], cwd: root, config });
      assert.equal(existsSync(join(root, "data")), false);
      assert.equal(existsSync(join(root, "version")), false);
    }
  }
});

// Runs install_ytdlp_tools from a nested function, as install_deps does, with
// downloads served from fixtures and installs redirected to a test directory.
const runYTDLPToolsInstall = (root: string, fixtures: string, mode: string) => {
  const temp = join(root, "tmp");
  const dest = join(root, "bin");
  mkdirSync(temp, { recursive: true });
  mkdirSync(dest, { recursive: true });
  const script = `source "$1" help >/dev/null
download_file() { cp -- "$FIXTURES/$(basename "$1")" "$2" 2>/dev/null; }
install() { cp -- "\${@: -2:1}" "$DEST/$(basename "\${@: -1}")"; }
ARCH=amd64
PACKAGE_FILE=""
outer() { install_ytdlp_tools; }
outer
echo after-install`;
  const installer = fileURLToPath(new URL("../install.sh", import.meta.url));
  const result = spawnSync("bash", ["-c", script, "bash", installer], {
    encoding: "utf8",
    env: { ...process.env, TMPDIR: temp, FIXTURES: fixtures, DEST: dest, INSTALL_YTDLP: mode },
  });
  return { result, leftovers: readdirSync(temp), installed: readdirSync(dest).sort() };
};

test("optional yt-dlp install failure does not abort the installer", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-ytdlp-optional-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const { result, leftovers, installed } = runYTDLPToolsInstall(root, join(root, "missing"), "auto");
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /after-install/);
  assert.match(result.stderr, /yt-dlp installation skipped/);
  assert.deepEqual(leftovers, []);
  assert.deepEqual(installed, []);
});

test("required yt-dlp install failure stops the installer and cleans up", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-ytdlp-required-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const { result, leftovers } = runYTDLPToolsInstall(root, join(root, "missing"), "1");
  assert.notEqual(result.status, 0);
  assert.doesNotMatch(result.stdout, /after-install/);
  assert.match(result.stderr, /yt-dlp download or checksum verification failed/);
  assert.deepEqual(leftovers, []);
});

test("verified yt-dlp and deno downloads are installed", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-ytdlp-success-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const fixtures = join(root, "fixtures");
  mkdirSync(fixtures);
  const sha256 = (path: string) => createHash("sha256").update(readFileSync(path)).digest("hex");
  writeFileSync(join(fixtures, "yt-dlp_linux"), "fake yt-dlp\n");
  writeFileSync(join(fixtures, "SHA2-256SUMS"), `${sha256(join(fixtures, "yt-dlp_linux"))}  yt-dlp_linux\n`);
  const denoZip = join(fixtures, "deno-x86_64-unknown-linux-gnu.zip");
  const zip = spawnSync("python3", ["-c", "import sys, zipfile\nwith zipfile.ZipFile(sys.argv[1], 'w') as z: z.writestr('deno', 'fake deno\\n')", denoZip], { encoding: "utf8" });
  assert.equal(zip.status, 0, zip.stderr);
  writeFileSync(`${denoZip}.sha256sum`, `${sha256(denoZip)}  deno-x86_64-unknown-linux-gnu.zip\n`);
  const { result, leftovers, installed } = runYTDLPToolsInstall(root, fixtures, "auto");
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /after-install/);
  assert.deepEqual(installed, ["deno", "yt-dlp"]);
  assert.deepEqual(leftovers, []);
});

test("deno extraction failure skips in auto mode and stops when required", (t) => {
  const root = mkdtempSync(join(tmpdir(), "91-ytdlp-deno-extract-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const fixtures = join(root, "fixtures");
  mkdirSync(fixtures);
  const sha256 = (path: string) => createHash("sha256").update(readFileSync(path)).digest("hex");
  writeFileSync(join(fixtures, "yt-dlp_linux"), "fake yt-dlp\n");
  writeFileSync(join(fixtures, "SHA2-256SUMS"), `${sha256(join(fixtures, "yt-dlp_linux"))}  yt-dlp_linux\n`);
  const denoZip = join(fixtures, "deno-x86_64-unknown-linux-gnu.zip");
  writeFileSync(denoZip, "not-a-zip-archive");
  writeFileSync(`${denoZip}.sha256sum`, `${sha256(denoZip)}  deno-x86_64-unknown-linux-gnu.zip\n`);

  const optionalRun = runYTDLPToolsInstall(join(root, "auto"), fixtures, "auto");
  assert.equal(optionalRun.result.status, 0, optionalRun.result.stderr);
  assert.match(optionalRun.result.stdout, /after-install/);
  assert.match(optionalRun.result.stderr, /deno installation skipped due to extraction failure/);
  assert.deepEqual(optionalRun.installed, ["yt-dlp"]);
  assert.deepEqual(optionalRun.leftovers, []);

  const requiredRun = runYTDLPToolsInstall(join(root, "required"), fixtures, "1");
  assert.notEqual(requiredRun.result.status, 0);
  assert.doesNotMatch(requiredRun.result.stdout, /after-install/);
  assert.match(requiredRun.result.stderr, /deno extraction failed/);
  assert.deepEqual(requiredRun.leftovers, []);
});

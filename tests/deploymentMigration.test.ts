import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { copyFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";

const repository = fileURLToPath(new URL("../", import.meta.url));
const installer = join(repository, "install.sh");
const migrator = join(repository, "scripts/migrate-compose.py");
const hasYaml = spawnSync("python3", ["-c", "import yaml"]).status === 0;

function present(path: string) {
  try { lstatSync(path); return true; } catch { return false; }
}

function nativeFixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), "91-legacy-native-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const installation = join(root, "legacy installation");
  const bin = join(root, "bin"), units = join(root, "units"), manager = join(bin, "91-manager"), calls = join(root, "calls");
  for (const dir of [bin, units, join(installation, "data"), join(installation, "dist")]) mkdirSync(dir, { recursive: true });
  writeFileSync(join(installation, "server"), "previous binary");
  writeFileSync(join(installation, "dist/index.html"), "previous frontend");
  writeFileSync(join(installation, "config.yaml"), `storage: {data_dir: "${installation}/data"}\n`);
  writeFileSync(join(installation, "data/video-site.db"), "existing database");
  writeFileSync(join(units, "video-site-91.service"), `[Service]\nWorkingDirectory=${installation}\nExecStart=${installation}/server\n`);
  const cmd = `#!/bin/sh\nprintf '%s %s\\n' "$(basename "$0")" "$*" >> "$TEST_CALLS"\nif [ "$1" = restart ] && [ "$2" = 91.service ] && [ "\${TEST_FAIL_READY:-}" = 1 ]; then exit 1; fi\nexit 0\n`;
  for (const name of ["systemctl", "curl", "journalctl"]) writeFileSync(join(bin, name), cmd, { mode: 0o755 });
  writeFileSync(join(bin, "docker"), `#!/bin/sh
printf 'docker %s\\n' "$*" >> "$TEST_CALLS"
if [ "\${TEST_FAIL_DOCKER:-}" = 1 ]; then exit 127; fi
if [ "$1" = context ]; then printf 'unix:///var/run/docker.sock\\n'; fi
if [ "$1" = info ]; then printf 'Debian GNU/Linux 12 (bookworm)\\n'; fi
if [ "$1" = ps ]; then printf '%s' "\${TEST_DOCKER_PS:-}"; fi
if [ "$1" = network ] && [ "$2" = ls ]; then printf 'bot-network\\n'; fi
exit 0
`, { mode: 0o755 });
  const source = join(root, "package/91-linux-amd64");
  mkdirSync(join(source, "dist"), { recursive: true });
  writeFileSync(join(source, "server"), "new binary");
  writeFileSync(join(source, "dist/index.html"), "new frontend");
  writeFileSync(join(source, "config.example.yaml"), "server: {listen: 0.0.0.0:9191}\n");
  const archive = join(root, "release.tar.gz");
  assert.equal(spawnSync("tar", ["-C", join(root, "package"), "-czf", archive, "91-linux-amd64"]).status, 0);
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !["INSTALL_PATH", "SERVICE_NAME", "APP_NAME", "VIDEO_SKIP_SELF_UPDATE", "DOCKER_HOST", "DOCKER_CONTEXT"].includes(k)));
  const environment = { ...env, PATH: `${bin}:${process.env.PATH}`, MANAGER_PATH: manager, SYSTEMD_UNIT_DIR: units, LEGACY_INSTALL_PATH: installation,
    LEGACY_MANAGER_PATH: join(bin, "video-site-91-manager"), LEGACY_COMMAND_LINK: join(bin, "video-site-91"),
    TEST_CALLS: calls, INSTALL_DEPS: "0", CONFIGURE_UFW: "0", SERVICE_READY_TIMEOUT: "0" };
  return {
    root, installation, bin, units, manager, archive, environment,
    calls: () => (existsSync(calls) ? readFileSync(calls, "utf8").trim().split("\n") : []),
    run(overrides: Record<string, string> = {}) {
      return spawnSync("bash", ["-c", `source "$1" help >/dev/null; need_root() { :; }; COMMAND_LINK="$TEST_BIN/91"; APP_COMMAND_LINK="$COMMAND_LINK"; main update --package "$2"`, "bash", installer, archive],
        { encoding: "utf8", env: { ...environment, TEST_BIN: bin, ...overrides }, timeout: 10_000 });
    },
  };
}

test("native migration switches service, preserves data, and retires legacy command and owned Bot API container", (t) => {
  const f = nativeFixture(t);
  const { LEGACY_MANAGER_PATH: legacyManager, LEGACY_COMMAND_LINK: legacyLink } = f.environment;
  writeFileSync(legacyManager, "previous manager");
  symlinkSync(legacyManager, legacyLink);
  writeFileSync(join(f.installation, "telegram.example.yml"), "template\n");
  writeFileSync(join(f.installation, "telegram.yml"), "configured credentials\n");
  const containers = [
    ["owned", f.installation, `${f.installation}/./telegram.yml`, "video-site-telegram"],
    ["other-installation", join(f.root, "other"), join(f.root, "other/telegram.yml"), "video-site-telegram"],
  ].map(fields => fields.join("\t") + "\n").join("");

  const result = f.run({ TEST_DOCKER_PS: containers });
  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.equal(existsSync(join(f.units, "video-site-91.service")), false);
  assert.match(readFileSync(join(f.units, "91.service"), "utf8"), /Description=91\n/);
  assert.equal(readFileSync(`${f.manager}.conf`, "utf8"), `${f.installation}\n91\n`);
  assert.equal(present(legacyManager), false);
  assert.equal(present(legacyLink), false);
  assert.deepEqual(f.calls().filter(c => c.startsWith("docker rm")), ["docker rm -f -v owned"]);
  assert.equal(readFileSync(join(f.installation, "telegram.yml.retired"), "utf8"), "configured credentials\n");
  assert.equal(present(join(f.installation, "telegram.yml")), false);
  assert.match(f.run().stdout, /already up to date/);
});

test("Bot API cleanup skips remote Docker hosts and keeps settings for retry when Docker is unavailable", (t) => {
  const remote = nativeFixture(t);
  writeFileSync(join(remote.installation, "telegram.yml"), "configured\n");
  assert.equal(remote.run({ DOCKER_HOST: "tcp://other-host:2375", TEST_DOCKER_PS: `remote\t${remote.installation}\t${remote.installation}/telegram.yml\tvideo-site-telegram\n` }).status, 0);
  assert.ok(!remote.calls().some(c => c.startsWith("docker ps") || c.startsWith("docker rm")));
  assert.equal(present(join(remote.installation, "telegram.yml")), true);

  const offline = nativeFixture(t);
  writeFileSync(join(offline.installation, "telegram.yml"), "configured\n");
  assert.equal(offline.run({ TEST_FAIL_DOCKER: "1" }).status, 0);
  assert.equal(present(join(offline.installation, "telegram.yml")), true);
  assert.equal(offline.run().status, 0);
  assert.equal(present(join(offline.installation, "telegram.yml")), false);
  assert.equal(present(join(offline.installation, "telegram.yml.retired")), true);
});

test("native migration refuses conflicts, rolls back pre-start failures, and never reverts renamed databases", (t) => {
  const conflict = nativeFixture(t);
  writeFileSync(join(conflict.units, "91.service"), "another installation");
  assert.notEqual(conflict.run().status, 0);
  assert.equal(readFileSync(join(conflict.installation, "server"), "utf8"), "previous binary");
  assert.deepEqual(conflict.calls(), []);

  // Rollback on disable failure restores previous manager selection & unit.
  const rb = nativeFixture(t);
  const settings = `${rb.installation}\nvideo-site-91\n`;
  writeFileSync(`${rb.manager}.conf`, settings);
  writeFileSync(join(rb.installation, ".version"), "previous-version\n");
  writeFileSync(join(rb.bin, "systemctl"), `#!/bin/sh\nif [ "$1" = disable ] && [ "$2" = video-site-91.service ]; then exit 1; fi\nexit 0\n`, { mode: 0o755 });
  assert.notEqual(rb.run().status, 0);
  assert.equal(readFileSync(`${rb.manager}.conf`, "utf8"), settings);
  assert.equal(existsSync(join(rb.units, "video-site-91.service")), true);
  assert.equal(existsSync(join(rb.units, "91.service")), false);

  // Startup failure after DB rename keeps new binary + 91.db and allows retry.
  const renamed = nativeFixture(t);
  writeFileSync(join(renamed.bin, "systemctl"), `#!/bin/sh
printf 'systemctl %s\\n' "$*" >> "$TEST_CALLS"
if [ "$1" = restart ] && [ "$2" = 91.service ]; then
  db="$LEGACY_INSTALL_PATH/data/video-site.db"
  [ -f "$db" ] && mv "$db" "$LEGACY_INSTALL_PATH/data/91.db"
  [ "\${TEST_FAIL_READY:-}" = 1 ] && exit 1
fi
exit 0
`, { mode: 0o755 });
  assert.notEqual(renamed.run({ TEST_FAIL_READY: "1" }).status, 0);
  assert.equal(readFileSync(join(renamed.installation, "server"), "utf8"), "new binary");
  assert.equal(readFileSync(join(renamed.installation, "data/91.db"), "utf8"), "existing database");
  assert.equal(existsSync(join(renamed.installation, ".version")), false);
  assert.equal(renamed.run().status, 0);
  assert.equal(existsSync(join(renamed.installation, ".version")), true);
});

test("Compose migration keeps custom YAML tags, interpolation, mounts, and release layout", (t) => {
  if (hasYaml) {
    const input = `x-service: &common\n  environment: {service: video-site-91, SECRET: "\${PRIVATE_SECRET}"}\nservices:\n  video-site-91:\n    <<: *common\n    image: ghcr.io/nianzhibai/91:stable\n    container_name: video-site-91\n    ports: !override ["8181:9191"]\n    volumes: ["./data:/opt/video-site-91/data"]\n  sidecar:\n    image: busybox\n    depends_on: {video-site-91: {condition: service_started}}\n    links: ["video-site-91:app"]\n`;
    const res = spawnSync("python3", [migrator], { input, encoding: "utf8" });
    assert.equal(res.status, 0, res.stderr);
    assert.match(res.stdout, /!override/);
    assert.match(res.stdout, /\$\{PRIVATE_SECRET\}/);
    assert.match(res.stdout, /container_name: ['"]91['"]/);
    assert.match(res.stdout, /91:app/);
  }
  const root = mkdtempSync(join(tmpdir(), "91-transition-package-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  mkdirSync(join(root, "backend")); mkdirSync(join(root, "dist"));
  writeFileSync(join(root, "backend/config.example.yaml"), "server: {}\n");
  writeFileSync(join(root, "dist/index.html"), "frontend");
  copyFileSync(installer, join(root, "install.sh"));
  const releaseScript = join(root, "release-functions.sh");
  writeFileSync(releaseScript, readFileSync(join(repository, "scripts/build-release.sh"), "utf8").replace(/\nmain "\$@"\s*$/, "\n"));
  const pkg = spawnSync("bash", ["-c", `source "$1" help >/dev/null; ROOT_DIR="$2" OUT_DIR="$2/release" VERSION=test FRONTEND_WORK_DIR="$2"; mkdir -p "$OUT_DIR/.work"; go() { while [[ "$1" != -o ]]; do shift; done; printf binary > "$2"; }; build_package linux amd64`, "bash", releaseScript, root], { encoding: "utf8" });
  assert.equal(pkg.status, 0, pkg.stderr);
  const tarList = spawnSync("tar", ["-tzf", join(root, "release/91-linux-amd64.tar.gz")], { encoding: "utf8" }).stdout.split("\n");
  assert.ok(tarList.includes("91-linux-amd64/server") && tarList.includes("91-linux-amd64/install.sh"));
  assert.equal(existsSync(join(root, "release/video-site-91-linux-amd64.tar.gz")), false);
});

function entrypointFixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), "91-entrypoint-migration-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const app = join(root, "91"), legacy = join(root, "video-site-91");
  mkdirSync(join(app, "data"), { recursive: true });
  mkdirSync(join(legacy, "data"), { recursive: true });
  writeFileSync(join(app, "config.example.yaml"), 'server:\n  listen: "0.0.0.0:9191"\nstorage:\n  data_dir: "./data"\n');
  writeFileSync(join(app, "server"), `#!${process.execPath}\nconsole.log(JSON.stringify({cwd: process.cwd(), config: process.env.VIDEO_CONFIG, data: process.env.VIDEO_DATA_DIR, args: process.argv.slice(2)}));\n`, { mode: 0o755 });
  const entrypoint = join(root, "entrypoint.sh");
  writeFileSync(entrypoint, readFileSync(join(repository, "docker-entrypoint.sh"), "utf8").replace('APP_DIR="/opt/91"', `APP_DIR="${app}"`).replace('LEGACY_DIR="/opt/video-site-91"', `LEGACY_DIR="${legacy}"`), { mode: 0o755 });
  const imageEnv = Object.fromEntries([...readFileSync(join(repository, "Dockerfile"), "utf8").matchAll(/\b(VIDEO_\w+)=([^\s\\]+)/g)].map(([, k, v]) => [k, v.replaceAll("/opt/91", app)]));
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !["VIDEO_CONFIG", "VIDEO_DATA_DIR", "VIDEO_VERSION_FILE", "VIDEO_IMAGE_VERSION"].includes(k)));
  return {
    app, legacy,
    run(overrides: Record<string, string> = {}, args = ["./server"]) {
      const result = spawnSync("sh", [entrypoint, ...args], { cwd: app, encoding: "utf8", env: { ...env, ...imageEnv, VIDEO_IMAGE_VERSION: "v-next", ...overrides } });
      return { ...result, probe: result.status === 0 ? JSON.parse(result.stdout.trim().split("\n").at(-1)!) : null };
    },
  };
}

test("container entrypoint handles legacy mounts, fresh mounts, explicit paths, and read-only password reset", (t) => {
  const f = entrypointFixture(t);
  writeFileSync(join(f.legacy, "data/config.yaml"), 'storage: {data_dir: "./data"}\n');
  writeFileSync(join(f.legacy, "data/video-site.db"), "original database");

  const reset = f.run({}, ["./server", "reset-password"]);
  assert.equal(reset.status, 0, reset.stderr);
  assert.equal(reset.probe.config, join(f.legacy, "data/config.yaml"));
  assert.equal(existsSync(join(f.legacy, "data/.version")), false);

  const started = f.run();
  assert.equal(started.status, 0, started.stderr);
  assert.equal(started.probe.cwd, f.legacy);
  assert.equal(readFileSync(join(f.legacy, "data/.version"), "utf8"), "v-next\n");
  assert.equal(existsSync(join(f.app, "data/config.yaml")), false);

  // Fresh app mount when legacy dir is absent.
  const fresh = entrypointFixture(t);
  rmSync(fresh.legacy, { recursive: true });
  const freshRes = fresh.run();
  assert.equal(freshRes.status, 0, freshRes.stderr);
  assert.equal(freshRes.probe.cwd, fresh.app);
  assert.equal(readFileSync(join(fresh.app, "data/.version"), "utf8"), "v-next\n");
});

test("container entrypoint rejects ambiguous legacy+current data unless explicitly selected", (t) => {
  const f = entrypointFixture(t);
  writeFileSync(join(f.app, "data/91.db"), "current database");
  const renamedConflict = f.run();
  assert.notEqual(renamedConflict.status, 0);
  assert.match(renamedConflict.stderr, /both legacy and current data exist/);

  writeFileSync(join(f.legacy, "data/config.yaml"), 'storage: {data_dir: "./data"}\n');
  writeFileSync(join(f.app, "data/config.yaml"), 'storage: {data_dir: "./data"}\n');
  assert.notEqual(f.run().status, 0);
  for (const dir of [f.app, f.legacy]) {
    const selected = f.run({ VIDEO_DATA_DIR: join(dir, "data") });
    assert.equal(selected.status, 0, selected.stderr);
    assert.equal(selected.probe.cwd, dir);
    assert.equal(selected.probe.config, join(dir, "data/config.yaml"));
  }
});

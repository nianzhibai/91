import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const deployScript = fileURLToPath(new URL("../deploy.sh", import.meta.url));
const deploy = readFileSync(deployScript, "utf8");

test("source deployment validates supported Node LTS and pinned npm versions", () => {
  const nodeVersion = readFileSync(new URL("../.nvmrc", import.meta.url), "utf8").trim();
  const [major, minor, patch] = nodeVersion.split(".").map(Number);
  for (const [version, accepted] of [
    [`v${major}.${minor - 1}.0`, false],
    [`v${nodeVersion}`, true],
    [`v${major}.${minor}.${patch + 1}`, true],
    [`v${nodeVersion}-rc.1`, false],
    [`v${major + 2}.0.0`, false],
  ] as const) {
    const result = spawnSync("bash", ["-c", `
      source "$1" help >/dev/null
      node() { printf '%s\\n' "$NODE_TEST_VERSION"; }
      npm() { return 0; }
      node_ok
    `, "bash", deployScript], {
      encoding: "utf8",
      env: { ...process.env, NODE_TEST_VERSION: version },
    });
    assert.equal(result.status, accepted ? 0 : 1, `${version}: ${result.stderr}`);
  }

  const pkg = JSON.parse(readFileSync(new URL("../package.json", import.meta.url), "utf8"));
  const required = pkg.packageManager.replace(/^npm@/, "");
  for (const version of ["11.19.1", required]) {
    const result = spawnSync("bash", ["-c", `
      source "$1" help >/dev/null
      npm() { printf '%s\\n' "$NPM_TEST_VERSION"; }
      INSTALL_DEPS=0
      install_npm
    `, "bash", deployScript], {
      encoding: "utf8",
      env: { ...process.env, NPM_TEST_VERSION: version },
    });
    assert.equal(result.status, version === required ? 0 : 1, result.stderr);
  }
});

test("source deployment retires the previous backend unit and writes clean systemd restore config", (t) => {
  const directory = mkdtempSync(join(tmpdir(), "91-service-rename-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const units = join(directory, "units");
  mkdirSync(units);
  const script = join(directory, "deploy.sh");
  writeFileSync(script, deploy.replaceAll("/etc/systemd/system/", "$TEST_UNIT_DIR/"));
  writeFileSync(join(directory, ".nvmrc"), "24.22.1\n");
  const oldUnit = join(units, "video-site-backend.service");
  writeFileSync(oldUnit, "previous service");
  const result = spawnSync("bash", ["-c", `
    source "$1" help >/dev/null
    systemctl() {
      printf '%s\\n' "$*" >> "$TEST_CALLS"
      [[ "$1" != is-active ]]
    }
    DEPLOY_USER=root DEPLOY_GROUP=root DEPLOY_HOME=/root
    write_systemd_units
  `, "bash", script], {
    encoding: "utf8",
    env: { ...process.env, SERVICE_NAME: "91", TEST_UNIT_DIR: units, TEST_CALLS: join(directory, "calls") },
  });
  assert.equal(result.status, 0, result.stderr);
  const unit = readFileSync(join(units, "91.service"), "utf8");
  assert.match(unit, /Description=91\n/);
  assert.match(unit, /RestartForceExitStatus=75/);
  assert.match(unit, /VIDEO_RESTART_MANAGED=true/);
  assert.match(unit, /\nLimitNOFILE=65536/);
  assert.throws(() => statSync(oldUnit), { code: "ENOENT" });
  const calls = readFileSync(join(directory, "calls"), "utf8").trim().split("\n");
  const disable = calls.indexOf("disable --now video-site-backend.service");
  assert.ok(disable >= 0 && calls.indexOf("daemon-reload") > disable && calls.indexOf("enable 91.service") > disable);

  const install = readFileSync(new URL("../install.sh", import.meta.url), "utf8");
  const compose = readFileSync(new URL("../docker-compose.yml", import.meta.url), "utf8");
  assert.match(install, /RestartForceExitStatus=75/);
  assert.match(install, /VIDEO_RESTART_MANAGED=true/);
  assert.match(compose, /VIDEO_RESTART_MANAGED: "true"/);
  assert.match(compose, /restart: unless-stopped/);
});

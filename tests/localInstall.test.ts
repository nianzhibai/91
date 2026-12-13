import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";

const installer = fileURLToPath(new URL("../install.sh", import.meta.url));

function fixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), "91-local-package-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const installation = join(root, "site");
  const bin = join(root, "bin");
  const calls = join(root, "calls");
  mkdirSync(bin);
  for (const name of ["systemctl", "curl"]) {
    writeFileSync(join(bin, name), `#!/bin/sh\nprintf '%s\\n' '${name}' >> "$CLI_CALLS"\n${name === "curl" ? "exit 93" : "exit 0"}\n`, { mode: 0o755 });
  }
  return {
    root, installation, bin,
    package(contents: string, label: string) {
      const source = join(root, `source-${label}`);
      const packageRoot = join(source, "91-linux-amd64");
      mkdirSync(join(packageRoot, "dist"), { recursive: true });
      writeFileSync(join(packageRoot, "server"), contents, { mode: 0o755 });
      writeFileSync(join(packageRoot, "dist", "index.html"), contents);
      writeFileSync(join(packageRoot, "config.example.yaml"), 'server:\n  listen: "0.0.0.0:9191"\n');
      const path = join(root, `${label} release.tar.gz`);
      assert.equal(spawnSync("tar", ["-C", source, "-czf", path, "91-linux-amd64"]).status, 0);
      return { path, version: `local-${createHash("sha256").update(readFileSync(path)).digest("hex").slice(0, 12)}` };
    },
    calls: () => (existsSync(calls) ? readFileSync(calls, "utf8").trim().split("\n").filter(Boolean) : []),
    run(args: string[], overrides: Record<string, string> = {}) {
      return spawnSync("bash", ["-c", `
        source "$1" help >/dev/null
        shift
        need_root() { if [[ -n "\${CLI_REPLACE_PACKAGE:-}" ]]; then cp "$CLI_REPLACE_PACKAGE" "$PACKAGE_FILE"; fi; }
        check_system() { ARCH=amd64; }
        install_deps() { :; }
        write_service() { [[ "\${CLI_FAIL_PREPARE:-}" != 1 ]]; }
        open_firewall_port() { :; }
        restart_service_ready() { printf 'restart\\n' >> "$CLI_CALLS"; [[ "\${CLI_FAIL_READY:-}" != 1 ]]; }
        show_success() { :; }
        self_update_manager() { printf 'self-update\\n' >> "$CLI_CALLS"; return 1; }
        download_file() { printf 'download\\n' >> "$CLI_CALLS"; return 1; }
        MANAGER_PATH="$CLI_BIN/manager"; COMMAND_LINK="$CLI_BIN/91"; APP_COMMAND_LINK="$CLI_BIN/91"
        main "$@"
      `, "bash", installer, ...args], {
        encoding: "utf8", timeout: 10_000,
        env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, INSTALL_PATH: installation,
          CLI_CALLS: calls, CLI_BIN: bin, SELF_UPDATE: "1", VERSION: "latest",
          LEGACY_MANAGER_PATH: join(bin, "video-site-91-manager"), LEGACY_COMMAND_LINK: join(bin, "video-site-91"), ...overrides },
      });
    },
  };
}

test("local package install and update preserve config/data offline and skip unchanged updates unless forced", (t) => {
  const f = fixture(t);
  const first = f.package("first binary", "first");
  const second = f.package("second binary", "second");
  assert.equal(f.run(["--package", first.path]).status, 0);
  assert.equal(readFileSync(join(f.installation, "server"), "utf8"), "first binary");
  assert.equal(readFileSync(join(f.installation, ".version"), "utf8").split("\n")[0], first.version);

  const config = '# custom\nserver:\n  listen: "0.0.0.0:19191"\n';
  writeFileSync(join(f.installation, "config.yaml"), config);
  writeFileSync(join(f.installation, "data", "keep.txt"), "existing data");

  // Same package skips restart unless forced.
  const beforeRestarts = f.calls().filter(c => c === "restart").length;
  assert.equal(f.run(["update", "--package", first.path]).status, 0);
  assert.equal(f.calls().filter(c => c === "restart").length, beforeRestarts);
  assert.equal(f.run(["update", "--package", first.path], { FORCE_UPDATE: "1" }).status, 0);
  assert.equal(f.calls().filter(c => c === "restart").length, beforeRestarts + 1);

  // Newer package updates binaries while keeping user config & data without network.
  assert.equal(f.run(["update", "--package", second.path]).status, 0);
  assert.equal(readFileSync(join(f.installation, "server"), "utf8"), "second binary");
  assert.equal(readFileSync(join(f.installation, "config.yaml"), "utf8"), config);
  assert.equal(readFileSync(join(f.installation, "data", "keep.txt"), "utf8"), "existing data");
  assert.equal(readFileSync(join(f.installation, ".version"), "utf8").split("\n")[0], second.version);
  assert.ok(!f.calls().some(call => ["curl", "download", "self-update"].includes(call)));
});

test("failed prepare rolls back previous files, while failed startup keeps new files for retry", (t) => {
  const f = fixture(t);
  const first = f.package("working", "working");
  const second = f.package("replacement", "replacement");
  assert.equal(f.run(["install", "--package", first.path]).status, 0);

  // Prepare failure restores previous files without restarting.
  const prepFail = f.run(["update", "--package", second.path], { CLI_FAIL_PREPARE: "1" });
  assert.notEqual(prepFail.status, 0);
  assert.equal(readFileSync(join(f.installation, "server"), "utf8"), "working");
  assert.equal(readFileSync(join(f.installation, ".version"), "utf8").split("\n")[0], first.version);

  // Startup failure keeps new files, clears .version, and allows retry.
  const startFail = f.run(["update", "--package", second.path], { CLI_FAIL_READY: "1" });
  assert.notEqual(startFail.status, 0);
  assert.equal(readFileSync(join(f.installation, "server"), "utf8"), "replacement");
  assert.equal(existsSync(join(f.installation, ".version")), false);
  assert.equal(f.run(["update", "--package", second.path]).status, 0);
  assert.equal(readFileSync(join(f.installation, ".version"), "utf8").split("\n")[0], second.version);
});

test("invalid package options and concurrent package replacement are rejected before copying files", (t) => {
  const f = fixture(t);
  const first = f.package("first", "first");
  const second = f.package("replacement", "replacement");
  for (const args of [
    ["install", "--package"], ["update", "--package", "--help"],
    ["install", "--package", join(f.root, "missing.tar.gz")],
    ["install", "--package", first.path, "--package", first.path],
    ["status", "--package", first.path],
  ]) {
    assert.equal(f.run(args).status, 2);
  }
  assert.deepEqual(f.calls(), []);

  const replaced = f.run(["install", "--package", first.path], { CLI_REPLACE_PACKAGE: second.path });
  assert.notEqual(replaced.status, 0);
  assert.match(replaced.stderr, /local package changed during installation/);
  assert.equal(existsSync(join(f.installation, "server")), false);
});

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";

const installer = fileURLToPath(new URL("../install.sh", import.meta.url));
type Call = { command: string; args: string[] };

const commandProbe = `#!${process.execPath}
const { appendFileSync } = require("node:fs");
const { basename } = require("node:path");
const command = basename(process.argv[1]);
const args = process.argv.slice(2);
appendFileSync(process.env.CLI_CALLS, JSON.stringify({ command, args }) + "\\n");
if (command === "systemctl" && args.includes(process.env.CLI_FAIL_ACTION)) process.exit(Number(process.env.CLI_FAIL_CODE || 1));
if (command === "docker" && process.env.CLI_FAIL_DOCKER === "1") process.exit(127);
if (command === "docker" && args[0] === "context") process.stdout.write("unix:///var/run/docker.sock\\n");
if (command === "docker" && args[0] === "info") process.stdout.write("Ubuntu 24.04 LTS\\n");
if (command === "docker" && args[0] === "ps") process.stdout.write(process.env.CLI_DOCKER_PS || "");
`;

function fixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), "91-native-manager-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const bin = join(root, "bin");
  const data = join(root, "data");
  const callsFile = join(root, "calls.jsonl");
  mkdirSync(bin); mkdirSync(data);
  writeFileSync(join(data, "video-site.db"), "existing database");
  for (const name of ["systemctl", "journalctl", "docker", "ss", "curl", "rm"]) {
    writeFileSync(join(bin, name), commandProbe, { mode: 0o755 });
  }
  symlinkSync(installer, join(bin, "91"));
  const env = {
    ...process.env, PATH: `${bin}:${process.env.PATH}`, CLI_CALLS: callsFile, TMPDIR: root,
    INSTALL_PATH: root, SERVICE_NAME: "91-native-test", FRONTEND_PORT: "19191", SERVICE_READY_TIMEOUT: "1",
    UNINSTALL_DELETE_FILES: "0", TERM: "dumb", DOCKER_HOST: "", DOCKER_CONTEXT: "",
  };
  return {
    root, env,
    calls: (): Call[] => (existsSync(callsFile) ? readFileSync(callsFile, "utf8").trim().split("\n").filter(Boolean).map(l => JSON.parse(l)) : []),
    run(args: string[], overrides: Record<string, string> = {}) {
      return spawnSync("bash", ["-c", `
        source "$1" help >/dev/null; shift
        need_root() { :; }
        COMMAND_LINK="$INSTALL_PATH/91"; APP_COMMAND_LINK="$INSTALL_PATH/91-test"; MANAGER_PATH="$INSTALL_PATH/manager"
        if [[ "\${CLI_HOLD_LOCK:-}" == 1 ]]; then exec {test_lock}< "$INSTALL_PATH"; flock -n "$test_lock"; fi
        main "$@"
      `, "bash", installer, ...args], { encoding: "utf8", env: { ...env, ...overrides } });
    },
  };
}

test("native uninstall deletes files, data, and legacy Bot API container in order, honoring directory locks", (t) => {
  const locked = fixture(t);
  assert.notEqual(locked.run(["uninstall"], { CLI_HOLD_LOCK: "1" }).status, 0);
  assert.deepEqual(locked.calls(), []);

  const f = fixture(t);
  writeFileSync(join(f.root, "telegram.yml"), "configured\n");
  assert.notEqual(f.run(["uninstall"], { CLI_FAIL_DOCKER: "1" }).status, 0);
  assert.ok(!f.calls().some(c => c.command === "systemctl" || c.args.includes("--one-file-system")));

  const ok = f.run(["uninstall"], { UNINSTALL_DELETE_FILES: "0", CLI_DOCKER_PS: `owned\t${f.root}\t${join(f.root, "telegram.yml")}\tvideo-site-telegram\n` });
  assert.equal(ok.status, 0, ok.stderr);
  const calls = f.calls();
  const dockerRm = calls.findIndex(c => c.command === "docker" && c.args[0] === "rm");
  const disable = calls.findIndex(c => c.command === "systemctl" && c.args[0] === "disable");
  const rmRoot = calls.findIndex(c => c.command === "rm" && c.args.includes("--one-file-system") && c.args.at(-1) === f.root);
  assert.ok(dockerRm >= 0 && disable > dockerRm && rmRoot > disable);
});

test("native uninstall preserves files and commands when systemd disable fails", (t) => {
  const f = fixture(t);
  const result = f.run(["uninstall"], { CLI_FAIL_ACTION: "disable", UNINSTALL_DELETE_FILES: "1" });
  assert.notEqual(result.status, 0);
  assert.ok(!f.calls().some(c => c.command === "rm" && c.args.includes("--one-file-system")));
});

test("native start, status, frontend, and reset-password delegate cleanly and preserve exit codes", (t) => {
  const f = fixture(t);
  assert.equal(f.run(["start"]).status, 0);
  assert.deepEqual(f.calls(), [
    { command: "systemctl", args: ["start", "91-native-test.service"] },
    { command: "curl", args: ["--disable", "--noproxy", "*", "-fsS", "--connect-timeout", "2", "--max-time", "5", "http://127.0.0.1:19191/api/settings/theme"] },
  ]);

  const fFail = fixture(t);
  assert.equal(fFail.run(["start"], { CLI_FAIL_ACTION: "start", CLI_FAIL_CODE: "17" }).status, 17);
  assert.equal(fFail.calls().length, 1);
  assert.equal(fFail.run(["status"], { CLI_FAIL_ACTION: "status", CLI_FAIL_CODE: "3" }).status, 3);

  const fCmd = fixture(t);
  writeFileSync(join(fCmd.root, "server"), `#!${process.execPath}\nconsole.log(JSON.stringify(process.argv.slice(2)));\n`, { mode: 0o755 });
  const fe = fCmd.run(["frontend", "install", "--repository", "owner/web", "--version", "v1.2.0"]);
  assert.equal(fe.status, 0, fe.stderr);
  assert.deepEqual(JSON.parse(fe.stdout), ["frontend", "install", "--repository", "owner/web", "--version", "v1.2.0"]);
  assert.deepEqual(fCmd.calls(), []);
});

test("CLI help, invalid arguments, noninteractive 91, and sudo elevation behave safely", (t) => {
  const f = fixture(t);
  for (const action of ["install", "start", "update", "uninstall", "reset-password", "frontend"]) {
    assert.equal(f.run([action, "--help"]).status, 0);
  }
  for (const args of [["start", "unexpected"], ["menu"], ["telegram"], ["unknown"]]) {
    assert.equal(f.run(args).status, 2);
  }
  const nonInteractive = spawnSync(join(f.env.PATH.split(":")[0], "91"), [], { encoding: "utf8", env: f.env });
  assert.equal(nonInteractive.status, 0);
  assert.match(nonInteractive.stdout, /91 COMMAND --help/);
  assert.deepEqual(f.calls(), []);

  // Elevation preserves command & arguments.
  const bin = f.env.PATH.split(":")[0];
  writeFileSync(join(bin, "id"), "#!/bin/sh\nprintf '1000\\n'\n", { mode: 0o755 });
  writeFileSync(join(bin, "sudo"), commandProbe, { mode: 0o755 });
  const archive = join(f.root, "local package.tar.gz");
  writeFileSync(archive, "package");
  for (const args of [["update", "--package", archive], ["reset-password", "--user-id", "7"]]) {
    assert.equal(spawnSync("bash", [installer, ...args], { encoding: "utf8", env: f.env }).status, 0);
  }
  assert.deepEqual(f.calls(), [
    { command: "sudo", args: ["-E", "bash", installer, "update", "--package", archive] },
    { command: "sudo", args: ["-E", "bash", installer, "reset-password", "--user-id", "7"] },
  ]);
});

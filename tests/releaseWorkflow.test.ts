import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";
import { parseVersion, promotionTags } from "../.github/scripts/release.mjs";

const sha = "a".repeat(40);
const publisher = fileURLToPath(new URL("../.github/scripts/release.mjs", import.meta.url));
type Call = { program: string; args: string[] };
type State = { calls: Call[]; release: any; releases: any[]; sums: string };

const probe = `#!${process.execPath}
const fs = require('node:fs'), path = require('node:path'), crypto = require('node:crypto'), env = process.env;
const state = JSON.parse(fs.readFileSync(env.MOCK_STATE, 'utf8'));
const program = path.basename(process.argv[1]), args = process.argv.slice(2);
state.calls.push({program, args});
function finish(output = '', status = 0) {
  fs.writeFileSync(env.MOCK_STATE, JSON.stringify(state));
  if (output) (status ? process.stderr : process.stdout).write(output);
  process.exit(status);
}
if (program === 'git') {
  if (args[0] === 'ls-remote') finish((env.REMOTE_SHA || env.GITHUB_SHA) + '\\trefs/tags/' + env.RELEASE_TAG + '\\n');
  if (args[0] === 'tag') finish('Release notes\\n');
}
if (program === 'docker') {
  if (env.FAIL === (env.SOURCE_TAG ? 'channels' : 'images')) finish('registry unavailable', 1);
  finish();
}
if (program === 'gh') {
  if (args[0] === 'api') {
    if (env.FAIL === 'api') finish('gh: unavailable (HTTP 503)', 1);
    if (args.includes('--paginate')) finish(JSON.stringify([[...state.releases, state.release].filter(Boolean)]));
    if (!state.release || state.release.draft) finish('gh: Not Found (HTTP 404)', 1);
    finish(JSON.stringify(state.release));
  }
  if (args[0] === 'release') {
    if (args[1] === 'create') {
      if (state.release) finish('release already exists', 1);
      state.release = {tag_name: args[2], draft: args.includes('--draft'), prerelease: args.includes('--prerelease'), target_commitish: args[args.indexOf('--target') + 1], assets: []};
      finish();
    }
    if (args[1] === 'upload') {
      if (env.FAIL === 'upload') finish('upload interrupted', 1);
      if (!state.release.draft) finish('cannot replace public release assets', 1);
      state.release.assets = args.filter(arg => arg.startsWith(env.RELEASE_DIR + '/')).map(file => {
        const bytes = fs.readFileSync(file), name = path.basename(file);
        if (name === 'SHA256SUMS') state.sums = bytes.toString();
        return {name, state: 'uploaded', size: bytes.length, digest: 'sha256:' + crypto.createHash('sha256').update(bytes).digest('hex')};
      });
      if (env.FAIL === 'checksum') state.release.assets[0].digest = 'sha256:bad';
      finish();
    }
    if (args[1] === 'download') finish(state.sums);
    if (args[1] === 'edit') {
      if (args.includes('--draft=false')) state.release.draft = false;
      if (args.includes('--latest=true')) state.release.latest = true;
      finish();
    }
  }
}
finish('Unexpected command: ' + JSON.stringify({program,args}), 1);
`;

function fixture(t: TestContext, tag = "v1.2.3", releases: any[] = []) {
  const directory = mkdtempSync(join(tmpdir(), "91-release-workflow-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const bin = join(directory, "bin"), releaseDir = join(directory, "release");
  mkdirSync(bin); mkdirSync(releaseDir);
  for (const program of ["git", "gh", "docker"]) writeFileSync(join(bin, program), probe, { mode: 0o755 });
  for (const arch of ["amd64", "arm64"]) writeFileSync(join(releaseDir, `91-linux-${arch}.tar.gz`), `archive for ${arch}`);
  for (const [index, arch] of ["amd64", "arm64", "rockchip-arm64"].entries()) {
    const path = join(directory, "digests", `docker-digests-${arch}`);
    mkdirSync(path, { recursive: true });
    writeFileSync(join(path, "digest.txt"), `sha256:${String(index).repeat(64)}\n`);
  }
  const stateFile = join(directory, "state.json");
  writeFileSync(stateFile, JSON.stringify({ calls: [], release: null, releases, sums: "" }));
  return {
    directory, releaseDir,
    state: (): State => JSON.parse(readFileSync(stateFile, "utf8")),
    run(overrides: Record<string, string> = {}) {
      return spawnSync(process.execPath, [publisher, "publish"], { encoding: "utf8", env: {
        ...process.env, PATH: `${bin}:${process.env.PATH}`, MOCK_STATE: stateFile,
        RELEASE_TAG: tag, RELEASE_DIR: releaseDir, DIGEST_DIR: join(directory, "digests"),
        GITHUB_REPOSITORY: "example/91", GITHUB_SHA: sha, IMAGE: "ghcr.io/example/91", GITHUB_STEP_SUMMARY: join(directory, "summary"),
        ...overrides,
      } });
    },
  };
}

const release = (tag: string, options = {}) => ({ tag_name: tag, draft: false, prerelease: false, ...options });

test("version parsing and channel promotion enforce semver and prevent channel rollbacks", () => {
  assert.equal(parseVersion("v1.2.3").prerelease, false);
  assert.equal(parseVersion("v1.2.3-rc.1").prerelease, true);
  for (const tag of ["v1", "v1.2", "v01.2.3", "v1.2.3-rc.01", "main", "v1.2.3+build"]) assert.throws(() => parseVersion(tag));
  assert.deepEqual(promotionTags(parseVersion("v1.2.3"), []), ["1.2", "1", "latest", "stable"]);
  assert.deepEqual(promotionTags(parseVersion("v1.2.3-rc.1"), []), []);
  assert.deepEqual(promotionTags(parseVersion("v1.2.3"), [release("v1.2.4")]), []);
  assert.deepEqual(promotionTags(parseVersion("v1.2.3"), [release("v1.3.0")]), ["1.2"]);
  assert.deepEqual(promotionTags(parseVersion("v1.2.10"), [release("v1.2.9"), release("v2.0.0", { draft: true }), release("v3.0.0-rc.1", { prerelease: true })]), ["1.2", "1", "latest", "stable"]);
});

test("release publishes verified assets before version images and shared channels, respecting prereleases and older tags", (t) => {
  const f = fixture(t);
  assert.equal(f.run().status, 0);
  const { release: pub, calls } = f.state();
  assert.equal(pub.draft, false);
  assert.equal(pub.latest, true);
  assert.deepEqual(pub.assets.map((a: any) => a.name), ["91-linux-amd64.tar.gz", "91-linux-arm64.tar.gz", "SHA256SUMS"]);
  const upload = calls.findIndex(c => c.args[1] === "upload");
  const img = calls.findIndex(c => c.program === "docker");
  const publish = calls.findIndex(c => c.args.includes("--draft=false"));
  const promote = calls.findIndex(c => c.args.includes("ghcr.io/example/91:stable"));
  assert.ok(upload < img && img < publish && publish < promote);

  const pre = fixture(t, "v1.2.3-rc.1");
  assert.equal(pre.run().status, 0);
  assert.equal(pre.state().release.prerelease, true);
  assert.ok(!pre.state().calls.some(c => c.args.includes("--latest=true") || c.args.includes("ghcr.io/example/91:stable")));

  const older = fixture(t, "v1.2.3", [release("v1.2.4")]);
  assert.equal(older.run().status, 0);
  assert.ok(!older.state().calls.some(c => c.args.includes("--latest=true") || c.args.includes("ghcr.io/example/91:stable")));
});

test("failures keep drafts private or preserve published assets and resume cleanly on retry", (t) => {
  for (const failure of ["upload", "checksum", "images"]) {
    const f = fixture(t);
    assert.notEqual(f.run({ FAIL: failure }).status, 0);
    assert.equal(f.state().release.draft, true);
    assert.equal(f.run().status, 0);
    assert.equal(f.state().calls.filter(c => c.args[1] === "create").length, 1);
    assert.equal(f.state().release.draft, false);
  }

  const ch = fixture(t);
  assert.notEqual(ch.run({ FAIL: "channels" }).status, 0);
  const before = ch.state();
  assert.equal(before.release.draft, false);
  writeFileSync(join(ch.releaseDir, "91-linux-amd64.tar.gz"), "rebuilt");
  assert.equal(ch.run().status, 0);
  assert.deepEqual(ch.state().release.assets, before.release.assets);
  assert.ok(!ch.state().calls.slice(before.calls.length).some(c => ["upload", "create", "delete"].includes(c.args[1])));
});

test("guardrails reject missing archives, moved tags, API outages, duplicate drafts, and unmerged commits", (t) => {
  const missing = fixture(t);
  rmSync(join(missing.releaseDir, "91-linux-arm64.tar.gz"));
  assert.notEqual(missing.run().status, 0);
  assert.equal(missing.state().release, null);

  const moved = fixture(t);
  assert.notEqual(moved.run({ REMOTE_SHA: "b".repeat(40) }).status, 0);
  assert.equal(moved.state().calls.filter(c => c.program !== "git").length, 0);

  const dup = fixture(t, "v1.2.3", [release("v1.2.3", { draft: true, target_commitish: sha, assets: [] })]);
  writeFileSync(join(dup.directory, "state.json"), JSON.stringify({ ...dup.state(), release: release("v1.2.3", { draft: true, target_commitish: sha, assets: [] }) }));
  assert.notEqual(dup.run().status, 0);

  const repo = mkdtempSync(join(tmpdir(), "91-release-branch-"));
  t.after(() => rmSync(repo, { recursive: true, force: true }));
  const git = (...args: string[]) => spawnSync("git", args, { cwd: repo, encoding: "utf8" }).stdout.trim();
  git("init", "-q", "-b", "main");
  git("config", "user.name", "CI"); git("config", "user.email", "ci@example.invalid");
  git("commit", "-q", "--allow-empty", "-m", "Reviewed");
  const reviewed = git("rev-parse", "HEAD");
  git("update-ref", "refs/remotes/origin/main", reviewed);
  git("checkout", "-q", "-b", "unmerged");
  git("commit", "-q", "--allow-empty", "-m", "Unmerged");
  const unmerged = git("rev-parse", "HEAD");
  const output = join(repo, "outputs");
  const meta = (commit: string) => spawnSync(process.execPath, [publisher, "metadata"], {
    cwd: repo, encoding: "utf8", env: { ...process.env, RELEASE_TAG: "v1.2.3", RELEASE_BRANCH: "main", GITHUB_SHA: commit, GITHUB_OUTPUT: output },
  });
  assert.equal(meta(reviewed).status, 0);
  assert.equal(readFileSync(output, "utf8"), "version=v1.2.3\n");
  rmSync(output);
  assert.notEqual(meta(unmerged).status, 0);
  assert.throws(() => readFileSync(output));
});

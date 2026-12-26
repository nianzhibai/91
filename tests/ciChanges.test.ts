import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import test, { type TestContext } from "node:test";
import { fileURLToPath } from "node:url";
import { parse } from "yaml";
import { classifyChanges, detectChanges } from "../.github/scripts/ci-changes.mjs";

test("change classification routes docs, frontend, backend, tests, and unknown/manual events safely", () => {
  const all = { frontend: true, backend: true, images: true };
  assert.deepEqual(classifyChanges(["README.md", "docs/README.md", "AGENTS.md", ".github/FUNDING.yml", ".github/dependabot.yml"]), { frontend: false, backend: false, images: false });
  for (const path of ["install.sh", "Dockerfile", ".github/workflows/ci.yml", ".github/docker-bake.hcl", "new-build-input"]) {
    assert.deepEqual(classifyChanges([path]), all, path);
  }
  for (const path of ["package.json", "sdk/src/index.ts", "tests/deploymentMigration.test.ts"]) {
    assert.deepEqual(classifyChanges([path]), { frontend: true, backend: false, images: false }, path);
  }
  assert.deepEqual(classifyChanges(["backend/internal/api/admin.go"]), all);
  for (const path of ["backend/cmd/server/main_test.go", "backend/integration/restore_preview_test.go"]) {
    assert.deepEqual(classifyChanges([path]), { frontend: true, backend: true, images: false }, path);
  }
  for (const env of [{ GITHUB_EVENT_NAME: "workflow_dispatch" }, { GITHUB_EVENT_NAME: "pull_request", GITHUB_EVENT_PATH: "/missing/ci-event.json" }, { GITHUB_EVENT_NAME: "push" }]) {
    assert.deepEqual(detectChanges(env), all);
  }
});

function pushFixture(t: TestContext) {
  const root = mkdtempSync(join(tmpdir(), "91-ci-diff-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const directory = join(root, "repository");
  const bin = join(root, "bin");
  mkdirSync(directory); mkdirSync(bin);
  const git = (...args: string[]) => {
    const result = spawnSync("git", args, { cwd: directory, encoding: "utf8" });
    assert.equal(result.status, 0, result.stderr);
    return result.stdout.trim();
  };
  git("init", "-q");
  git("config", "user.name", "CI test");
  git("config", "user.email", "ci@example.invalid");
  const commit = (path: string, content: string) => {
    mkdirSync(dirname(join(directory, path)), { recursive: true });
    writeFileSync(join(directory, path), content);
    git("add", "-A"); git("commit", "-qm", `Change ${path}`);
    return git("rev-parse", "HEAD");
  };
  writeFileSync(join(bin, "gh"), `#!/bin/sh\nprintf '{"workflow_runs":[{"head_sha":"%s"}]}' "$LAST_SUCCESS"\n`, { mode: 0o755 });
  const detect = (lastSuccess: string) => {
    const output = join(root, "outputs");
    rmSync(output, { force: true });
    const result = spawnSync(process.execPath, [fileURLToPath(new URL("../.github/scripts/ci-changes.mjs", import.meta.url))], {
      cwd: directory, encoding: "utf8", env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, GITHUB_EVENT_NAME: "push",
        GITHUB_REPOSITORY: "example/91", GITHUB_WORKFLOW_REF: "example/91/.github/workflows/ci.yml@refs/heads/main", GITHUB_REF_NAME: "main",
        GITHUB_SHA: git("rev-parse", "HEAD"), GITHUB_OUTPUT: output, LAST_SUCCESS: lastSuccess },
    });
    assert.equal(result.status, 0, result.stderr);
    return readFileSync(output, "utf8");
  };
  return { git, commit, detect };
}

test("push detection handles renames into docs, unbuilt history, and missing/unrelated last success", (t) => {
  const f = pushFixture(t);
  const all = "frontend=true\nbackend=true\nimages=true\n";
  const base = f.commit("install.sh", "install\n");
  f.git("mv", "install.sh", "README.md"); f.git("commit", "-qm", "Move source");
  assert.equal(f.detect(base), all);

  const docs = f.commit("docs/guide.md", "guide\n");
  assert.equal(f.detect(f.git("rev-parse", "HEAD~1")), "frontend=false\nbackend=false\nimages=false\n");
  assert.equal(f.detect(docs), all);
  assert.equal(f.detect(""), all);

  f.git("checkout", "-q", "-b", "other");
  const unrelated = f.commit("README.md", "other\n");
  f.git("checkout", "-q", "-");
  assert.equal(f.detect(unrelated), all);
});

test("CI Check jobs reject failed, canceled, and unexpectedly skipped jobs", (t) => {
  const directory = mkdtempSync(join(tmpdir(), "91-ci-check-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));

  const checksWf = parse(readFileSync(new URL("../.github/workflows/checks.yml", import.meta.url), "utf8"));
  const runChecks = (frontend: string, backend: string, requested = true) => spawnSync("bash", ["-e", "-o", "pipefail", "-c", checksWf.jobs.check.steps[0].run], {
    encoding: "utf8", env: { ...process.env, GITHUB_STEP_SUMMARY: join(directory, "summary"),
      REQUESTED: JSON.stringify({ frontend: requested, backend: requested }),
      RESULTS: JSON.stringify({ frontend: { result: frontend }, backend: { result: backend } }) },
  });
  assert.equal(runChecks("success", "success").status, 0);
  assert.equal(runChecks("skipped", "skipped", false).status, 0);
  for (const status of ["failure", "cancelled", "skipped"]) {
    assert.notEqual(runChecks(status, "success").status, 0, status);
    assert.notEqual(runChecks("success", status).status, 0, status);
  }

  const ciWf = parse(readFileSync(new URL("../.github/workflows/ci.yml", import.meta.url), "utf8"));
  const runCI = (checks: string, frontendBundle: string, images: string, affected = "true", changes = "success") => spawnSync("bash", ["-e", "-o", "pipefail", "-c", ciWf.jobs.check.steps[0].run], {
    encoding: "utf8", env: { ...process.env, GITHUB_STEP_SUMMARY: join(directory, "summary"), RESULTS: JSON.stringify({
      changes: { result: changes, outputs: { images: affected } }, checks: { result: checks }, "frontend-bundle": { result: frontendBundle }, images: { result: images },
    }) },
  });
  assert.equal(runCI("success", "success", "success").status, 0);
  assert.equal(runCI("success", "skipped", "skipped", "false").status, 0);
  for (const status of ["failure", "cancelled", "skipped"]) {
    assert.notEqual(runCI(status, "success", "success").status, 0, status);
    assert.notEqual(runCI("success", status, "success").status, 0, status);
    assert.notEqual(runCI("success", "success", status).status, 0, status);
  }
  assert.notEqual(runCI("success", "skipped", "skipped", "false", "failure").status, 0);
});

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { parse } from "yaml";

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), "utf8");

test("toolchains, dependency allowlist, and release/CI publish gates stay synchronized", () => {
  const pkg = JSON.parse(read("../package.json")) as {
    allowScripts?: Record<string, boolean>;
    engines?: Record<string, string>;
    packageManager?: string;
  };
  const nodeVersion = read("../.nvmrc").trim();
  const goModVersion = read("../backend/go.mod").match(/^go\s+(\d+\.\d+\.\d+)\s*$/m)?.[1];
  const dockerfile = read("../Dockerfile");

  assert.deepEqual(pkg.allowScripts, { "esbuild@0.28.1": true, "fsevents@2.3.3": true });
  assert.equal(pkg.engines?.node, `^${nodeVersion}`);
  assert.match(pkg.packageManager ?? "", /^npm@\d+\.\d+\.\d+$/);
  assert.equal(pkg.engines?.npm, `^${pkg.packageManager!.slice(4)}`);
  assert.ok(goModVersion, "backend/go.mod must pin a Go version");
  assert.match(dockerfile, new RegExp(`^FROM\\s+--platform=\\$BUILDPLATFORM\\s+golang:${goModVersion.replaceAll(".", "\\.")}-bookworm\\s+AS\\s+backend\\s*$`, "m"));
  assert.match(dockerfile, new RegExp(`^FROM\\s+--platform=\\$BUILDPLATFORM\\s+golang:${goModVersion.replaceAll(".", "\\.")}-bookworm\\s+AS\\s+frontend\\s*$`, "m"));
  assert.match(dockerfile, /^COPY frontend\.lock\.json /m);

  const ci = parse(read("../.github/workflows/ci.yml"));
  assert.deepEqual(ci.jobs.publish.needs, ["changes", "checks", "images"]);
  assert.equal(ci.concurrency["cancel-in-progress"], "${{ github.event_name == 'pull_request' }}");

  const release = parse(read("../.github/workflows/release.yml")).jobs;
  assert.deepEqual(release.checks.with, { frontend: true, backend: true });
  assert.deepEqual(release.publish.needs, ["preflight", "checks", "images", "packages"]);
  assert.deepEqual(Object.keys(parse(read("../.github/workflows/docker-build.yml")).on), ["workflow_call"]);
});

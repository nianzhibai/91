import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test, { type TestContext } from "node:test";

const publishScript = fileURLToPath(new URL("../.github/scripts/publish-images.sh", import.meta.url));
const image = "ghcr.io/example/91";
const digests = {
  amd64: `sha256:${"a".repeat(64)}`,
  arm64: `sha256:${"b".repeat(64)}`,
  "rockchip-arm64": `sha256:${"c".repeat(64)}`,
};

function publication(t: TestContext) {
  const directory = mkdtempSync(join(tmpdir(), "docker-publish-"));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const bin = join(directory, "bin");
  const argsFile = join(directory, "docker-args");
  mkdirSync(bin);
  writeFileSync(join(bin, "docker"), `#!/bin/sh\nprintf '%s\\0' "$@" >> "$DOCKER_ARGS_FILE"\nprintf '\\n' >> "$DOCKER_ARGS_FILE"\n`, { mode: 0o755 });
  const digestPath = (arch: string) => join(directory, "digests", `docker-digests-${arch}`, "digest.txt");
  for (const [arch, digest] of Object.entries(digests)) {
    mkdirSync(join(directory, "digests", `docker-digests-${arch}`), { recursive: true });
    writeFileSync(digestPath(arch), `${digest}\n`);
  }
  return {
    digestPath,
    run(tags: string, sourceTag = "") {
      const result = spawnSync("bash", [publishScript], {
        encoding: "utf8",
        env: { ...process.env, PATH: `${bin}:${process.env.PATH ?? ""}`, RUNNER_TEMP: directory, DIGEST_DIR: join(directory, "digests"), SOURCE_TAG: sourceTag, DOCKER_ARGS_FILE: argsFile, IMAGE: image, TAGS: tags },
      });
      assert.ifError(result.error);
      const calls = existsSync(argsFile) ? readFileSync(argsFile, "utf8").trimEnd().split("\n").map((line) => line.split("\0").slice(0, -1)) : [];
      return { ...result, args: calls[0] ?? null, calls };
    },
  };
}

test("manifest publication combines architectures and channel promotion reuses version tags", (t) => {
  const f1 = publication(t);
  const tags = ["v1.2.3", "stable"];
  const published = f1.run(`\n${tags.map((tag) => `${image}:${tag}`).join("\n")}\n`);
  assert.equal(published.status, 0, published.stderr);
  assert.deepEqual(published.calls, [
    ["buildx", "imagetools", "create", "--tag", `${image}:v1.2.3`, "--tag", `${image}:stable`, `${image}@${digests.amd64}`, `${image}@${digests.arm64}`],
    ["buildx", "imagetools", "create", "--tag", `${image}:v1.2.3-rockchip`, "--tag", `${image}:stable-rockchip`, `${image}@${digests["rockchip-arm64"]}`],
  ]);

  const f2 = publication(t);
  for (const arch of Object.keys(digests)) rmSync(f2.digestPath(arch));
  const promoted = f2.run(`${image}:stable`, "v1.2.3");
  assert.equal(promoted.status, 0, promoted.stderr);
  assert.deepEqual(promoted.calls, [
    ["buildx", "imagetools", "create", "--tag", `${image}:stable`, `${image}:v1.2.3`],
    ["buildx", "imagetools", "create", "--tag", `${image}:stable-rockchip`, `${image}:v1.2.3-rockchip`],
  ]);
});

test("manifest publication rejects missing digests, malformed digests, and empty tags before updating tags", (t) => {
  for (const arch of Object.keys(digests)) {
    const missing = publication(t);
    rmSync(missing.digestPath(arch));
    assert.notEqual(missing.run(`${image}:main`).status, 0);
    assert.equal(missing.run(`${image}:main`).args, null);

    const malformed = publication(t);
    writeFileSync(malformed.digestPath(arch), "sha256:incomplete\n");
    const res = malformed.run(`${image}:main`);
    assert.notEqual(res.status, 0);
    assert.equal(res.args, null);
  }
  const emptyTags = publication(t);
  const res = emptyTags.run("\n\n");
  assert.notEqual(res.status, 0);
  assert.equal(res.args, null);
});

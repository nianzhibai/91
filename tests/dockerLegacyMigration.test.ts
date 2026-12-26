import assert from "node:assert/strict";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import test, { type TestContext } from "node:test";
import { parse } from "yaml";
import { fixture, oldImage, requiresCompose, requiresMigration, service, succeeded } from "./helpers/dockerDeploymentFixture.ts";

function legacyDeployment(t: TestContext) {
  const f = fixture(t);
  const cfg = parse(readFileSync(f.target, "utf8"));
  const app = cfg.services[service];
  delete cfg.services[service];
  app.container_name = "video-site-91";
  app.ports = ["8181:9191"];
  app.volumes = ["./private data:/opt/video-site-91/data"];
  cfg.services["video-site-91"] = app;
  cfg.services.sidecar = { image: "busybox", depends_on: { "video-site-91": { condition: "service_started" } } };
  writeFileSync(f.target, JSON.stringify(cfg));
  mkdirSync(join(f.root, "private data"));
  writeFileSync(join(f.root, "private data/video-site.db"), "original database");
  return f;
}

test("legacy Compose migration renames service, preserves overlays/anchors/networks, and rejects unsafe states", requiresCompose, (t) => {
  // Rejects anonymous data, simultaneous services, and old target images before touching containers.
  const anon = legacyDeployment(t);
  const ac = parse(readFileSync(anon.target, "utf8"));
  ac.services["video-site-91"].volumes = ["/opt/video-site-91/data"];
  writeFileSync(anon.target, JSON.stringify(ac));
  assert.notEqual(anon.run(["update"]).status, 0);
  assert.deepEqual(anon.state().starts, []);

  const both = legacyDeployment(t);
  const bc = parse(readFileSync(both.target, "utf8"));
  bc.services[service] = { image: "busybox" };
  writeFileSync(both.target, JSON.stringify(bc));
  assert.notEqual(both.run(["update"]).status, 0);

  const oldImg = legacyDeployment(t);
  oldImg.changeState({ missingCurrentTemplates: true });
  assert.notEqual(oldImg.run(["update"]).status, 0);
});

test("legacy Compose migration migrates service/overlays/anchors and handles startup and DB-filename failures", requiresMigration, (t) => {
  const f = legacyDeployment(t);
  writeFileSync(f.target, `x-common: &common\n  networks: {private: {}}\nservices:\n  video-site-91:\n    <<: *common\n    image: ghcr.io/nianzhibai/91:stable\n    container_name: video-site-91\n    volumes: ["./private data:/opt/video-site-91/data"]\n  sidecar:\n    <<: *common\n    image: busybox\n    depends_on: {video-site-91: {condition: service_started}}\nnetworks:\n  private: {}\n`);
  const overlay = join(f.root, "docker-compose.override.yml");
  writeFileSync(overlay, 'services:\n  video-site-91:\n    ports: !override ["8282:9191"]\n');
  succeeded(f.run(["update"]));
  const services = f.state().starts[0].services;
  assert.equal(services["video-site-91"], undefined);
  assert.equal(services[service].container_name, "91");
  assert.equal(services[service].ports[0].published, "8282");
  assert.partialDeepStrictEqual(services[service].volumes, [
    { type: "bind", source: join(f.root, "private data"), target: "/opt/video-site-91/data" },
  ]);
  assert.equal(readFileSync(join(f.root, "private data/video-site.db"), "utf8"), "original database");
  assert.ok(services[service].networks.private.aliases.includes("video-site-91"));
  assert.equal(services.sidecar.networks.private.aliases?.includes("video-site-91") ?? false, false);
  assert.equal(services.sidecar.depends_on[service].condition, "service_started");

  // Failed DB filename upgrade keeps new deployment stopped rather than rolling back to incompatible image.
  const dbFail = legacyDeployment(t);
  dbFail.changeState({ failStart: true, oldDatabaseFilename: "<no value>", newDatabaseFilename: "91.db" });
  assert.notEqual(dbFail.run(["update"]).status, 0);
  assert.equal(dbFail.state().starts.length, 1);
  assert.ok(dbFail.raw().services[service]);
  dbFail.changeState({ failStart: false, oldDatabaseFilename: "91.db" });
  succeeded(dbFail.run(["update"]));

  // Regular startup failure restores previous compose & image.
  const rb = legacyDeployment(t);
  const before = readFileSync(rb.target, "utf8");
  rb.changeState({ failStart: true });
  assert.notEqual(rb.run(["update"]).status, 0);
  assert.equal(readFileSync(rb.target, "utf8"), before);
  assert.equal(rb.state().starts[1].services["video-site-91"].image, oldImage);
});

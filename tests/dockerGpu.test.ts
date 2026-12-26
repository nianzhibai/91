import assert from "node:assert/strict";
import { chmodSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import test from "node:test";
import { parse } from "yaml";
import { defaultGPUs, fixture, freshDeployment, nvidiaDevice, requiresCompose, secondNvidiaGPU, service, succeeded, vaapiDevice } from "./helpers/dockerDeploymentFixture.ts";

test("GPU selection, switching, idempotency, cancellation, and overlay conflict rejection work safely", requiresCompose, (t) => {
  // Interactive selection retries invalid input and cleans stale GPU keys.
  const f = fixture(t);
  const cfg = parse(readFileSync(f.target, "utf8"));
  Object.assign(cfg.services[service], { devices: ["/dev/fuse:/dev/fuse", "/dev/dri:/dev/dri"], runtime: "nvidia", gpus: "all" });
  writeFileSync(f.target, JSON.stringify(cfg));
  chmodSync(f.target, 0o600);
  succeeded(f.run(["gpu"], { TEST_READY_GPU: "vaapi nvidia" }, "\ninvalid\n2\n"));
  const s = f.raw().services[service];
  assert.equal(s.runtime, undefined);
  assert.deepEqual(s.deploy.resources.reservations.devices[0].device_ids, [nvidiaDevice]);
  assert.equal(s.environment.NVIDIA_DRIVER_CAPABILITIES, "compute,video,utility");
  assert.equal(statSync(f.target).mode & 0o777, 0o600);

  // Repeated matching detection is a no-op; switching to VAAPI cleans NVIDIA; no GPU removes stale access.
  const beforeNoop = readFileSync(f.target, "utf8");
  const startsBefore = f.state().starts.length;
  succeeded(f.run(["gpu"], { TEST_READY_GPU: "nvidia" }));
  assert.equal(readFileSync(f.target, "utf8"), beforeNoop);
  assert.equal(f.state().starts.length, startsBefore);

  succeeded(f.run(["gpu"], { TEST_READY_GPU: "vaapi" }));
  assert.deepEqual(f.raw().services[service].devices.map((d: any) => d.source).sort(), [vaapiDevice, "/dev/fuse"]);
  assert.equal(f.raw().services[service].deploy, undefined);

  // Subsequent CPU fallback on the same deployment works after NVIDIA -> VAAPI cleanup.
  succeeded(f.run(["gpu"]));
  assert.equal(f.raw().services[service].deploy, undefined);
  assert.deepEqual(f.raw().services[service].devices.map((d: any) => d.source), ["/dev/fuse"]);

  // Leaving NVIDIA preserves sibling deploy settings, removes empty devices lists, and self-heals Compose v2 null reservation devices.
  const keepOut = f.functions(`json -n '{
      pruned: ({devices:["/dev/dri:/dev/dri"],deploy:{resources:{limits:{cpus:"2"},reservations:{devices:[{driver:"nvidia"}]}}}} | remove_gpu),
      healed: ({services:{"91":{deploy:{resources:{reservations:{devices:null}}}}}} | configure_gpu("keep";"";[];{}))
    }'`);
  succeeded(keepOut);
  const parsed = JSON.parse(keepOut.stdout);
  assert.equal(parsed.pruned.devices, undefined);
  assert.deepEqual(parsed.pruned.deploy, { resources: { limits: { cpus: "2" } } });
  assert.equal(parsed.healed.services[service].deploy, undefined);

  // EOF/q aborts without changes.
  const cancel = fixture(t);
  const orig = readFileSync(cancel.target, "utf8");
  assert.notEqual(cancel.run(["gpu"], { TEST_READY_GPU: "vaapi nvidia" }, "q\n").status, 0);
  assert.equal(readFileSync(cancel.target, "utf8"), orig);
  assert.deepEqual(cancel.state().starts, []);

  // Overlay overriding GPU aborts without touching files.
  const ov = fixture(t);
  const overlay = join(ov.root, "gpu-overlay.yml");
  writeFileSync(overlay, JSON.stringify({ services: { [service]: { privileged: true, deploy: { resources: { reservations: { devices: [{ driver: "nvidia", device_ids: [secondNvidiaGPU.device], capabilities: ["gpu"] }] } } } } } }));
  writeFileSync(join(ov.root, ".env"), `COMPOSE_FILE=${ov.target}:${overlay}\n`);
  assert.notEqual(ov.run(["gpu"], { TEST_READY_GPU: "nvidia" }).status, 0);
  assert.deepEqual(ov.state().starts, []);
});

test("host GPU detection checks NVIDIA runtime, VAAPI/Rockchip rootless access, and rejects remote hosts", requiresCompose, (t) => {
  const probeHost = `rockchip_devices() { printf '%s\\n' "\${TEST_ROCKCHIP_DEVICES:-}"; }; list_render_devices() { printf '%s\\n' "\${TEST_RENDER_DEVICES:-}"; }; render_vendor() { printf '%s\\n' "\${TEST_RENDER_VENDOR:-0x8086}"; }; render_device_name() { printf 'Intel GPU\\n'; }; pci_gpu_vendors() { printf '%s\\n' "\${TEST_PCI_VENDORS:-}"; }; docker info --format '{{json .}}' > "$TEST_DEPLOYMENT/info.json"; detect_host_gpu "$TEST_DEPLOYMENT/info.json"; printf '%s\\n' "$GPU_CHOICES"`;
  const f = fixture(t);
  const both = f.functions(probeHost, { TEST_RENDER_DEVICES: vaapiDevice, TEST_NVIDIA_MODE: "ready" });
  succeeded(both);
  assert.deepEqual(JSON.parse(both.stdout.trim()), [defaultGPUs.vaapi, defaultGPUs.nvidia]);

  const rk = f.functions(probeHost, { TEST_ROCKCHIP_DEVICES: defaultGPUs.rockchip.devices!.join("\n") });
  succeeded(rk);
  assert.deepEqual(JSON.parse(rk.stdout.trim()), [defaultGPUs.rockchip]);

  f.changeState({ info: { Runtimes: {}, OperatingSystem: "Debian", SecurityOptions: ["name=rootless"] } });
  const rootless = f.functions(probeHost, { TEST_RENDER_DEVICES: "/missing-render", TEST_NVIDIA_MODE: "ready" });
  succeeded(rootless);
  assert.match(rootless.stdout, /\[\]\s*$/);

  assert.notEqual(f.functions(probeHost, { DOCKER_HOST: "ssh://example.test" }).status, 0);
});

test("Rockchip variant maps devices, enforces variant/image parity, switches cleanly, and rolls back on failure", requiresCompose, (t) => {
  const fresh = freshDeployment(t);
  succeeded(fresh.run(["install", "--image", "stable-rockchip"]));
  assert.equal(fresh.raw().services[service].image, "ghcr.io/nianzhibai/91:stable-rockchip");

  // Standard image cannot attach Rockchip devices.
  assert.notEqual(fixture(t).run(["gpu"], { TEST_READY_GPU: "rockchip" }).status, 0);

  // Rockchip image attaches devices and blocks switching to standard image while devices remain.
  const rk = fixture(t);
  const cfg = parse(readFileSync(rk.target, "utf8"));
  cfg.services[service].image = "ghcr.io/nianzhibai/91:stable-rockchip";
  cfg.services[service].devices = ["/dev/fuse:/dev/fuse"];
  writeFileSync(rk.target, JSON.stringify(cfg));
  succeeded(rk.run(["gpu"], { TEST_READY_GPU: "rockchip", TEST_MEDIA_VARIANT: "rockchip" }));
  assert.deepEqual(rk.raw().services[service].devices.map((d: any) => d.source), ["/dev/fuse", ...defaultGPUs.rockchip.devices!]);
  assert.notEqual(rk.run(["update", "--image", "stable"]).status, 0);

  // Switching to VAAPI strips Rockchip devices.
  succeeded(rk.run(["gpu"], { TEST_READY_GPU: "vaapi" }));
  assert.deepEqual(rk.raw().services[service].devices.map((d: any) => d.source), ["/dev/fuse", vaapiDevice]);

  // Startup failure rolls back Rockchip changes.
  const fail = fixture(t);
  const fcfg = parse(readFileSync(fail.target, "utf8"));
  fcfg.services[service].image = "ghcr.io/nianzhibai/91:stable-rockchip";
  writeFileSync(fail.target, JSON.stringify(fcfg));
  const orig = readFileSync(fail.target, "utf8");
  fail.changeState({ failStart: true });
  assert.notEqual(fail.run(["gpu"], { TEST_READY_GPU: "rockchip", TEST_MEDIA_VARIANT: "rockchip" }).status, 0);
  assert.equal(readFileSync(fail.target, "utf8"), orig);
});

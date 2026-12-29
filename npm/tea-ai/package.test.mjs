import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { pathToFileURL } from "node:url";

import { ALL_TARGETS, stageNpmPackages } from "../../scripts/stage-npm-packages.mjs";

test("stage-npm-packages produces 5-platform @futuretea/tea-ai packages with binary resolution, CLI shim, and extension import", async () => {
  const tmpRoot = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-npm-stage-")));
  const binDir = path.join(tmpRoot, "bins");
  const scopeDir = path.join(tmpRoot, "node_modules", "@futuretea");
  const homeDir = path.join(tmpRoot, "home");
  fs.mkdirSync(binDir, { recursive: true });
  fs.mkdirSync(homeDir, { recursive: true });

  const newToken = "upgraded-token-050";
  const server = http.createServer((req, res) => {
    if (req.url === "/_internal/health" && req.headers.authorization === "Bearer stale-tok") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ status: "ok", version: "0.4.0" }));
      return;
    }
    if (req.headers.authorization !== `Bearer ${newToken}`) {
      res.writeHead(401, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "unauthorized" }));
      return;
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    if (req.url === "/v1/tea-ai/status") {
      res.end(JSON.stringify({ status: "ok", version: "0.5.0", mode: "local", providers_count: 1, groups_count: 0 }));
      return;
    }
    res.end(JSON.stringify({}));
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const addr = `127.0.0.1:${server.address().port}`;

  // Create mock binaries for all 5 platforms (including win32-x64-msvc .exe).
  for (const t of ALL_TARGETS) {
    const srcName = t.os === "win32" ? `tea-ai-${t.id}.exe` : `tea-ai-${t.id}`;
    const p = path.join(binDir, srcName);
    fs.writeFileSync(
      p,
      `#!/bin/sh
if [ "$1" = "version" ]; then
  printf 'tea-ai 0.5.0 (%s)\\n' "${t.id}"
  exit 0
fi
if [ "$1" = "daemon" ] && [ "$2" = "restart" ]; then
  printf '%s' '{"pid":99,"addr":"${addr}","token":"${newToken}","version":"0.5.0"}' > "$TEA_AI_HOME/daemon.json"
  exit 0
fi
exit 1
`,
      { mode: 0o755 },
    );
  }

  try {
    stageNpmPackages({ version: "0.5.0", binDir, outDir: scopeDir });

    // 1. Validate manifests, bin names, and LICENSE for all 5 platform packages.
    assert.equal(ALL_TARGETS.length, 5);
    for (const t of ALL_TARGETS) {
      const pDir = path.join(scopeDir, `tea-ai-${t.id}`);
      const pkg = JSON.parse(fs.readFileSync(path.join(pDir, "package.json"), "utf8"));
      assert.equal(pkg.name, t.pkg);
      assert.equal(pkg.version, "0.5.0");
      assert.deepEqual(pkg.publishConfig, { access: "public" });
      assert.deepEqual(pkg.os, [t.os]);
      assert.deepEqual(pkg.cpu, [t.cpu]);
      assert.equal(pkg.preferUnplugged, true);
      assert.ok(fs.existsSync(path.join(pDir, "LICENSE")));
      assert.ok(fs.existsSync(path.join(pDir, "bin", t.binName)));
    }

    const mainDir = path.join(scopeDir, "tea-ai");
    const mainPkg = JSON.parse(fs.readFileSync(path.join(mainDir, "package.json"), "utf8"));
    assert.equal(mainPkg.name, "@futuretea/tea-ai");
    assert.equal(mainPkg.version, "0.5.0");
    assert.deepEqual(mainPkg.publishConfig, { access: "public" });
    assert.equal(Object.keys(mainPkg.optionalDependencies).length, 5);
    for (const t of ALL_TARGETS) {
      assert.equal(mainPkg.optionalDependencies[t.pkg], "0.5.0");
    }
    assert.ok(fs.existsSync(path.join(mainDir, "index.d.ts")));
    assert.ok(fs.existsSync(path.join(mainDir, "targets.mjs")));
    assert.ok(mainPkg.files.includes("targets.mjs"));
    for (const mjs of ["fs-atomic.mjs", "daemon-client.mjs", "catalog.mjs", "models-json.mjs", "footer.mjs", "commands.mjs", "tea-ai-ext.mjs"]) {
      assert.ok(fs.existsSync(path.join(mainDir, "ext", mjs)), `missing ${mjs}`);
    }

    // 2. Direct ESM import from node_modules/ must succeed with zero TS-stripping issues.
    const mod = await import(`${pathToFileURL(path.join(mainDir, "index.mjs")).href}?t=${Date.now()}`);
    assert.equal(mod.PACKAGE_VERSION, "0.5.0");
    assert.equal(mod.SUPPORTED_TARGETS.length, 5);
    assert.deepEqual(mod.SUPPORTED_TARGETS, ALL_TARGETS);
    assert.equal(mod.perTokenToPerMillion("0.0000003"), 0.3);

    // 3. Binary resolution across platforms (including win32 .exe and TEA_AI_BIN override).
    assert.equal(mod.resolveBinaryPath({ env: { TEA_AI_BIN: "/custom/tea-ai" } }), "/custom/tea-ai");
    const winBin = mod.resolveBinaryPath({ env: {}, platform: "win32", arch: "x64" });
    assert.equal(winBin, path.join(scopeDir, "tea-ai-win32-x64-msvc", "bin", "tea-ai.exe"));
    assert.equal(mod.resolveBinaryPath({ env: {}, platform: "freebsd", arch: "x64" }), null);

    const currentTarget = ALL_TARGETS.find((t) => t.os === process.platform && t.cpu === process.arch);
    if (currentTarget) {
      const resolved = mod.resolveBinaryPath({ env: {} });
      assert.equal(resolved, path.join(scopeDir, `tea-ai-${currentTarget.id}`, "bin", currentTarget.binName));

      // POSIX shell mock binaries are executable on Unix platforms; Windows binary resolution is already verified above.
      if (process.platform !== "win32") {
        // 4. CLI shim invokes platform binary cleanly.
        const shimOut = execFileSync(process.execPath, [path.join(mainDir, "bin", "tea-ai.mjs"), "version"], {
          env: { ...process.env, TEA_AI_BIN: "" },
          encoding: "utf8",
        });
        assert.match(shimOut, new RegExp(`tea-ai 0\\.5\\.0 \\(${currentTarget.id}\\)`));

        // 5. Embedded registerTeaAIExtension defaults binPath + expectedVersion and auto-upgrades stale daemon.
        fs.writeFileSync(
          path.join(homeDir, "daemon.json"),
          JSON.stringify({ pid: 1, addr, token: "stale-tok", version: "0.4.0" }),
          { mode: 0o600 },
        );
        const cmds = new Map();
        const pi = { on() {}, registerCommand(n, o) { cmds.set(n, o); }, registerProvider() {} };
        mod.registerTeaAIExtension(pi, { env: {}, homeDir });
        const notes = [];
        await cmds.get("ai").handler("status", { ui: { notify: (msg) => notes.push(msg) } });
        assert.match(notes[0] ?? "", /tea-ai 0\.5\.0/);

        // 6. CLI shim forwards SIGTERM cleanly without orphaning child processes.
        const termFile = path.join(tmpRoot, "child-terminated");
        const sigBin = path.join(tmpRoot, "sig-child.sh");
        fs.writeFileSync(
          sigBin,
          `#!/bin/sh
trap 'printf "ok" > "${termFile}"; exit 0' TERM
printf 'ready\\n'
while :; do sleep 0.05; done
`,
          { mode: 0o755 },
        );
        const proc = spawn(process.execPath, [path.join(mainDir, "bin", "tea-ai.mjs")], {
          env: { ...process.env, TEA_AI_BIN: sigBin },
          stdio: ["ignore", "pipe", "pipe"],
        });
        try {
          const exitP = new Promise((resolve) => proc.once("exit", (code, sig) => resolve({ code, sig })));
          await new Promise((resolve, reject) => {
            let out = "";
            const timer = setTimeout(() => reject(new Error("timeout waiting for child ready")), 10_000);
            proc.stdout.on("data", (c) => {
              out += c.toString("utf8");
              if (out.includes("ready")) {
                clearTimeout(timer);
                resolve();
              }
            });
          });
          proc.kill("SIGTERM");
          const exited = await exitP;
          assert.equal(exited.code, 0);
          assert.equal(fs.readFileSync(termFile, "utf8"), "ok");
        } finally {
          if (proc.exitCode === null && proc.signalCode === null) proc.kill("SIGKILL");
        }
      }
    }
  } finally {
    server.close();
    fs.rmSync(tmpRoot, { recursive: true, force: true });
  }
});

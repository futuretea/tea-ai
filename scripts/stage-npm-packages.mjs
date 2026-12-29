#!/usr/bin/env node
/**
 * Stages publishable npm packages for @futuretea/tea-ai and its 5 platform
 * binary packages (darwin-arm64, darwin-x64, linux-x64-gnu, linux-arm64-gnu,
 * win32-x64-msvc).
 *
 * Uses Node.js 22.18+ built-in stripTypeScriptTypes so integrations/tea/*.ts
 * stays the single TypeScript source of truth while publishing standard ESM
 * (.mjs + .d.ts) with zero runtime npm dependencies.
 */

import fs from "node:fs";
import { stripTypeScriptTypes } from "node:module";
import path from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const REPO_URL = "git+https://github.com/futuretea/tea-ai.git";
const HOMEPAGE_URL = "https://github.com/futuretea/tea-ai#readme";
const BUGS_URL = "https://github.com/futuretea/tea-ai/issues";
const SEMVER_RE = /^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/;

export const ALL_TARGETS = Object.freeze([
  { id: "darwin-arm64", os: "darwin", cpu: "arm64", pkg: "@futuretea/tea-ai-darwin-arm64", binName: "tea-ai" },
  { id: "darwin-x64", os: "darwin", cpu: "x64", pkg: "@futuretea/tea-ai-darwin-x64", binName: "tea-ai" },
  { id: "linux-x64-gnu", os: "linux", cpu: "x64", pkg: "@futuretea/tea-ai-linux-x64-gnu", binName: "tea-ai" },
  { id: "linux-arm64-gnu", os: "linux", cpu: "arm64", pkg: "@futuretea/tea-ai-linux-arm64-gnu", binName: "tea-ai" },
  { id: "win32-x64-msvc", os: "win32", cpu: "x64", pkg: "@futuretea/tea-ai-win32-x64-msvc", binName: "tea-ai.exe" },
]);

const EXT_SOURCE_FILES = [
  "fs-atomic.ts",
  "daemon-client.ts",
  "catalog.ts",
  "models-json.ts",
  "footer.ts",
  "commands.ts",
  "tea-ai-ext.ts",
];

const ARG_FLAGS = { "--version": "version", "--bin-dir": "binDir", "--out": "outDir", "--targets": "targets" };

function parseArgs(argv) {
  const opts = { version: "", binDir: "", outDir: "", targets: "" };
  for (let i = 0; i < argv.length; i += 1) {
    const key = ARG_FLAGS[argv[i]];
    if (!key) throw new Error(`unknown argument: ${argv[i]}`);
    opts[key] = argv[++i] ?? "";
  }
  if (!opts.version || !SEMVER_RE.test(opts.version)) {
    throw new Error(`valid semver --version is required (got ${JSON.stringify(opts.version)})`);
  }
  if (!opts.binDir || !opts.outDir) throw new Error("--bin-dir and --out are required");
  return opts;
}

function selectTargets(rawTargets) {
  if (!rawTargets.trim()) return [...ALL_TARGETS];
  const wanted = rawTargets.split(",").map((s) => s.trim()).filter(Boolean);
  return wanted.map((id) => {
    const found = ALL_TARGETS.find((t) => t.id === id);
    if (!found) throw new Error(`unsupported target: ${id}`);
    return found;
  });
}

function writeJSON(filePath, value) {
  fs.mkdirSync(path.dirname(filePath), { recursive: true });
  fs.writeFileSync(filePath, JSON.stringify(value, null, 2) + "\n", "utf8");
}

function copyLicense(destDir) {
  fs.copyFileSync(path.join(REPO_ROOT, "LICENSE"), path.join(destDir, "LICENSE"));
}

function stagePlatformPackage(target, version, binDir, outDir) {
  const srcName = target.os === "win32" ? `tea-ai-${target.id}.exe` : `tea-ai-${target.id}`;
  const srcBin = path.join(binDir, srcName);
  if (!fs.existsSync(srcBin)) {
    throw new Error(`missing binary for ${target.id}: ${srcBin}`);
  }
  const pkgDir = path.join(outDir, `tea-ai-${target.id}`);
  fs.rmSync(pkgDir, { recursive: true, force: true });
  fs.mkdirSync(path.join(pkgDir, "bin"), { recursive: true });

  const destBin = path.join(pkgDir, "bin", target.binName);
  fs.copyFileSync(srcBin, destBin);
  if (target.os !== "win32") fs.chmodSync(destBin, 0o755);
  copyLicense(pkgDir);

  writeJSON(path.join(pkgDir, "package.json"), {
    name: target.pkg,
    version,
    description: `Prebuilt zero-CGO tea-ai binary for ${target.id}`,
    license: "MIT",
    publishConfig: { access: "public" },
    homepage: HOMEPAGE_URL,
    bugs: { url: BUGS_URL },
    repository: { type: "git", url: REPO_URL },
    os: [target.os],
    cpu: [target.cpu],
    preferUnplugged: true,
    files: [`bin/${target.binName}`, "LICENSE"],
  });
  return pkgDir;
}

function listExtensionSourceFiles(srcDir) {
  const disk = fs.readdirSync(srcDir).filter((f) => f.endsWith(".ts") && !f.includes(".test.")).sort();
  const expected = [...EXT_SOURCE_FILES].sort();
  if (disk.length !== expected.length || disk.some((f, i) => f !== expected[i])) {
    throw new Error(`EXT_SOURCE_FILES drift: expected [${expected.join(", ")}], found [${disk.join(", ")}]`);
  }
  return EXT_SOURCE_FILES;
}

function compileExtensionToMjs(extOutDir) {
  fs.mkdirSync(extOutDir, { recursive: true });
  const srcDir = path.join(REPO_ROOT, "integrations", "tea");
  const files = listExtensionSourceFiles(srcDir);
  const stems = files.map((f) => f.replace(/\.ts$/, "")).join("|");
  const importRe = new RegExp(`((?:from\\s+|import\\s*\\(\\s*)["']\\.\\/(?:${stems}))\\.ts(["'])`, "g");
  for (const file of files) {
    const src = fs.readFileSync(path.join(srcDir, file), "utf8");
    const stripped = stripTypeScriptTypes(src, { mode: "strip" });
    const rewritten = stripped.replace(importRe, "$1.mjs$2");
    if (/(?:from\s+|import\s*\(\s*)["']\.\/[^"']+\.ts["']/.test(rewritten)) {
      throw new Error(`unrewritten .ts import remained in compiled ${file}`);
    }
    fs.writeFileSync(path.join(extOutDir, file.replace(/\.ts$/, ".mjs")), rewritten, "utf8");
  }
}

function stageAggregatePackage(version, outDir) {
  const pkgDir = path.join(outDir, "tea-ai");
  fs.rmSync(pkgDir, { recursive: true, force: true });
  fs.mkdirSync(path.join(pkgDir, "bin"), { recursive: true });

  const tplDir = path.join(REPO_ROOT, "npm", "tea-ai");
  for (const name of ["index.mjs", "index.d.ts", "README.md"]) {
    fs.copyFileSync(path.join(tplDir, name), path.join(pkgDir, name));
  }
  const destShim = path.join(pkgDir, "bin", "tea-ai.mjs");
  fs.copyFileSync(path.join(tplDir, "bin", "tea-ai.mjs"), destShim);
  fs.chmodSync(destShim, 0o755);

  compileExtensionToMjs(path.join(pkgDir, "ext"));
  copyLicense(pkgDir);

  const optionalDependencies = {};
  for (const t of ALL_TARGETS) {
    optionalDependencies[t.pkg] = version;
  }

  writeJSON(path.join(pkgDir, "package.json"), {
    name: "@futuretea/tea-ai",
    version,
    description: "Lightweight zero-CGO LLM API gateway and @futuretea/tea native extension",
    license: "MIT",
    type: "module",
    publishConfig: { access: "public" },
    engines: { node: ">=22.18.0" },
    homepage: HOMEPAGE_URL,
    bugs: { url: BUGS_URL },
    repository: { type: "git", url: REPO_URL },
    keywords: ["ai", "llm", "gateway", "proxy", "openai", "anthropic", "gemini", "tea"],
    exports: {
      ".": {
        types: "./index.d.ts",
        import: "./index.mjs",
      },
    },
    bin: {
      "tea-ai": "./bin/tea-ai.mjs",
    },
    optionalDependencies,
    files: ["index.mjs", "index.d.ts", "bin/tea-ai.mjs", "ext/", "LICENSE", "README.md"],
  });
  return pkgDir;
}

export function stageNpmPackages({ version, binDir, outDir, targets = "" }) {
  const selected = selectTargets(targets);
  fs.mkdirSync(outDir, { recursive: true });
  const stagedPlatforms = selected.map((t) => stagePlatformPackage(t, version, binDir, outDir));
  const stagedMain = stageAggregatePackage(version, outDir);
  return { stagedMain, stagedPlatforms };
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const opts = parseArgs(process.argv.slice(2));
  const res = stageNpmPackages(opts);
  process.stdout.write(JSON.stringify(res, null, 2) + "\n");
}

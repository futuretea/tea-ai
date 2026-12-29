/**
 * Single source of truth for the 5 prebuilt @futuretea/tea-ai platform targets.
 * Pure data module with zero imports (shared by npm/tea-ai/index.mjs and
 * scripts/stage-npm-packages.mjs).
 */

export const SUPPORTED_TARGETS = Object.freeze([
  Object.freeze({ id: "darwin-arm64", os: "darwin", cpu: "arm64", pkg: "@futuretea/tea-ai-darwin-arm64", goos: "darwin", goarch: "arm64", binName: "tea-ai" }),
  Object.freeze({ id: "darwin-x64", os: "darwin", cpu: "x64", pkg: "@futuretea/tea-ai-darwin-x64", goos: "darwin", goarch: "amd64", binName: "tea-ai" }),
  Object.freeze({ id: "linux-x64-gnu", os: "linux", cpu: "x64", pkg: "@futuretea/tea-ai-linux-x64-gnu", goos: "linux", goarch: "amd64", binName: "tea-ai" }),
  Object.freeze({ id: "linux-arm64-gnu", os: "linux", cpu: "arm64", pkg: "@futuretea/tea-ai-linux-arm64-gnu", goos: "linux", goarch: "arm64", binName: "tea-ai" }),
  Object.freeze({ id: "win32-x64-msvc", os: "win32", cpu: "x64", pkg: "@futuretea/tea-ai-win32-x64-msvc", goos: "windows", goarch: "amd64", binName: "tea-ai.exe" }),
]);

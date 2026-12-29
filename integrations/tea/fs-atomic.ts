/**
 * Safe atomic filesystem writes (symlink-refusing, mode-preserving,
 * `proper-lockfile`-compatible `${file}.lock` directory lock), JSONC parsing,
 * and terminal text sanitization. Node.js built-ins only.
 */

import { chmod, lstat, mkdir, open, rename, rmdir, unlink } from "node:fs/promises";
import { dirname, resolve } from "node:path";

export const FILE_LOCK_TIMEOUT_MS = 5_000;
/** Matches `@futuretea/tea`'s `proper-lockfile` stale threshold (`10_000` ms). */
export const FILE_LOCK_STALE_MS = 10_000;

const ANSI_ESCAPE_RE = /\u001b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\u0007\u001b]*(?:\u0007|\u001b\\)|[PX^_][^\u001b]*\u001b\\)/g;
const CONTROL_AND_BIDI_RE = /[\u0000-\u001f\u007f-\u009f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]/g;

const inProcessLocks = new Map<string, Promise<void>>();

export function stripAnsi(text: string): string {
  return text.replace(ANSI_ESCAPE_RE, "");
}

export function sanitizeInline(text: string): string {
  return stripAnsi(text).replace(CONTROL_AND_BIDI_RE, " ").replace(/\s+/g, " ").trim();
}

export function hasUnsafeControlChars(text: string): boolean {
  CONTROL_AND_BIDI_RE.lastIndex = 0;
  return CONTROL_AND_BIDI_RE.test(text);
}

export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

export function parseJsonc(text: string): unknown {
  return JSON.parse(stripTrailingCommas(stripJsonComments(text.replace(/^\uFEFF/, ""))));
}

function readJsonStringEnd(text: string, start: number): number {
  let i = start + 1;
  while (i < text.length) {
    const ch = text[i];
    if (ch === "\\") {
      i += 2;
      continue;
    }
    if (ch === '"') return i;
    i += 1;
  }
  return text.length - 1;
}

function skipCommentEnd(text: string, start: number): { readonly next: number; readonly emit: string } | null {
  if (text[start] !== "/") return null;
  const nextCh = text[start + 1];
  if (nextCh === "/") {
    const nl = text.indexOf("\n", start + 2);
    return nl >= 0 ? { next: nl, emit: "\n" } : { next: text.length - 1, emit: "" };
  }
  if (nextCh === "*") {
    const end = text.indexOf("*/", start + 2);
    return { next: end >= 0 ? end + 1 : text.length - 1, emit: "" };
  }
  return null;
}

function stripJsonComments(text: string): string {
  let out = "";
  for (let i = 0; i < text.length; i += 1) {
    if (text[i] === '"') {
      const end = readJsonStringEnd(text, i);
      out += text.slice(i, end + 1);
      i = end;
      continue;
    }
    const comment = skipCommentEnd(text, i);
    if (comment) {
      out += comment.emit;
      i = comment.next;
      continue;
    }
    out += text[i];
  }
  return out;
}

const NON_VALUE_PREV = new Set(["", "[", "{", ","]);

function isTrailingComma(text: string, idx: number, prev: string): boolean {
  if (text[idx] !== "," || NON_VALUE_PREV.has(prev)) return false;
  let j = idx + 1;
  while (j < text.length && /\s/.test(text[j]!)) j += 1;
  const next = text[j];
  return next === "}" || next === "]";
}

function stripTrailingCommas(text: string): string {
  let out = "";
  let prev = "";
  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i]!;
    if (ch === '"') {
      const end = readJsonStringEnd(text, i);
      out += text.slice(i, end + 1);
      prev = '"';
      i = end;
      continue;
    }
    if (isTrailingComma(text, i, prev)) continue;
    out += ch;
    if (!/\s/.test(ch)) prev = ch;
  }
  return out;
}

function errCode(err: unknown): string | undefined {
  return (err as NodeJS.ErrnoException)?.code;
}

async function assertPathNotSymlink(filePath: string, expected: "file" | "dir"): Promise<number | undefined> {
  try {
    const st = await lstat(filePath);
    if (st.isSymbolicLink()) throw new Error(`Refusing to write through symbolic link: ${filePath}`);
    if (expected === "file" && !st.isFile()) throw new Error(`Expected regular file path: ${filePath}`);
    if (expected === "dir" && !st.isDirectory()) throw new Error(`Expected directory path: ${filePath}`);
    return st.mode & 0o777;
  } catch (err) {
    if (errCode(err) === "ENOENT") return undefined;
    throw err;
  }
}

async function ensureSafeParentDir(filePath: string): Promise<void> {
  const parent = dirname(resolve(filePath));
  if ((await assertPathNotSymlink(parent, "dir")) === undefined) {
    await mkdir(parent, { recursive: true, mode: 0o700 });
    await assertPathNotSymlink(parent, "dir");
  }
}

async function removeStaleLockDir(lockDir: string): Promise<boolean> {
  try {
    await rmdir(lockDir);
    return true;
  } catch (rmErr) {
    const code = errCode(rmErr);
    if (code === "ENOTEMPTY" || code === "EEXIST") {
      throw new Error(`Refusing to remove non-empty stale lock directory: ${lockDir}`);
    }
    if (code !== "ENOENT" && code !== "EBUSY" && code !== "EPERM") throw rmErr;
    return false;
  }
}

async function tryBreakStaleLock(lockDir: string): Promise<boolean> {
  let st;
  try {
    st = await lstat(lockDir);
  } catch (err) {
    if (errCode(err) === "ENOENT") return true;
    throw err;
  }
  if (st.isSymbolicLink()) throw new Error(`Refusing to acquire lock through symbolic link: ${lockDir}`);
  if (!st.isDirectory()) throw new Error(`Refusing to acquire lock on non-directory path: ${lockDir}`);
  if (Date.now() - st.mtimeMs <= FILE_LOCK_STALE_MS) return false;
  return removeStaleLockDir(lockDir);
}

function makeLockReleaser(lockDir: string, owned: { ino: number; dev: number; mtimeMs: number }): () => Promise<void> {
  return async () => {
    try {
      const cur = await lstat(lockDir);
      const sameOwner = owned.ino !== 0 ? cur.ino === owned.ino && cur.dev === owned.dev : cur.mtimeMs === owned.mtimeMs;
      if (cur.isDirectory() && sameOwner) await rmdir(lockDir).catch(() => {});
    } catch {
      return;
    }
  };
}

function isRetryableLockErr(code: string | undefined): boolean {
  return code === "EEXIST" || (process.platform === "win32" && code === "EPERM");
}

async function acquireDirectoryLock(lockDir: string): Promise<() => Promise<void>> {
  const deadline = Date.now() + FILE_LOCK_TIMEOUT_MS;
  let delayMs = 15;
  for (;;) {
    try {
      await mkdir(lockDir, { mode: 0o700 });
      try {
        return makeLockReleaser(lockDir, await lstat(lockDir));
      } catch (statErr) {
        await rmdir(lockDir).catch(() => {});
        throw statErr;
      }
    } catch (err) {
      const code = errCode(err);
      if (!isRetryableLockErr(code)) throw err;
      if (code === "EEXIST" && (await tryBreakStaleLock(lockDir)) && Date.now() < deadline) continue;
      if (Date.now() >= deadline) throw new Error(`Timed out waiting for file lock: ${lockDir}`);
      await new Promise((r) => setTimeout(r, delayMs));
      delayMs = Math.min(100, delayMs * 2);
    }
  }
}

export async function withFileLock<T>(filePath: string, fn: () => Promise<T>): Promise<T> {
  const canonical = resolve(filePath);
  const prev = inProcessLocks.get(canonical) ?? Promise.resolve();
  let releaseInProc!: () => void;
  const gate = new Promise<void>((resolveGate) => {
    releaseInProc = resolveGate;
  });
  const chained = prev.then(() => gate);
  inProcessLocks.set(canonical, chained);

  await prev;
  let releaseDiskLock: (() => Promise<void>) | undefined;
  try {
    await ensureSafeParentDir(canonical);
    await assertPathNotSymlink(canonical, "file");
    releaseDiskLock = await acquireDirectoryLock(`${canonical}.lock`);
    await assertPathNotSymlink(canonical, "file");
    return await fn();
  } finally {
    if (releaseDiskLock) await releaseDiskLock();
    releaseInProc();
    if (inProcessLocks.get(canonical) === chained) inProcessLocks.delete(canonical);
  }
}

export async function atomicWriteTextFile(
  filePath: string,
  content: string,
  options: { mode?: number } = {},
): Promise<void> {
  await ensureSafeParentDir(filePath);
  const existingMode = await assertPathNotSymlink(filePath, "file");
  const targetMode = options.mode ?? existingMode ?? 0o600;
  const tempPath = `${filePath}.${process.pid}.${Date.now().toString(36)}.${Math.random().toString(36).slice(2, 8)}.tmp`;
  try {
    const fh = await open(tempPath, "wx", targetMode);
    try {
      await fh.writeFile(content, "utf8");
      await fh.sync();
    } finally {
      await fh.close();
    }
    if (process.platform !== "win32") await chmod(tempPath, targetMode).catch(() => {});
    await rename(tempPath, filePath);
  } catch (err) {
    await unlink(tempPath).catch(() => {});
    throw err;
  }
}

function arraysEqual(a: readonly unknown[], b: readonly unknown[]): boolean {
  return a.length === b.length && a.every((item, idx) => jsonDeepEqual(item, b[idx]));
}

function objectsEqual(a: Record<string, unknown>, b: Record<string, unknown>): boolean {
  const keys = Object.keys(a);
  return keys.length === Object.keys(b).length && keys.every((k) => Object.hasOwn(b, k) && jsonDeepEqual(a[k], b[k]));
}

export function jsonDeepEqual(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (Array.isArray(a) && Array.isArray(b)) return arraysEqual(a, b);
  if (isPlainObject(a) && isPlainObject(b)) return objectsEqual(a, b);
  return false;
}

import { execFile } from "node:child_process";

export function probe(raw: string) {
  const m = /^(\d+)$/.exec(raw);
  if (m) execFile("tea-ai", ["version"], { windowsHide: true });
}

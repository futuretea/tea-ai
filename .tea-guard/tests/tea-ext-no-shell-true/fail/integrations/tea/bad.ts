import { spawn } from "node:child_process";

export function badSpawn() {
  spawn("tea-ai", ["version"], { shell: true });
}

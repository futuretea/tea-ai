import { exec, spawn } from "node:child_process";

export function badShellPath() {
  spawn("tea-ai", ["version"], { shell: "/bin/sh" });
}

export function badExec() {
  exec("tea-ai version");
}

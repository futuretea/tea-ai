import fs from "node:fs";
import { sanitizeInline } from "./fs-atomic.ts";

export function ok(p: string) {
  return sanitizeInline(fs.readFileSync(p, "utf8"));
}

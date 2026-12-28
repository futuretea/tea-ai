export function register(pi: { on: (ev: string, fn: () => void) => void }) {
  pi.on("session_start", () => {});
}

export function register(pi: { on: (ev: string, fn: () => void) => void }) {
  pi.on("before_agent_start", () => {});
}

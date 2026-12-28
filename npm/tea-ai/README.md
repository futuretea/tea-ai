# `@futuretea/tea-ai`

Lightweight, zero-CGO LLM API gateway binary + zero-dependency `@futuretea/tea` native extension.

## Installation

```bash
npm install -g @futuretea/tea-ai
```

Prebuilt static binaries are distributed via platform `optionalDependencies` for:

- `darwin-arm64` (`@futuretea/tea-ai-darwin-arm64`)
- `darwin-x64` (`@futuretea/tea-ai-darwin-x64`)
- `linux-x64-gnu` (`@futuretea/tea-ai-linux-x64-gnu`)
- `linux-arm64-gnu` (`@futuretea/tea-ai-linux-arm64-gnu`)
- `win32-x64-msvc` (`@futuretea/tea-ai-win32-x64-msvc`)

Override the executable path at runtime with `TEA_AI_BIN`.

## Programmatic Usage (`@futuretea/tea`)

```ts
import { registerTeaAIExtension } from "@futuretea/tea-ai";

registerTeaAIExtension(pi);
```

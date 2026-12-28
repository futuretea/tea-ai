package sample

import "github.com/futuretea/tea-ai/internal/paths"

func ok(p string) (*paths.FileLock, error) { return paths.AcquireFileLock(p, true) }

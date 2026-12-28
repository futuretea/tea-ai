package sample

import "github.com/futuretea/tea-ai/internal/paths"

func ok() error { return paths.AtomicWriteFile("a.txt", []byte("x"), 0o600) }

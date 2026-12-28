package sample

import "os"

func bad() error { return os.WriteFile("a.txt", []byte("x"), 0o644) }

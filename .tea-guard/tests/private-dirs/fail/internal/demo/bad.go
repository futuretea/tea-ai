package sample

import "os"

func bad() error { return os.MkdirAll("/tmp/demo", 0o755) }

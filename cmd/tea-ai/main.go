package main

import (
	"context"
	"os"

	"github.com/futuretea/tea-ai/internal/cli"
)

var version = "0.1.0-dev"

func main() {
	code := cli.Run(context.Background(), os.Args[1:], cli.IO{
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Getenv:  os.Getenv,
		Version: version,
	})
	os.Exit(code)
}

package sample

import "github.com/futuretea/tea-ai/internal/paths"

func ok() error {
	return paths.AppendPrivateLogLine("daemon.log", []byte("ok\n"))
}

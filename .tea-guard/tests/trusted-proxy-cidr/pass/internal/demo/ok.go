package demo

import (
	"net/netip"

	"github.com/futuretea/tea-ai/internal/config"
)

func ok(raw string) (netip.Prefix, error) { return config.ParseTrustedProxyPrefix(raw) }

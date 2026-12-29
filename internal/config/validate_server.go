package config

import (
	"fmt"
	"net"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
)

func validateServerConfig(sc ServerConfig) error {
	if listen := strings.TrimSpace(sc.Listen); listen != "" {
		host, _, err := net.SplitHostPort(listen)
		if err != nil {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("invalid server.listen %q: %v", listen, err))
		}
		if !IsLoopbackHost(host) && !sc.AllowRemote {
			return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "non-loopback server.listen requires explicit server.allow_remote: true")
		}
	}
	if sc.ManagementSecret != "" {
		ref, err := ParseKeyRef(sc.ManagementSecret)
		if err != nil {
			return err
		}
		if ref.Kind == KeyRefNone {
			return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "server.management_secret cannot be 'none' (use ${ENV_VAR} or vault:<id>)")
		}
	}
	if _, err := foundation.ParseLogLevel(sc.LogLevel); err != nil {
		return err
	}
	if err := validateUsageRetentionDays(sc.UsageRetentionDays); err != nil {
		return err
	}
	return validateTrustedProxies(sc.TrustedProxies)
}

func validateUsageRetentionDays(days *int) error {
	if days == nil || *days == 0 {
		return nil
	}
	if *days < MinUsageRetentionDays || *days > MaxUsageRetentionDays {
		return foundation.NewError(
			foundation.ExitUsage,
			foundation.CategoryConfig,
			fmt.Sprintf("server.usage_retention_days must be 0 (disabled) or between %d and %d (got %d)", MinUsageRetentionDays, MaxUsageRetentionDays, *days),
		)
	}
	return nil
}

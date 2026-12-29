package catalog

import (
	"slices"
	"strings"
	"testing"
)

func FuzzResolveModelNativeEndpoints(f *testing.F) {
	f.Add("anthropic/", "claude-sonnet-4-6", ":thinking")
	f.Add("us.anthropic.", "claude-opus-4-6-v1", ":0")
	f.Add("bedrock:", "claude-3-7-sonnet-v1", ":0")
	f.Add("google/", "gemini-2.5-pro", ":free")
	f.Add("openai/", "gpt-5.4", ":latest")
	f.Add("", "grok-4", "(high)")

	all4 := []string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1beta/models"}
	f.Fuzz(func(t *testing.T, prefix, rawModel, suffix string) {
		// 1. Arbitrary inputs never panic, never return endpoints outside providerNative, and never emit duplicates.
		got := resolveModelNativeEndpoints(prefix+rawModel+suffix, []string{prefix, suffix}, all4, true)
		seen := make(map[string]struct{}, len(got))
		for _, ep := range got {
			if !slices.Contains(all4, ep) {
				t.Fatalf("emitted endpoint outside providerNative: %q", ep)
			}
			if _, dup := seen[ep]; dup {
				t.Fatalf("duplicate endpoint %q in %v", ep, got)
			}
			seen[ep] = struct{}{}
		}

		// 2. Well-known model families with fuzzed prefixes, non-colon suffixes,
		//    parenthesized thinking suffixes, and colon tags must stay on their native protocol.
		cleanPfx := strings.NewReplacer("/", "", ":", "", ".", "").Replace(prefix)
		cleanSfx := strings.NewReplacer("/", "", ":", "", ".", "").Replace(suffix)

		for _, claudeID := range []string{
			cleanPfx + "/claude-sonnet-4-6-" + cleanSfx,
			cleanPfx + "/claude-sonnet-4-6(" + cleanSfx + "):thinking",
			"us.anthropic.claude-sonnet-4-6-" + cleanSfx + ":0",
			"bedrock:claude-3-7-sonnet-" + cleanSfx + ":0",
		} {
			eps := resolveModelNativeEndpoints(claudeID, nil, all4, true)
			if !slices.Equal(eps, []string{"/v1/messages"}) {
				t.Fatalf("Claude model %q misrouted to %v, want [/v1/messages]", claudeID, eps)
			}
		}

		for _, gemID := range []string{
			cleanPfx + "/gemini-2.5-pro-" + cleanSfx,
			cleanPfx + "/gemini-2.5-pro:" + cleanSfx,
		} {
			if eps := resolveModelNativeEndpoints(gemID, nil, all4, true); !slices.Equal(eps, []string{"/v1beta/models"}) {
				t.Fatalf("Gemini model %q misrouted to %v, want [/v1beta/models]", gemID, eps)
			}
		}

		for _, oaID := range []string{
			cleanPfx + "/gpt-5.4-" + cleanSfx,
			cleanPfx + "/grok-4-" + cleanSfx,
		} {
			eps := resolveModelNativeEndpoints(oaID, nil, all4, true)
			if slices.Contains(eps, "/v1/messages") || slices.Contains(eps, "/v1beta/models") {
				t.Fatalf("OpenAI/Grok model %q leaked incompatible endpoints: %v", oaID, eps)
			}
		}
	})
}

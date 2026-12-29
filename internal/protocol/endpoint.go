package protocol

import (
	"fmt"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
)

// EndpointOptions specifies all inputs needed to assemble a canonical upstream
// endpoint URL and outbound authentication header.
type EndpointOptions struct {
	ClientProtocol   Protocol
	UpstreamProtocol Protocol
	Endpoints        config.EndpointsConfig
	UpstreamModel    string
	Suffix           string
	RawQuery         string
	AuthHeader       string
	APIKey           string
	Stream           bool
}

// UpstreamEndpoint is the resolved upstream destination and authentication header.
type UpstreamEndpoint struct {
	URL             string
	AuthHeaderName  string
	AuthHeaderValue string
	GeminiStream    bool
}

var crossProtocolFallbackOrder = []Protocol{
	ProtoAnthropicMessages,
	ProtoOpenAIResponses,
	ProtoOpenAIChat,
	ProtoGemini,
}

// IsCrossProtocolEligible reports whether the inbound endpoint suffix permits
// star-IR cross-protocol translation when the provider lacks a native endpoint.
func IsCrossProtocolEligible(proto Protocol, suffix string) bool {
	if suffix == "/messages/count_tokens" {
		return false
	}
	if proto == ProtoGemini {
		return suffix == ":generateContent" || suffix == ":streamGenerateContent"
	}
	return true
}

// SelectUpstreamProtocol selects the provider's native endpoint matching
// clientProto when available, or falls back in canonical protocol order when
// allowCross is true.
func SelectUpstreamProtocol(clientProto Protocol, ep config.EndpointsConfig, allowCross bool) (Protocol, error) {
	if _, err := ep.BaseURL(string(clientProto)); err == nil {
		return clientProto, nil
	}
	if !allowCross {
		return "", fmt.Errorf("provider does not configure a native %s endpoint", clientProto)
	}
	for _, fallback := range crossProtocolFallbackOrder {
		if _, err := ep.BaseURL(string(fallback)); err == nil {
			return fallback, nil
		}
	}
	return "", fmt.Errorf("provider has no configured upstream protocol endpoints")
}

// ValidateUpstreamModel validates protocol-specific model identifier constraints
// (such as safe path segments for Gemini URLs).
func ValidateUpstreamModel(upProto Protocol, modelID string) error {
	if upProto == ProtoGemini {
		_, err := escapeGeminiModel(modelID)
		return err
	}
	return nil
}

// BuildUpstreamEndpoint builds the canonical upstream request URL and outbound
// auth header, reusing config's endpoint normalization and auth-header rules,
// escaping Gemini model path segments once, and stripping inbound query auth.
func BuildUpstreamEndpoint(opts EndpointOptions) (UpstreamEndpoint, error) {
	upProto := opts.UpstreamProtocol
	if upProto == "" {
		upProto = opts.ClientProtocol
	}
	upSuffix, upQuery := resolveUpstreamSuffixAndQuery(opts.ClientProtocol, upProto, opts.Suffix, opts.RawQuery, opts.Stream)
	target, err := buildUpstreamURL(upProto, opts.Endpoints, opts.UpstreamModel, upSuffix, upQuery)
	if err != nil {
		return UpstreamEndpoint{}, err
	}
	authName, authVal := config.ResolveAuthHeader(string(upProto), opts.AuthHeader, opts.APIKey)
	geminiStream := opts.ClientProtocol == ProtoGemini && (opts.Stream || strings.Contains(strings.ToLower(opts.Suffix), "stream"))
	return UpstreamEndpoint{
		URL:             target,
		AuthHeaderName:  authName,
		AuthHeaderValue: authVal,
		GeminiStream:    geminiStream,
	}, nil
}

func resolveUpstreamSuffixAndQuery(clientProto, upProto Protocol, suffix, rawQuery string, streamReq bool) (string, string) {
	if clientProto == upProto {
		return suffix, rawQuery
	}
	switch upProto {
	case ProtoOpenAIChat:
		return "/chat/completions", ""
	case ProtoOpenAIResponses:
		return "/responses", ""
	case ProtoAnthropicMessages:
		return "/messages", ""
	case ProtoGemini:
		if streamReq {
			return ":streamGenerateContent", "alt=sse"
		}
		return ":generateContent", ""
	default:
		return suffix, rawQuery
	}
}

func buildUpstreamURL(proto Protocol, ep config.EndpointsConfig, upstreamModel, suffix, rawQuery string) (string, error) {
	base, err := ep.BaseURL(string(proto))
	if err != nil {
		return "", err
	}
	var target string
	switch proto {
	case ProtoOpenAIChat, ProtoOpenAIResponses:
		target = base + suffix
	case ProtoAnthropicMessages:
		target = config.NormalizeAnthropicBaseURL(base) + suffix
	case ProtoGemini:
		escaped, err := escapeGeminiModel(upstreamModel)
		if err != nil {
			return "", err
		}
		target = base + "/models/" + escaped + suffix
	default:
		return "", fmt.Errorf("unsupported protocol %q", proto)
	}
	if cleanQuery := StripQueryAuth(rawQuery); cleanQuery != "" {
		target += "?" + cleanQuery
	}
	return target, nil
}

func escapeGeminiModel(modelID string) (string, error) {
	escaped, ok := EscapeModelPathSegments(modelID)
	if !ok {
		return "", fmt.Errorf("%w: invalid Gemini model identifier %q", ErrInvalidRequest, modelID)
	}
	return escaped, nil
}

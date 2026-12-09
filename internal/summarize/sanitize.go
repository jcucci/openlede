package summarize

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/jcucci/openlede/internal/ingest"
)

const maxSanitizedErrorRunes = 200

var (
	reURLInText       = regexp.MustCompile(`https?://[^\s"'<>()]+`)
	reAuthScheme      = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reKnownAPIKey     = regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_-]{8,}|sk-proj-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{12,}|AIza[0-9A-Za-z_-]{16,}|gsk_[A-Za-z0-9_-]{12,}|xai-[A-Za-z0-9_-]{12,}|hf_[A-Za-z0-9_-]{12,})`)
	reKeyValueSecret  = regexp.MustCompile(`(?i)\b(api[_-]?key|x-goog-api-key|x-api-key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret|secret[_-]?key|secret|password|passwd|token)\s*([:=])\s*(?:"[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	reHTTPStatusError = regexp.MustCompile(`(?i)^http\s+(\d{3}):\s*(.+)$`)
	reJSONMessage     = regexp.MustCompile(`"(?:message|detail|error)"\s*:\s*"((?:\\.|[^"\\])+)(?:"|$)`)
)

// SanitizeError turns an LLM/embedding provider error into a concise, single-line diagnostic
// safe to persist in shared storage and display in the Web UI. It strips URL credentials and
// query parameters, redacts auth headers and common API key patterns, and redacts any literal
// secret values passed via extraSecrets.
func SanitizeError(err error, extraSecrets ...string) string {
	if err == nil {
		return ""
	}
	return SanitizeErrorString(err.Error(), extraSecrets...)
}

// SanitizeErrorString sanitizes a raw error string so secrets, API keys, and noisy JSON
// payloads cannot leak into persisted diagnostics or the Web UI.
func SanitizeErrorString(raw string, extraSecrets ...string) string {
	msg := ingest.CleanWhitespace(raw)
	if msg == "" {
		return ""
	}

	// If the error wraps a provider HTTP JSON body (e.g. `http 401: {"error":{"message":"..."}}`),
	// extract the human-readable message first while preserving the HTTP status code.
	if m := reHTTPStatusError.FindStringSubmatch(msg); len(m) == 3 {
		status := m[1]
		body := strings.TrimSpace(m[2])
		if extracted := extractProviderErrorMessage(body); extracted != "" {
			msg = "HTTP " + status + ": " + extracted
		} else {
			msg = "HTTP " + status + ": " + body
		}
	}

	// Redact any explicitly provided secret values before pattern scrubbing.
	for _, secret := range extraSecrets {
		s := strings.TrimSpace(secret)
		if len(s) < 6 {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[REDACTED]")
	}

	// Strip userinfo, query strings, and fragments from any embedded HTTP(S) URLs.
	msg = reURLInText.ReplaceAllStringFunc(msg, sanitizeURLToken)

	// Redact Authorization schemes, known API key formats, and key=value / JSON secret pairs.
	msg = reAuthScheme.ReplaceAllString(msg, "$1 [REDACTED]")
	msg = reKnownAPIKey.ReplaceAllString(msg, "[REDACTED]")
	msg = reKeyValueSecret.ReplaceAllString(msg, "$1$2[REDACTED]")

	msg = ingest.CleanWhitespace(msg)
	return ingest.Truncate(msg, maxSanitizedErrorRunes)
}

func sanitizeURLToken(raw string) string {
	trimmed := strings.TrimRight(raw, ".,;:")
	suffix := raw[len(trimmed):]
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	changed := false
	if u.User != nil {
		u.User = nil
		changed = true
	}
	if u.RawQuery != "" {
		u.RawQuery = ""
		changed = true
	}
	if u.Fragment != "" {
		u.Fragment = ""
		changed = true
	}
	if !changed {
		return raw
	}
	return u.String() + suffix
}

func extractProviderErrorMessage(body string) string {
	start := strings.IndexByte(body, '{')
	if start < 0 {
		return ""
	}
	candidate := body[start:]
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if err := json.Unmarshal([]byte(candidate), &envelope); err == nil {
		if len(envelope.Error) > 0 {
			var nested struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Status  string `json:"status"`
			}
			if err := json.Unmarshal(envelope.Error, &nested); err == nil && strings.TrimSpace(nested.Message) != "" {
				return ingest.CleanWhitespace(nested.Message)
			}
			var errStr string
			if err := json.Unmarshal(envelope.Error, &errStr); err == nil && strings.TrimSpace(errStr) != "" {
				return ingest.CleanWhitespace(errStr)
			}
		}
		if strings.TrimSpace(envelope.Message) != "" {
			return ingest.CleanWhitespace(envelope.Message)
		}
		if strings.TrimSpace(envelope.Detail) != "" {
			return ingest.CleanWhitespace(envelope.Detail)
		}
		return ""
	}
	// Fallback for truncated JSON error payloads from HTTP providers.
	if m := reJSONMessage.FindStringSubmatch(candidate); len(m) == 2 {
		var unquoted string
		if err := json.Unmarshal([]byte(`"`+m[1]+`"`), &unquoted); err == nil {
			return ingest.CleanWhitespace(unquoted)
		}
		return ingest.CleanWhitespace(m[1])
	}
	return ""
}

func redactHeaderSecrets(body string, headers map[string]string) string {
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "authorization" && !strings.Contains(lk, "key") && !strings.Contains(lk, "token") && !strings.Contains(lk, "secret") {
			continue
		}
		val := strings.TrimSpace(v)
		if strings.HasPrefix(strings.ToLower(val), "bearer ") {
			val = strings.TrimSpace(val[len("bearer "):])
		} else if strings.HasPrefix(strings.ToLower(val), "basic ") {
			val = strings.TrimSpace(val[len("basic "):])
		}
		if len(val) >= 6 {
			body = strings.ReplaceAll(body, val, "[REDACTED]")
		}
	}
	return body
}

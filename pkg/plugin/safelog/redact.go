// Package safelog provides bounded, structured-field redaction for plugin logs.
// It does not write logs or make arbitrary values safe; callers should log only
// fields they intend to disclose and should never log raw payloads or errors.
package safelog

import "strings"

const (
	maxFields = 64
	maxDepth  = 8
	maxString = 1024
	redacted  = "[REDACTED]"
)

var sensitiveParts = []string{
	"password", "passwd", "secret", "token", "authorization", "credential",
	"privatekey", "apikey", "accesskey", "clientsecret", "cookie", "sessionkey",
}

// Fields returns a detached, bounded copy of fields with sensitive-key values
// redacted. Unknown values are replaced with a type marker instead of invoking
// String or MarshalJSON methods that could expose data. Callers must not mutate
// the input concurrently.
func Fields(fields map[string]any) map[string]any {
	if len(fields) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, min(len(fields), maxFields))
	count := 0
	for key, value := range fields {
		if count >= maxFields {
			out["_truncated"] = true
			break
		}
		if isSensitive(key) {
			out[key] = redacted
		} else {
			out[key] = safeValue(value, 0)
		}
		count++
	}
	return out
}

func isSensitive(key string) bool {
	normalized := strings.ToLower(key)
	normalized = strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(normalized)
	for _, part := range sensitiveParts {
		if strings.Contains(normalized, part) {
			return true
		}
	}
	return false
}

func safeValue(value any, depth int) any {
	if value == nil {
		return nil
	}
	if depth >= maxDepth {
		return "[DEPTH_LIMIT]"
	}
	switch v := value.(type) {
	case string:
		if len(v) > maxString {
			return v[:maxString] + "…"
		}
		return v
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return v
	case []string:
		limit := min(len(v), maxFields)
		out := make([]any, limit)
		for i := 0; i < limit; i++ {
			out[i] = safeValue(v[i], depth+1)
		}
		if len(v) > limit {
			return map[string]any{"items": out, "_truncated": true}
		}
		return out
	case []any:
		limit := min(len(v), maxFields)
		out := make([]any, limit)
		for i := 0; i < limit; i++ {
			out[i] = safeValue(v[i], depth+1)
		}
		if len(v) > limit {
			return map[string]any{"items": out, "_truncated": true}
		}
		return out
	case map[string]any:
		return nested(v, depth+1)
	default:
		return "[UNSUPPORTED_VALUE]"
	}
}

func nested(fields map[string]any, depth int) map[string]any {
	out := make(map[string]any, min(len(fields), maxFields))
	count := 0
	for key, value := range fields {
		if count >= maxFields {
			out["_truncated"] = true
			break
		}
		if isSensitive(key) {
			out[key] = redacted
		} else {
			out[key] = safeValue(value, depth)
		}
		count++
	}
	return out
}

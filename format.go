package dbmcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

func truncateString(s string, maxChars int) string {
	if maxChars <= 0 || utf8.RuneCountInString(s) <= maxChars {
		return s
	}
	var b strings.Builder
	b.Grow(maxChars + 16)
	n := 0
	for _, r := range s {
		if n >= maxChars {
			break
		}
		b.WriteRune(r)
		n++
	}
	b.WriteString("…(truncated)")
	return b.String()
}

func formatSQLCell(v any, maxLen int) any {
	switch x := v.(type) {
	case nil:
		return nil
	case bool, int64, int32, int, float64, float32:
		return x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []byte:
		if !utf8.Valid(x) {
			return fmt.Sprintf("<binary %d bytes>", len(x))
		}
		str := string(x)
		trimmed := strings.TrimSpace(str)
		if len(str) <= maxLen && json.Valid(x) && (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
			var parsed any
			if json.Unmarshal(x, &parsed) == nil {
				return parsed
			}
		}
		return truncateString(str, maxLen)
	case string:
		return truncateString(x, maxLen)
	default:
		return truncateString(fmt.Sprint(x), maxLen)
	}
}

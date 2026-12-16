package logging

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	// maxValueBytes caps one field value. A value that is longer (a request
	// body, a large struct) is cut and marked rather than flooding the line.
	maxValueBytes = 2048
	// maxDepth caps how deep nested maps and slices are walked.
	maxDepth = 6
	redacted = "[REDACTED]"
)

// sensitiveKeyParts mark a field whose value is a secret. Keys are compared
// in their snake_case form (the logged key keeps its spelling), so authToken,
// AuthToken and auth_token all match, and fieldsName does not match "dsn".
var sensitiveKeyParts = []string{
	"password", "passwd", "secret", "token", "authorization", "api_key", "apikey",
	"access_key", "private_key", "cookie", "credential", "signature", "dsn",
}

func sensitiveKey(k string) bool {
	k = snakeKey(k)
	for _, p := range sensitiveKeyParts {
		if strings.Contains(k, p) {
			return true
		}
	}
	return false
}

var (
	// scheme://user:password@host
	urlCredentials = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://[^:/@\s"]+):[^@\s"/]+@`)
	// user:password@tcp(host) — a MySQL DSN
	dsnCredentials = regexp.MustCompile(`([A-Za-z0-9_.\-]+):[^@\s"/]+@(tcp|unix)\(`)
	// ?token=…, &api_key=… in a URL or query string
	querySecret = regexp.MustCompile(`(?i)([?&](?:[a-z_]*token|api_?key|password|secret|signature|sig)=)[^&\s"]+`)
	// "password":"…" inside a JSON text
	jsonSecret = regexp.MustCompile(`(?i)("[a-z_]*(?:password|passwd|secret|token|api_?key|authorization|cookie)[a-z_]*"\s*:\s*)"[^"]*"`)
	// Authorization: Bearer …
	bearer = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[a-z0-9._~+/=\-]{8,}`)
)

// scrub removes credentials that ride inside free text.
func scrub(s string) string {
	if !strings.ContainsAny(s, "@=\"") && !containsFold(s, "bearer") && !containsFold(s, "basic") {
		return s
	}
	s = urlCredentials.ReplaceAllString(s, "$1:"+redacted+"@")
	s = dsnCredentials.ReplaceAllString(s, "$1:"+redacted+"@$2(")
	s = querySecret.ReplaceAllString(s, "$1"+redacted)
	s = jsonSecret.ReplaceAllString(s, `$1"`+redacted+`"`)
	s = bearer.ReplaceAllString(s, "$1 "+redacted)
	return s
}

// cut shortens s to at most n bytes on a rune boundary and says how much went.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := n
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return fmt.Sprintf("%s…[%d bytes cut]", s[:i], len(s)-i)
}

func cleanString(s string) string { return cut(scrub(s), maxValueBytes) }

func containsFold(s, sub string) bool {
	return len(s) >= len(sub) && strings.Contains(strings.ToLower(s), sub)
}

// cleanAttr cleans one top-level field: a secret key's value is redacted,
// credentials in text are scrubbed and long values are cut. The key itself is
// kept as written (see RenameReserved for clashes with the line's own keys).
// A value whose String or
// MarshalJSON panics (a nil pointer, say) is logged as that panic instead of
// taking the caller down: logging must never break the code that logs.
func cleanAttr(a slog.Attr) (out slog.Attr) {
	defer func() {
		if r := recover(); r != nil {
			out = slog.String(a.Key, fmt.Sprintf("[log value panicked: %v]", r))
		}
	}()
	if sensitiveKey(a.Key) {
		return slog.String(a.Key, redacted)
	}
	if a.Key == "stack" && a.Value.Kind() == slog.KindString {
		// A stack trace is only useful whole; give it more room.
		return slog.String(a.Key, cut(scrub(a.Value.String()), 8*maxValueBytes))
	}
	a.Value = cleanValue(a.Value.Resolve(), 0)
	return a
}

func cleanValue(v slog.Value, depth int) slog.Value {
	switch v.Kind() {
	case slog.KindString:
		return slog.StringValue(cleanString(v.String()))
	case slog.KindGroup:
		attrs := v.Group()
		out := make([]slog.Attr, 0, len(attrs))
		for _, a := range attrs {
			out = append(out, cleanAttr(a))
		}
		return slog.GroupValue(out...)
	case slog.KindAny:
		return slog.AnyValue(cleanAny(v.Any(), depth))
	}
	return v
}

// cleanAny turns an arbitrary value into JSON-safe data with secrets removed:
// errors and Stringers become text, maps and structs are walked (via their
// JSON form), and anything too large becomes a cut string.
func cleanAny(x any, depth int) any {
	switch t := x.(type) {
	case nil, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return t
	case string:
		return cleanString(t)
	case error:
		return cleanString(t.Error())
	case []byte:
		return cleanString(string(t))
	case json.RawMessage:
		return cleanString(string(t))
	case map[string]any:
		return cleanMap(t, depth)
	case fmt.Stringer:
		return cleanString(t.String())
	}
	// A named map type with string keys (a service's LogFields) is walked like
	// map[string]any, so its secret keys are redacted by name.
	if rv := reflect.ValueOf(x); rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
		m := make(map[string]any, rv.Len())
		it := rv.MapRange()
		for it.Next() {
			m[it.Key().String()] = it.Value().Interface()
		}
		return cleanMap(m, depth)
	}
	if depth >= maxDepth {
		return "[too deep]"
	}
	b, err := json.Marshal(x)
	if err != nil {
		return cleanString(fmt.Sprintf("%+v", x))
	}
	if len(b) > maxValueBytes {
		return cleanString(string(b))
	}
	var decoded any
	if err := json.Unmarshal(b, &decoded); err != nil {
		return cleanString(string(b))
	}
	return cleanDecoded(decoded, depth+1)
}

func cleanMap(m map[string]any, depth int) any {
	if depth >= maxDepth {
		return "[too deep]"
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if sensitiveKey(k) {
			out[k] = redacted
			continue
		}
		out[k] = cleanAny(v, depth+1)
	}
	return capSize(out)
}

// cleanDecoded walks data decoded from JSON. Nested keys keep their spelling
// (they are often customer data, such as task attributes); only secrets go.
func cleanDecoded(x any, depth int) any {
	switch t := x.(type) {
	case string:
		return cleanString(t)
	case map[string]any:
		if depth >= maxDepth {
			return "[too deep]"
		}
		for k, v := range t {
			if sensitiveKey(k) {
				t[k] = redacted
			} else {
				t[k] = cleanDecoded(v, depth+1)
			}
		}
		return t
	case []any:
		if depth >= maxDepth {
			return "[too deep]"
		}
		for i, v := range t {
			t[i] = cleanDecoded(v, depth+1)
		}
		return t
	}
	return x
}

// capSize replaces a map whose JSON form is too large with a cut string.
func capSize(m map[string]any) any {
	b, err := json.Marshal(m)
	if err != nil || len(b) <= maxValueBytes {
		return m
	}
	return cut(string(b), maxValueBytes)
}

// reservedKeys are the line's own keys (see New and Emit); a caller's field
// with one of these names is renamed rather than written twice.
var reservedKeys = map[string]string{
	"time":        "time_field",
	"level":       "level_field",
	"msg":         "detail",
	"file":        "file_field",
	"func":        "func_field",
	"host":        "host_field",
	"tag":         "tag_field",
	"version":     "version_field",
	"service":     "service_field",
	"environment": "environment_field",
	"trace_id":    "trace_id_field",
	"span_id":     "span_id_field",
}

// RenameReserved renames a caller's field that would clash with one of the
// line's own keys: msg becomes detail, the others get a _field suffix.
func RenameReserved(k string) string {
	if r, ok := reservedKeys[k]; ok {
		return r
	}
	return k
}

var snakeCache sync.Map

// snakeKey converts a field name to snake_case: AccountSid → account_sid,
// taskSID → task_sid, RabbitMQUrl → rabbit_mq_url, "queue name" → queue_name.
func snakeKey(k string) string {
	if v, ok := snakeCache.Load(k); ok {
		return v.(string)
	}
	rs := []rune(strings.TrimSpace(k))
	var b strings.Builder
	b.Grow(len(k) + 4)
	underscore := func() {
		if s := b.String(); len(s) > 0 && s[len(s)-1] != '_' {
			b.WriteByte('_')
		}
	}
	for i, r := range rs {
		switch {
		case unicode.IsUpper(r):
			if i > 0 {
				prev := rs[i-1]
				nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
					underscore()
				}
			}
			b.WriteRune(unicode.ToLower(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			underscore()
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		out = "field"
	}
	snakeCache.Store(k, out)
	return out
}

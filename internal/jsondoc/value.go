// Package jsondoc decodes, reads, compares and canonically encodes JSON documents
// held as plain Go values.
package jsondoc

import "fmt"

// Entry is v[key] over a decoded object; the second result reports presence
// (null counts).
func Entry(v any, key string) (any, bool) {
	if object, ok := v.(map[string]any); ok {
		value, present := object[key]
		return value, present
	}
	return nil, false
}

// Get returns nil when the key is absent.
func Get(v any, key string) any {
	value, _ := Entry(v, key)
	return value
}

// GetOr uses the fallback only when the key is absent.
func GetOr(v any, key string, fallback any) any {
	if value, ok := Entry(v, key); ok {
		return value
	}
	return fallback
}

// List is v as an array; anything else (absent included) is empty.
func List(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return nil
}

// Object coerces a decoded value to an object: anything but an object
// (absent and null included) is empty. The live host always answers objects
// where this is used.
func Object(v any) map[string]any {
	if object, ok := v.(map[string]any); ok {
		return object
	}
	return map[string]any{}
}

// Text renders a decoded JSON value as text: a string verbatim, every other
// value as its canonical JSON. Error texts embed host-controlled values
// (a stop reason, a turn-end reason), and canonical JSON is this
// implementation's value rendering.
func Text(v any) string {
	switch typed := v.(type) {
	case nil:
		return "null"
	case string:
		return typed
	default:
		encoded, err := CanonicalJSON(typed)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(encoded)
	}
}

// Strings collects the strings of an array, or of each entry's key when one is
// named; other values are left out.
func Strings(values any, key string) []string {
	if texts, ok := values.([]string); ok && key == "" {
		return texts
	}
	if values == nil {
		return nil
	}
	out := []string{}
	for _, value := range List(values) {
		if key != "" {
			value = Get(value, key)
		}
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

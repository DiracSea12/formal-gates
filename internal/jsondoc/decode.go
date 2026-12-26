package jsondoc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// duplicateKeyError reports a repeated object key in a native document.
type duplicateKeyError struct{ key string }

func (e *duplicateKeyError) Error() string { return "duplicate JSON field: " + e.key }

// Decode decodes one JSON document: number literals keep their text
// (json.Number) so the canonical encoder re-renders them exactly, and
// anything after the document is an error.
func Decode(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := expectDocumentEnd(decoder); err != nil {
		return nil, err
	}
	return value, nil
}

// DecodeUnique is Decode, except that a repeated object key is refused instead
// of collapsed.
func DecodeUnique(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeUniqueValue(decoder)
	if err != nil {
		return nil, err
	}
	if err := expectDocumentEnd(decoder); err != nil {
		return nil, err
	}
	return value, nil
}

func expectDocumentEnd(decoder *json.Decoder) error {
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("extra data after the JSON document")
	}
	return nil
}

// decodeUniqueValue walks one decoder token stream building plain values and
// refusing repeated object keys.
func decodeUniqueValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return token, nil // string, json.Number, bool or nil
	}
	switch delim {
	case '{':
		object := map[string]any{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("invalid object key %v", keyToken)
			}
			if _, exists := object[key]; exists {
				return nil, &duplicateKeyError{key: key}
			}
			value, err := decodeUniqueValue(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if _, err := decoder.Token(); err != nil { // consume '}'
			return nil, err
		}
		return object, nil
	case '[':
		array := []any{}
		for decoder.More() {
			item, err := decodeUniqueValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		if _, err := decoder.Token(); err != nil { // consume ']'
			return nil, err
		}
		return array, nil
	}
	return nil, fmt.Errorf("unexpected delimiter %v", delim)
}

func StrictDecode(b []byte, dst any) error {
	scan := json.NewDecoder(bytes.NewReader(b))
	// The scanning pass only inspects object keys and delimiters, but it still
	// has to consume every token. Without UseNumber a numeric token is decoded
	// into a float64, so an integer literal outside float64's range fails here
	// before the target type is ever considered - which would reject values the
	// canonical encoder handles by design (arbitrary-precision integers).
	scan.UseNumber()
	var visit func() error
	visit = func() error {
		t, e := scan.Token()
		if e != nil {
			return e
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for scan.More() {
				k, e := scan.Token()
				if e != nil {
					return e
				}
				name, ok := k.(string)
				if !ok || seen[name] {
					return fmt.Errorf("duplicate/invalid JSON key %v", k)
				}
				seen[name] = true
				if e = visit(); e != nil {
					return e
				}
			}
		case '[':
			for scan.More() {
				if e = visit(); e != nil {
					return e
				}
			}
		}
		_, e = scan.Token()
		return e
	}
	if e := visit(); e != nil {
		return e
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	d.DisallowUnknownFields()
	if e := d.Decode(dst); e != nil {
		return e
	}
	var extra any
	if e := d.Decode(&extra); e != io.EOF {
		return fmt.Errorf("exactly one JSON document is required")
	}
	return nil
}

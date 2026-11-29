// Package openai edits OpenAI API bodies on their way through the hub
// (spec 12 §3.4): it sets the "model" of a request and restores the "model"
// of a response, normal (JSON) or streamed (server-sent events), changing
// only that field so everything else reaches the other side byte for byte.
package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// MaxRequestBody is the largest request body the hub reads to rewrite it
// (spec 12 §3.4). Larger bodies are refused with an OpenAI-format 413.
const MaxRequestBody = 8 << 20

// ErrNotObject is returned by SetModel for a body that is not one JSON object.
var ErrNotObject = errors.New("the request body must be a JSON object")

// SetModel returns body with its top-level "model" set to model. It
// replaces only that value (the last one, if the key is repeated, as JSON
// decoders keep the last) or adds the key before the closing brace; every
// other byte stays as it was.
func SetModel(body []byte, model string) ([]byte, error) {
	fields, closing, ok := topLevelFields(body)
	if !ok {
		return nil, ErrNotObject
	}
	val, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	if f, ok := fields["model"]; ok {
		return splice(body, f.start, f.end, val), nil
	}
	ins := make([]byte, 0, len(val)+10)
	if len(fields) > 0 {
		ins = append(ins, ',')
	}
	ins = append(ins, `"model":`...)
	ins = append(ins, val...)
	return splice(body, closing, closing, ins), nil
}

// replaceModel returns body with a top-level "model" string equal to from
// changed to to, or ok false when body is not a JSON object or has no such
// model. Only that value changes.
func replaceModel(body []byte, from, to string) ([]byte, bool) {
	fields, _, ok := topLevelFields(body)
	if !ok {
		return nil, false
	}
	f, ok := fields["model"]
	if !ok {
		return nil, false
	}
	var cur string
	if json.Unmarshal(f.raw, &cur) != nil || cur != from {
		return nil, false
	}
	val, err := json.Marshal(to)
	if err != nil {
		return nil, false
	}
	return splice(body, f.start, f.end, val), true
}

// splice returns b with b[start:end] replaced by val, in a new slice.
func splice(b []byte, start, end int, val []byte) []byte {
	out := make([]byte, 0, len(b)-(end-start)+len(val))
	out = append(out, b[:start]...)
	out = append(out, val...)
	return append(out, b[end:]...)
}

// field is a top-level value in a JSON object: its raw bytes and where they are.
type field struct {
	raw        []byte
	start, end int
}

// topLevelFields scans a JSON object and returns its top-level values by key
// (the last one for a repeated key) and the offset of its closing brace. ok
// is false unless body is exactly one JSON object, with optional whitespace.
func topLevelFields(body []byte) (map[string]field, int, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, 0, false
	}
	fields := map[string]field{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, 0, false
		}
		key, ok := tok.(string)
		if !ok {
			return nil, 0, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, 0, false
		}
		end := int(dec.InputOffset())
		fields[key] = field{raw: raw, start: end - len(raw), end: end}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, 0, false
	}
	closing := int(dec.InputOffset()) - 1
	if _, err := dec.Token(); !errors.Is(err, io.EOF) { // only whitespace may follow
		return nil, 0, false
	}
	return fields, closing, true
}

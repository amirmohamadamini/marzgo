// Package discovery builds the metadata the panel stores for subscriptions.
package discovery

import (
	"bytes"
	"encoding/json"
	"errors"
)

// DecodeSource accepts line comments (# and //), block comments, and
// trailing commas. Keep json.Number so runtime edits preserve large integers.
func DecodeSource(source []byte) (map[string]any, error) {
	if !json.Valid(source) {
		source = uncomment(source)
		if !json.Valid(source) {
			return nil, errors.New("invalid Xray JSON source")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(source))
	decoder.UseNumber()
	var config map[string]any
	if err := decoder.Decode(&config); err != nil || config == nil {
		return nil, errors.New("expected an Xray JSON object")
	}
	return config, nil
}

func uncomment(source []byte) []byte {
	out := bytes.Clone(source)
	inString := false
	lastToken := -1
	for i := 0; i < len(out); i++ {
		b := out[i]
		if inString {
			switch b {
			case '\\':
				i++
			case '"':
				inString = false
				lastToken = i
			}
			continue
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '#', '/':
			if b == '/' && i+1 < len(out) && out[i+1] == '*' {
				end := bytes.Index(out[i+2:], []byte("*/"))
				if end < 0 {
					return nil
				}
				end += i + len("/**/")
				for j := i; j < end; j++ {
					out[j] = ' '
				}
				i = end - 1
				continue
			}
			if b == '#' || i+1 < len(out) && out[i+1] == '/' {
				for i < len(out) && out[i] != '\n' {
					out[i] = ' '
					i++
				}
				continue
			}
		case '"':
			inString = true
		case '}', ']':
			if lastToken >= 0 && out[lastToken] == ',' {
				out[lastToken] = ' '
			}
		}
		lastToken = i
	}
	return out
}

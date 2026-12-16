// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package llmproxy

import (
	"bytes"
	"encoding/json"
	"errors"
)

// walkFields visits each top-level field, including duplicate keys. Validate
// with encoding/json first. Locate delimiters only in valid JSON, outside
// strings and nested containers. A value aliases the input so a messages array
// full of base64 images never has to pass through a Decoder-sized second buffer.
func walkFields(body []byte, visit func(string, []byte) error) error {
	body = bytes.Trim(body, " \t\r\n")
	if !json.Valid(body) || body[0] != '{' {
		return errors.New("request is not a JSON object")
	}
	rest := bytes.TrimSpace(body[1 : len(body)-1])
	for len(rest) > 0 {
		end := fieldEnd(rest, ':')
		var key string
		if end == len(rest) || json.Unmarshal(rest[:end], &key) != nil {
			return errors.New("invalid request field")
		}
		rest = rest[end+1:]
		end = fieldEnd(rest, ',')
		if err := visit(key, bytes.TrimSpace(rest[:end])); err != nil {
			return err
		}
		rest = rest[end:]
		if len(rest) > 0 {
			rest = rest[1:]
		}
	}
	return nil
}

// fieldEnd returns the first separator at depth zero or the length of b.
func fieldEnd(b []byte, sep byte) int {
	depth := 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '"':
			for i++; i < len(b); i++ {
				if b[i] == '"' {
					break
				}
				if b[i] == '\\' {
					i++
				}
			}
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case sep:
			if depth == 0 {
				return i
			}
		}
	}
	return len(b)
}

// For compaction detection only the first message matters. UnmarshalJSON
// receives a validated array and only retains the boolean result.
type compactionFlag bool

func (c *compactionFlag) UnmarshalJSON(b []byte) error {
	*c = false
	if len(b) > 2 && b[0] == '[' {
		items := b[1 : len(b)-1]
		*c = compactionFlag(isCompactionRequest(items[:fieldEnd(items, ',')]))
	}
	return nil
}

// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package entities

import (
	"encoding"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

var _ json.Marshaler = (*SHA256)(nil)
var _ json.Unmarshaler = (*SHA256)(nil)

var _ encoding.TextMarshaler = (*SHA256)(nil)
var _ encoding.TextUnmarshaler = (*SHA256)(nil)

const (
	// SHA256Size is the number of bytes in a SHA256.
	SHA256Size = 32
	// SHA256HexSize is the length of a SHA256 in hexadecimal notation.
	SHA256HexSize = 64
)

// SHA256 is a SHA-256 content hash.
type SHA256 [SHA256Size]byte

// ZeroSHA256 is the zero value of SHA256.
var ZeroSHA256 SHA256

// String returns h in hexadecimal notation.
func (h SHA256) String() string {
	return hex.EncodeToString(h[:])
}

// IsZero reports whether h is the zero hash.
func (h SHA256) IsZero() bool {
	return h == ZeroSHA256
}

// NewSHA256 parses a hexadecimal SHA-256 hash. Invalid input yields a zero or
// partial hash; use IsSHA256 to validate first.
func NewSHA256(s string) SHA256 {
	var h SHA256
	b, _ := hex.DecodeString(s)
	copy(h[:], b)
	return h
}

// IsSHA256 reports whether s is a valid hexadecimal SHA-256 hash.
func IsSHA256(s string) bool {
	if len(s) != SHA256HexSize {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// MarshalJSON implements the json.Marshaler interface for SHA256.
func (h SHA256) MarshalJSON() ([]byte, error) {
	if h.IsZero() {
		return json.Marshal("")
	}
	return json.Marshal(h.String())
}

// UnmarshalJSON implements the json.Unmarshaler interface for SHA256.
func (h *SHA256) UnmarshalJSON(data []byte) error {
	var hex string
	if err := json.Unmarshal(data, &hex); err != nil {
		return err
	}
	if hex == "" {
		*h = ZeroSHA256
		return nil
	}
	if !IsSHA256(hex) {
		return fmt.Errorf("invalid SHA256 %q", hex)
	}
	*h = NewSHA256(hex)
	return nil
}

// MarshalText implements encoding.TextMarshaler
func (h SHA256) MarshalText() ([]byte, error) {
	if h.IsZero() {
		return []byte(""), nil
	}
	return []byte(h.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler
func (h *SHA256) UnmarshalText(text []byte) error {
	hexStr := string(text)
	if hexStr == "" {
		*h = ZeroSHA256
		return nil
	}
	if !IsSHA256(hexStr) {
		return fmt.Errorf("invalid SHA256 %q", hexStr)
	}
	*h = NewSHA256(hexStr)
	return nil
}

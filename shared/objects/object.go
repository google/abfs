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

package objects

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"

	"github.com/google/abfs/shared/entities"
)

type (
	Hash       = entities.Hash
	ObjectType = entities.ObjectType
)

type JSONBaseObject struct {
	Hash Hash `json:"-"`
	// Deprecated: Do not retain serialized bytes on the struct; use ObjectJSONEncodeBytes or ObjectJSONHash instead.
	Encoded []byte `json:"-"`
}

func (o *JSONBaseObject) Base() *JSONBaseObject {
	return o
}

func (o *JSONBaseObject) GetHash() Hash {
	return o.Hash
}

// Deprecated: Use EncodeBytes instead of reading retained Encoded bytes from the struct.
func (o *JSONBaseObject) GetEncoded() []byte {
	return o.Encoded
}

type Object interface {
	GetHash() Hash
	// Deprecated: Use EncodeBytes instead of reading retained Encoded bytes from the struct.
	GetEncoded() []byte
	Encode() error
	Decode(Hash, []byte) error
	Links() []Hash
}

type JSONObject interface {
	Base() *JSONBaseObject
}

// ErrObjectHashMismatch is returned when re-encoding an object produces a different hash than previously computed.
var ErrObjectHashMismatch = fmt.Errorf("object hash mismatch on encode")

// ObjectJSONHash computes and sets o.Base().Hash without retaining the serialized payload on o.Base().Encoded.
func ObjectJSONHash(o JSONObject, magic ObjectType) error {
	jsonBytes, err := json.Marshal(o)
	if err != nil {
		return err
	}

	h := sha1.New()
	if err := entities.WriteObject(string(magic), jsonBytes, h); err != nil {
		return err
	}

	var sum Hash
	copy(sum[:], h.Sum(nil))
	o.Base().Hash = sum
	o.Base().Encoded = nil
	return nil
}

// ObjectJSONEncodeBytes serializes o, updates/verifies o.Base().Hash, and returns the encoded bytes without retaining them on o.Base().Encoded.
func ObjectJSONEncodeBytes(o JSONObject, magic ObjectType) ([]byte, error) {
	jsonBytes, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}

	buf := bytes.NewBuffer(make([]byte, 0, len(magic)+24+len(jsonBytes)))
	if err := entities.WriteObject(string(magic), jsonBytes, buf); err != nil {
		return nil, err
	}

	encoded := buf.Bytes()
	hash := Hash(sha1.Sum(encoded))
	if !o.Base().Hash.IsZero() && o.Base().Hash != hash {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrObjectHashMismatch, o.Base().Hash, hash)
	}
	o.Base().Hash = hash
	o.Base().Encoded = nil
	return encoded, nil
}

// Deprecated: Use ObjectJSONEncodeBytes or ObjectJSONHash instead so serialized bytes are not retained on o.Base().Encoded.
func ObjectJSONEncode(o JSONObject, magic ObjectType) error {
	o.Base().Hash = Hash{}
	encoded, err := ObjectJSONEncodeBytes(o, magic)
	if err != nil {
		return err
	}
	o.Base().Encoded = encoded
	return nil
}

func ObjectJSONDecode(o JSONObject, magic ObjectType, hash Hash, content []byte) error {
	t, buf, err := entities.DecodeObject(content)
	if err != nil {
		return err
	}
	if t != string(magic) {
		return fmt.Errorf("expected a %s object but got %s: %w", magic, t, entities.ErrObjectParse)
	}
	if err := json.Unmarshal(buf, o); err != nil {
		return err
	}
	o.Base().Encoded = nil
	o.Base().Hash = hash
	return nil
}

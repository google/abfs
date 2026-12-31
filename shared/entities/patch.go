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
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	PatchStatOperation FileMode = 01000000
	SrcDir                      = "/src"
)

type PatchEntryState int

const (
	// Default state before the state evaluation
	PatchEntryStateUnassigned PatchEntryState = 0
	// The patch is associated with a directory but the directory is modified during the build step
	PatchEntryStateDirModified PatchEntryState = 1
	// The patch is associated with a directory
	PatchEntryStateDir PatchEntryState = 2
	// PatchEntryInfoTempPath indicates the patch is underneath the TMPDIR env path.
	PatchEntryInfoTempPath PatchEntryState = 23
	// Read states:
	//   Declared input in ninja and is read by the build process
	PatchEntryStateIn PatchEntryState = 3
	//   Found in the dep-file (.d file) and is read by the build process
	PatchEntryStateDep PatchEntryState = 4
	//   Declared as RSP file and is read by the build process
	PatchEntryStateRSP PatchEntryState = 5
	//   Declared input in ninja, but the build process has not read it
	PatchEntryStateExtraIn PatchEntryState = 6
	//   Not declared in the ninja, but the build process has read it (hidden dependency)
	PatchEntryStateExtraRead PatchEntryState = 7
	//   Declared as RSP file, but the build process has not read it
	PatchEntryStateNotReadRSP PatchEntryState = 8
	//   Found in the dep-file (.d file), but the build process has not read it
	PatchEntryStateNotReadDep PatchEntryState = 9
	//   Declared as Order-only input and the build process has read it
	PatchEntryStateOrderOnly PatchEntryState = 20
	//   Declared as Order-only input and but the build process has not read it
	PatchEntryStateNotReadOrderOnly PatchEntryState = 21
	//   Found read file that was not committed, file was auto snapshot
	PatchEntryInfoAutoSnapshot PatchEntryState = 22
	// Write states:
	//   Declared as a target in ninja and is written by the build process
	PatchEntryStateOut PatchEntryState = 10
	//   Declared as a depfile in ninja and is written by the build process
	PatchEntryStateDepFile PatchEntryState = 11
	//   Not declared in the ninja, but is written by the build process
	PatchEntryStateExtraWrite PatchEntryState = 12
	//   Declared as a depfile in ninja, but build process has not written it
	PatchEntryStateMissingDepFile PatchEntryState = 13
	//   Declared as a target in ninja, but build process has not written it
	PatchEntryStateMissingOut PatchEntryState = 14
)

// Const patch entry names
var PatchEntryMapName = map[PatchEntryState]string{
	PatchEntryStateUnassigned:       "unassigned",
	PatchEntryStateDirModified:      "dir-modified",
	PatchEntryStateDir:              "dir",
	PatchEntryStateIn:               "input",
	PatchEntryStateDep:              "dep",
	PatchEntryStateRSP:              "rsp",
	PatchEntryStateExtraIn:          "extra-input",
	PatchEntryStateExtraRead:        "hidden",
	PatchEntryStateNotReadRSP:       "not-read-rsp",
	PatchEntryStateNotReadDep:       "not-read-dep",
	PatchEntryStateOrderOnly:        "order-only",
	PatchEntryStateNotReadOrderOnly: "not-read-order-only",
	PatchEntryInfoAutoSnapshot:      "auto-snapshot",
	PatchEntryInfoTempPath:          "temp-path",
	PatchEntryStateOut:              "target",
	PatchEntryStateDepFile:          "depfile",
	PatchEntryStateExtraWrite:       "extra-write",
	PatchEntryStateMissingDepFile:   "missing-depfile",
	PatchEntryStateMissingOut:       "missing-target",
}

func (s PatchEntryState) String() string {
	if n, ok := PatchEntryMapName[s]; ok {
		return n
	}
	return fmt.Sprintf("unknown state: %d", s)
}

func (s PatchEntryState) IsOrderOnly() bool {
	return s == PatchEntryStateOrderOnly || s == PatchEntryStateNotReadOrderOnly
}

// IsStateSetByTap identifies the "low-level" states that tap sets and shouldn't be overwritten
func (s PatchEntryState) IsStateSetByTap() bool {
	return s == PatchEntryInfoAutoSnapshot || s == PatchEntryInfoTempPath
}

func PatchEntryStateByName(s string) (PatchEntryState, error) {
	for v, k := range PatchEntryMapName {
		if k == s {
			return v, nil
		}
	}
	return PatchEntryStateUnassigned, fmt.Errorf("unknown state %s", s)
}

type PatchEntry struct {
	Path  string
	Mode  FileMode
	Hash  Hash
	Size  int64
	State PatchEntryState
}

func (p *PatchEntry) SetState(s PatchEntryState) {

	if p.State.IsStateSetByTap() {
		return
	}
	p.State = s
}

type Patch []*PatchEntry
type DeletePatch []string

func parentDir(p string) string {
	dir, _ := path.Split(p)
	return dir
}

func PathDiff(a, b string) string {
	a = strings.TrimPrefix(a, "/")
	b = strings.TrimPrefix(b, "/")
	if a == "" {
		return b
	}
	if b == "" {
		return "/"
	}

	p := parentDir(a)
	if strings.HasPrefix(b, p) {
		return b[len(p):]
	}
	r, err := filepath.Rel(p, b)
	if err != nil || len(r) > len(b) {
		return "/" + b
	}
	return r
}

func PathApply(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	if b[0] == '/' {
		return b[1:]
	}
	p := strings.TrimSuffix(parentDir(a), "/")
	for strings.HasPrefix(b, "../") {
		b = b[3:]
		p = strings.TrimSuffix(parentDir(p), "/")
	}
	b = strings.TrimPrefix(b, "/")
	if p == "" {
		return b
	}
	return p + "/" + b
}

func (p Patch) MarshalJSON() ([]byte, error) {
	p.sort()
	if len(p) == 0 {
		return []byte("[]"), nil
	}

	sizeEst := 2
	for _, pi := range p {
		sizeEst += len(pi.Path) + 68
	}
	buf := make([]byte, 0, sizeEst)
	buf = append(buf, '[')

	prev := ""
	for i, pi := range p {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '[')

		// Field 0: path diff
		diff := PathDiff(prev, pi.Path)
		var err error
		buf, err = jsontext.AppendQuote(buf, diff)
		if err != nil {
			return nil, err
		}
		buf = append(buf, ',')

		// Field 1: mode
		buf = append(buf, '"')
		buf = append(buf, pi.Mode.ToLetter()...)
		buf = append(buf, '"', ',')

		// Field 2: hash
		buf = append(buf, '"')
		n := len(buf)
		buf = slices.Grow(buf, HashHexSize)
		buf = buf[:n+HashHexSize]
		hex.Encode(buf[n:], pi.Hash[:])
		buf = append(buf, '"', ',')

		// Field 3: size
		buf = append(buf, '"')
		buf = strconv.AppendInt(buf, pi.Size, 10)
		buf = append(buf, '"', ',')

		// Field 4: state
		buf = append(buf, '"')
		buf = strconv.AppendInt(buf, int64(pi.State), 10)
		buf = append(buf, '"')

		buf = append(buf, ']')
		prev = pi.Path
	}

	buf = append(buf, ']')
	return buf, nil
}

const patchFields = 5

type patchDecoder struct {
	dec *jsontext.Decoder
	r   bytes.Reader
}

var patchDecoderPool = sync.Pool{
	New: func() any {
		pd := &patchDecoder{}
		pd.dec = jsontext.NewDecoder(&pd.r)
		return pd
	},
}

func unquoteJSONValue(v jsontext.Value, scratch []byte) ([]byte, []byte, error) {
	if bytes.IndexByte(v, '\\') < 0 {
		if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
			return nil, scratch, fmt.Errorf("expected string, got %s", string(v))
		}
		return v[1 : len(v)-1], scratch, nil
	}
	unquoted, err := jsontext.AppendUnquote(scratch[:0], v)
	if err != nil {
		return nil, scratch, err
	}
	if cap(unquoted) > cap(scratch) {
		scratch = unquoted
	}
	return unquoted, scratch, nil
}

func pathApplyBytes(a string, b []byte) string {
	if len(a) == 0 {
		return string(b)
	}
	if len(b) == 0 {
		return a
	}
	if b[0] == '/' {
		return string(b[1:])
	}
	p := strings.TrimSuffix(parentDir(a), "/")
	for len(b) >= 3 && b[0] == '.' && b[1] == '.' && b[2] == '/' {
		b = b[3:]
		p = strings.TrimSuffix(parentDir(p), "/")
	}
	if len(b) > 0 && b[0] == '/' {
		b = b[1:]
	}
	if p == "" {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(p) + 1 + len(b))
	sb.WriteString(p)
	sb.WriteByte('/')
	sb.Write(b)
	return sb.String()
}

func parseFileModeBytes(b []byte) (FileMode, error) {
	if len(b) == 1 {
		switch b[0] {
		case 'd':
			return FileModeDir, nil
		case 'D':
			return FileModeDir | PatchStatOperation, nil
		case 'f':
			return FileModeRegular, nil
		case 'F':
			return FileModeRegular | PatchStatOperation, nil
		case 'x':
			return FileModeExecutable, nil
		case 'X':
			return FileModeExecutable | PatchStatOperation, nil
		case 's':
			return FileModeSymlink, nil
		case 'S':
			return FileModeSymlink | PatchStatOperation, nil
		case 'c':
			return FileModeSubmodule, nil
		case 'C':
			return FileModeSubmodule | PatchStatOperation, nil
		case 'v':
			return FileModeDevNode, nil
		case 'V':
			return FileModeDevNode | PatchStatOperation, nil
		}
	}
	return FileModeFromLetter(string(b))
}

func (p *Patch) UnmarshalJSON(data []byte) error {
	pd := patchDecoderPool.Get().(*patchDecoder)
	pd.r.Reset(data)
	pd.dec.Reset(&pd.r)
	defer func() {
		pd.r.Reset(nil)
		pd.dec.Reset(&pd.r)
		patchDecoderPool.Put(pd)
	}()

	dec := pd.dec
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() == 'n' {
		*p = nil
		return nil
	}
	if tok.Kind() != '[' {
		return fmt.Errorf("expected '[', got %v", tok.Kind())
	}

	if dec.PeekKind() == ']' {
		_, _ = dec.ReadToken()
		if _, err := dec.ReadToken(); err != io.EOF {
			if err == nil {
				return fmt.Errorf("unexpected trailing data after JSON array")
			}
			return err
		}
		*p = make(Patch, 0)
		return nil
	}

	capEst := len(data) / 64
	if capEst < 8 {
		capEst = 8
	}
	entries := make([]PatchEntry, 0, capEst)
	scratch := make([]byte, 0, 256)
	prev := ""

	for {
		if dec.PeekKind() == ']' {
			_, _ = dec.ReadToken()
			break
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if tok.Kind() != '[' {
			return fmt.Errorf("expected '[', got %v", tok.Kind())
		}

		// Field 0: path
		if dec.PeekKind() == ']' {
			return fmt.Errorf("expected %d fields in entry", patchFields)
		}
		v0, err := dec.ReadValue()
		if err != nil {
			return err
		}
		var unquoted []byte
		unquoted, scratch, err = unquoteJSONValue(v0, scratch)
		if err != nil {
			return err
		}
		prev = pathApplyBytes(prev, unquoted)

		// Field 1: mode
		if dec.PeekKind() == ']' {
			return fmt.Errorf("expected %d fields in entry", patchFields)
		}
		v1, err := dec.ReadValue()
		if err != nil {
			return err
		}
		unquoted, scratch, err = unquoteJSONValue(v1, scratch)
		if err != nil {
			return err
		}
		mode, err := parseFileModeBytes(unquoted)
		if err != nil {
			return fmt.Errorf("cannot parse mode %q: %w", string(unquoted), err)
		}

		// Field 2: hash
		if dec.PeekKind() == ']' {
			return fmt.Errorf("expected %d fields in entry", patchFields)
		}
		v2, err := dec.ReadValue()
		if err != nil {
			return err
		}
		unquoted, scratch, err = unquoteJSONValue(v2, scratch)
		if err != nil {
			return err
		}
		if len(unquoted) != HashHexSize {
			return fmt.Errorf("cannot parse hash %q: invalid hash format", string(unquoted))
		}
		var h Hash
		if _, err := hex.Decode(h[:], unquoted); err != nil {
			return fmt.Errorf("cannot parse hash %q: invalid hash format", string(unquoted))
		}

		// Field 3: size
		if dec.PeekKind() == ']' {
			return fmt.Errorf("expected %d fields in entry", patchFields)
		}
		v3, err := dec.ReadValue()
		if err != nil {
			return err
		}
		unquoted, scratch, err = unquoteJSONValue(v3, scratch)
		if err != nil {
			return err
		}
		size, err := strconv.ParseInt(string(unquoted), 10, 64)
		if err != nil {
			return fmt.Errorf("cannot parse size %q: %w", string(unquoted), err)
		}

		// Field 4: state
		if dec.PeekKind() == ']' {
			return fmt.Errorf("expected %d fields in entry", patchFields)
		}
		v4, err := dec.ReadValue()
		if err != nil {
			return err
		}
		unquoted, scratch, err = unquoteJSONValue(v4, scratch)
		if err != nil {
			return err
		}
		state, err := strconv.Atoi(string(unquoted))
		if err != nil {
			return fmt.Errorf("cannot parse state %q: %w", string(unquoted), err)
		}

		// End of entry: expect ']'
		endTok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if endTok.Kind() != ']' {
			return fmt.Errorf("expected %d fields in entry", patchFields)
		}

		entries = append(entries, PatchEntry{
			Path:  prev,
			Mode:  mode,
			Hash:  h,
			Size:  size,
			State: PatchEntryState(state),
		})
	}

	if _, err := dec.ReadToken(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected trailing data after JSON array")
		}
		return err
	}

	pp := make(Patch, len(entries))
	for i := range entries {
		pp[i] = &entries[i]
	}
	*p = pp
	return nil
}

// Transform paths to remove the input 'chroot'.
func ChrootTransform(path, chroot string) string {
	chroot = strings.Trim(chroot, "/")
	path = strings.TrimPrefix(path, "/")

	// Match path as chroot.
	if path == chroot || path == chroot+"/" {
		return ""
	}

	// Match paths starting with chroot/.
	chroot += "/"
	if path, found := strings.CutPrefix(path, chroot); found {
		return strings.TrimPrefix(path, "/")
	}

	// Match paths relative to the chroot.
	relPath, err := filepath.Rel(chroot, path)
	if err != nil {
		return path
	}

	return strings.TrimPrefix(relPath, "/")
}

func (p Patch) ChrootTransform(chroot string) {
	for _, pe := range p {
		pe.Path = ChrootTransform(pe.Path, chroot)
	}
}

func (p Patch) HashForPath(path string) (h Hash) {
	for _, i := range p {
		if i.Path == path {
			return i.Hash
		}
	}
	return h
}

func (p Patch) HashStatForPath(path string) (h HashStat) {
	for _, i := range p {
		if i.Path == path {
			return HashStat{
				Hash: i.Hash,
				Mode: i.Mode,
				Size: i.Size,
			}
		}
	}
	return h
}

// comparePath compares two paths as if each had a trailing slash ("/") appended,
// without allocating memory.
func comparePath(a, b string) int {
	// Effectively achieves the same as cmp.Compare(a+"/", b+"/") but without
	// allocating memory.
	n := min(len(a), len(b))
	if c := cmp.Compare(a[:n], b[:n]); c != 0 {
		return c
	}
	switch {
	case len(a) < len(b):
		if b[n] < '/' {
			return 1
		}
		return -1
	case len(a) > len(b):
		if a[n] < '/' {
			return -1
		}
		return 1
	default:
		return 0
	}
}

// sort is private because it's called during `MarshalJSON` so callers don't need to sort.
func (p Patch) sort() {
	slices.SortFunc(p, func(a, b *PatchEntry) int {
		return comparePath(a.Path, b.Path)
	})
}

func (p DeletePatch) MarshalJSON() ([]byte, error) {
	p.sort()

	result := make([]string, len(p))
	prev := ""
	for i, pi := range p {
		result[i] = PathDiff(prev, pi)
		prev = pi
	}
	return json.Marshal(result)
}

func (p *DeletePatch) UnmarshalJSON(data []byte) error {
	var result []string

	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	prev := ""
	for i, s := range result {
		prev = PathApply(prev, s)
		result[i] = prev
	}
	*p = result
	return nil
}

func (p DeletePatch) ChrootTransform(chroot string) {
	for i, s := range p {
		p[i] = ChrootTransform(s, chroot)
	}
}

// sort is private because it's called during `MarshalJSON` so callers don't need to sort.
func (p DeletePatch) sort() {
	slices.SortFunc(p, func(a, b string) int {
		return strings.Compare(a+"/", b+"/")
	})
}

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

package lrudisk

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/google/abfs/shared/entities"
)

const (
	manifestSnapName    = "manifest.snap"
	manifestSnapTmpName = "manifest.snap.tmp"
	manifestWALName     = "manifest.wal"

	snapVersion    uint32 = 1
	snapEntryBytes        = entities.HashSize + 8 + 2 // key(20) + size(8) + metaID(2) = 30

	walOpPut     byte = 1
	walOpTouch   byte = 2
	walOpDelete  byte = 3
	walOpMetaDef byte = 4

	walPutPayloadLen    = 8 + entities.HashSize + 8 + 2 // seq(8) + key(20) + size(8) + metaID(2) = 38
	walTouchPayloadLen  = 8 + entities.HashSize         // seq(8) + key(20) = 28
	walDeletePayloadLen = 8 + entities.HashSize         // seq(8) + key(20) = 28

	manifestBufSize = 256 * 1024
)

var snapMagic = [4]byte{'A', 'L', 'R', 'U'}

type walEvent struct {
	op     byte
	seq    uint64
	key    entities.Hash
	size   int64
	metaID uint16
	meta   string
}

func (s *shard) snapPath() string {
	return filepath.Join(s.dir, manifestSnapName)
}

func (s *shard) walPath() string {
	return filepath.Join(s.dir, manifestWALName)
}

// loadManifest restores the LRU index from manifest.snap and manifest.wal
// without scanning the objects directory. It returns the highest sequence number
// observed, the valid WAL byte offset, and the set of metadata IDs already
// persisted in the snapshot/WAL.
func (s *shard) loadManifest() (maxSeq uint64, walValidBytes int64, persistedMetas map[uint16]bool, err error) {
	persistedMetas = map[uint16]bool{0: true}

	// Clean up any leftover temporary snapshot file from a previous crash.
	_ = os.Remove(filepath.Join(s.dir, manifestSnapTmpName))

	var snapSeq uint64
	snapLoaded, snapSeq, snapMetas, err := loadSnapshot(s.snapPath(), s.lru)
	if err != nil {
		log.Printf("lrudisk: corrupt snapshot %s (%v); resetting manifest", s.snapPath(), err)
		s.lru.reset()
		_ = os.Remove(s.snapPath())
		_ = os.Remove(s.walPath())
		return 0, 0, persistedMetas, nil
	}
	if snapLoaded {
		maxSeq = snapSeq
		for id := range snapMetas {
			persistedMetas[id] = true
		}
	}

	walMaxSeq, walBytes, walMetas, err := replayWAL(s.walPath(), snapSeq, s.lru)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("lrudisk: failed to replay manifest WAL: %w", err)
	}
	if walMaxSeq > maxSeq {
		maxSeq = walMaxSeq
	}
	for id := range walMetas {
		persistedMetas[id] = true
	}

	return maxSeq, walBytes, persistedMetas, nil
}

func loadSnapshot(path string, idx *lruIndex) (loaded bool, snapSeq uint64, metas map[uint16]bool, retErr error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, 0, nil, nil
		}
		return false, 0, nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return false, 0, nil, err
	}
	fileSize := info.Size()

	br := bufio.NewReaderSize(f, manifestBufSize)
	crc := crc32.NewIEEE()
	tr := io.TeeReader(br, crc)

	var header [18]byte // magic(4) + version(4) + snapSeq(8) + numMetas(2)
	if _, err := io.ReadFull(tr, header[:]); err != nil {
		return false, 0, nil, fmt.Errorf("read header: %w", err)
	}
	if [4]byte(header[0:4]) != snapMagic {
		return false, 0, nil, fmt.Errorf("invalid magic %q", header[0:4])
	}
	ver := binary.LittleEndian.Uint32(header[4:8])
	if ver != snapVersion {
		return false, 0, nil, fmt.Errorf("unsupported snapshot version %d", ver)
	}
	snapSeq = binary.LittleEndian.Uint64(header[8:16])
	numMetas := int(binary.LittleEndian.Uint16(header[16:18]))

	metas = make(map[uint16]bool, numMetas)
	var lenBuf [2]byte
	for i := 0; i < numMetas; i++ {
		if _, err := io.ReadFull(tr, lenBuf[:]); err != nil {
			return false, 0, nil, fmt.Errorf("read meta %d length: %w", i, err)
		}
		mLen := int(binary.LittleEndian.Uint16(lenBuf[:]))
		strBuf := make([]byte, mLen)
		if _, err := io.ReadFull(tr, strBuf); err != nil {
			return false, 0, nil, fmt.Errorf("read meta %d bytes: %w", i, err)
		}
		idx.registerMeta(uint16(i), string(strBuf))
		metas[uint16(i)] = true
	}

	var countBuf [8]byte
	if _, err := io.ReadFull(tr, countBuf[:]); err != nil {
		return false, 0, nil, fmt.Errorf("read entry count: %w", err)
	}
	numEntries := binary.LittleEndian.Uint64(countBuf[:])
	if fileSize < 0 || numEntries > uint64(fileSize)/snapEntryBytes {
		return false, 0, nil, fmt.Errorf("entry count %d exceeds file size %d", numEntries, fileSize)
	}
	if numEntries > 0 && numEntries <= math.MaxInt {
		idx.reserve(int(numEntries))
	}

	var entryBuf [snapEntryBytes]byte
	for i := uint64(0); i < numEntries; i++ {
		if _, err := io.ReadFull(tr, entryBuf[:]); err != nil {
			return false, 0, nil, fmt.Errorf("read entry %d: %w", i, err)
		}
		var key entities.Hash
		copy(key[:], entryBuf[0:entities.HashSize])
		size := int64(binary.LittleEndian.Uint64(entryBuf[entities.HashSize : entities.HashSize+8]))
		if size < 0 {
			return false, 0, nil, fmt.Errorf("negative size %d at entry %d", size, i)
		}
		metaID := binary.LittleEndian.Uint16(entryBuf[entities.HashSize+8 : snapEntryBytes])
		idx.put(key, size, metaID)
	}

	var crcBuf [4]byte
	if _, err := io.ReadFull(br, crcBuf[:]); err != nil {
		return false, 0, nil, fmt.Errorf("read checksum: %w", err)
	}
	expectedCRC := binary.LittleEndian.Uint32(crcBuf[:])
	if actualCRC := crc.Sum32(); actualCRC != expectedCRC {
		return false, 0, nil, fmt.Errorf("checksum mismatch: got 0x%08x, want 0x%08x", actualCRC, expectedCRC)
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		return false, 0, nil, fmt.Errorf("unexpected trailing bytes in snapshot")
	}

	return true, snapSeq, metas, nil
}

func replayWAL(path string, snapSeq uint64, idx *lruIndex) (maxSeq uint64, validOffset int64, metas map[uint16]bool, retErr error) {
	metas = make(map[uint16]bool)
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, metas, nil
		}
		return 0, 0, nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return 0, 0, nil, err
	}

	br := bufio.NewReaderSize(f, manifestBufSize)
	var hdr [3]byte
	var buf []byte
	needsTruncate := false

	for {
		_, err := io.ReadFull(br, hdr[:])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			log.Printf("lrudisk: truncated WAL header at offset %d (%v); truncating tail", validOffset, err)
			needsTruncate = true
			break
		}

		op := hdr[0]
		payloadLen := int(binary.LittleEndian.Uint16(hdr[1:3]))
		need := payloadLen + 4
		if cap(buf) < need {
			buf = make([]byte, need)
		} else {
			buf = buf[:need]
		}
		if _, err := io.ReadFull(br, buf); err != nil {
			log.Printf("lrudisk: truncated WAL record at offset %d (%v); truncating tail", validOffset, err)
			needsTruncate = true
			break
		}

		payload := buf[:payloadLen]
		expectedCRC := binary.LittleEndian.Uint32(buf[payloadLen:])
		crc := crc32.NewIEEE()
		_, _ = crc.Write(hdr[:])
		_, _ = crc.Write(payload)
		if crc.Sum32() != expectedCRC {
			log.Printf("lrudisk: corrupt WAL record checksum at offset %d; truncating tail", validOffset)
			needsTruncate = true
			break
		}

		seq, ok := applyWALRecord(op, payload, snapSeq, idx, metas)
		if !ok {
			log.Printf("lrudisk: invalid WAL record op=%d len=%d at offset %d; truncating tail", op, payloadLen, validOffset)
			needsTruncate = true
			break
		}
		if seq > maxSeq {
			maxSeq = seq
		}
		validOffset += 3 + int64(need)
	}

	if needsTruncate || validOffset < info.Size() {
		if err := f.Truncate(validOffset); err != nil {
			return 0, 0, nil, fmt.Errorf("truncate WAL to %d: %w", validOffset, err)
		}
	}

	return maxSeq, validOffset, metas, nil
}

func applyWALRecord(op byte, payload []byte, snapSeq uint64, idx *lruIndex, metas map[uint16]bool) (uint64, bool) {
	switch op {
	case walOpMetaDef:
		if len(payload) < 12 {
			return 0, false
		}
		seq := binary.LittleEndian.Uint64(payload[0:8])
		metaID := binary.LittleEndian.Uint16(payload[8:10])
		strLen := int(binary.LittleEndian.Uint16(payload[10:12]))
		if len(payload) != 12+strLen {
			return 0, false
		}
		idx.registerMeta(metaID, string(payload[12:]))
		metas[metaID] = true
		return seq, true

	case walOpPut:
		if len(payload) != walPutPayloadLen {
			return 0, false
		}
		seq := binary.LittleEndian.Uint64(payload[0:8])
		var key entities.Hash
		copy(key[:], payload[8:8+entities.HashSize])
		size := int64(binary.LittleEndian.Uint64(payload[8+entities.HashSize : 8+entities.HashSize+8]))
		if size < 0 {
			return 0, false
		}
		metaID := binary.LittleEndian.Uint16(payload[8+entities.HashSize+8 : walPutPayloadLen])
		if seq > snapSeq {
			idx.put(key, size, metaID)
		}
		return seq, true

	case walOpTouch:
		if len(payload) != walTouchPayloadLen {
			return 0, false
		}
		seq := binary.LittleEndian.Uint64(payload[0:8])
		var key entities.Hash
		copy(key[:], payload[8:8+entities.HashSize])
		if seq > snapSeq {
			idx.touch(key)
		}
		return seq, true

	case walOpDelete:
		if len(payload) != walDeletePayloadLen {
			return 0, false
		}
		seq := binary.LittleEndian.Uint64(payload[0:8])
		var key entities.Hash
		copy(key[:], payload[8:8+entities.HashSize])
		if seq > snapSeq {
			idx.remove(key)
		}
		return seq, true

	default:
		return 0, false
	}
}

func writeSnapshot(dir string, snapSeq uint64, metas []string, entries []snapEntry, fsyncDir bool) (retErr error) {
	if len(metas) > math.MaxUint16 {
		return fmt.Errorf("lrudisk: too many metadata entries (%d)", len(metas))
	}

	tmpPath := filepath.Join(dir, manifestSnapTmpName)
	finalPath := filepath.Join(dir, manifestSnapName)

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	bw := bufio.NewWriterSize(f, manifestBufSize)
	crc := crc32.NewIEEE()
	mw := io.MultiWriter(bw, crc)

	var header [18]byte
	copy(header[0:4], snapMagic[:])
	binary.LittleEndian.PutUint32(header[4:8], snapVersion)
	binary.LittleEndian.PutUint64(header[8:16], snapSeq)
	binary.LittleEndian.PutUint16(header[16:18], uint16(len(metas)))
	if _, err := mw.Write(header[:]); err != nil {
		return err
	}

	var lenBuf [2]byte
	for _, m := range metas {
		if len(m) > math.MaxUint16 {
			return fmt.Errorf("lrudisk: metadata value too long (%d bytes)", len(m))
		}
		binary.LittleEndian.PutUint16(lenBuf[:], uint16(len(m)))
		if _, err := mw.Write(lenBuf[:]); err != nil {
			return err
		}
		if _, err := io.WriteString(mw, m); err != nil {
			return err
		}
	}

	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], uint64(len(entries)))
	if _, err := mw.Write(countBuf[:]); err != nil {
		return err
	}

	var entryBuf [snapEntryBytes]byte
	for _, e := range entries {
		copy(entryBuf[0:entities.HashSize], e.key[:])
		binary.LittleEndian.PutUint64(entryBuf[entities.HashSize:entities.HashSize+8], uint64(e.size))
		binary.LittleEndian.PutUint16(entryBuf[entities.HashSize+8:snapEntryBytes], e.metaID)
		if _, err := mw.Write(entryBuf[:]); err != nil {
			return err
		}
	}

	var crcBuf [4]byte
	binary.LittleEndian.PutUint32(crcBuf[:], crc.Sum32())
	if _, err := bw.Write(crcBuf[:]); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	closed = true
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return err
	}
	if fsyncDir {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func encodeWALRecord(bw *bufio.Writer, op byte, payload []byte) (int64, error) {
	if len(payload) > math.MaxUint16 {
		return 0, fmt.Errorf("lrudisk: WAL payload too large (%d bytes)", len(payload))
	}
	var hdr [3]byte
	hdr[0] = op
	binary.LittleEndian.PutUint16(hdr[1:3], uint16(len(payload)))

	crc := crc32.NewIEEE()
	_, _ = crc.Write(hdr[:])
	_, _ = crc.Write(payload)

	var trailer [4]byte
	binary.LittleEndian.PutUint32(trailer[:], crc.Sum32())

	if _, err := bw.Write(hdr[:]); err != nil {
		return 0, err
	}
	if _, err := bw.Write(payload); err != nil {
		return 0, err
	}
	if _, err := bw.Write(trailer[:]); err != nil {
		return 0, err
	}
	return int64(3 + len(payload) + 4), nil
}

func (s *shard) manifestLoop(walFile *os.File, initialWALBytes int64, persistedMetas map[uint16]bool) {
	defer s.manifestWG.Done()
	defer close(s.manifestDone)

	bw := bufio.NewWriterSize(walFile, manifestBufSize)
	walBytes := initialWALBytes
	var lastSnapSeq uint64
	dirty := false

	writeEvent := func(ev walEvent) {
		if walFile == nil {
			return
		}
		if ev.seq <= lastSnapSeq && ev.op != walOpMetaDef {
			return
		}
		if ev.op == walOpPut && !persistedMetas[ev.metaID] {
			metaLen := len(ev.meta)
			if metaLen <= math.MaxUint16 {
				payload := make([]byte, 12+metaLen)
				binary.LittleEndian.PutUint64(payload[0:8], ev.seq)
				binary.LittleEndian.PutUint16(payload[8:10], ev.metaID)
				binary.LittleEndian.PutUint16(payload[10:12], uint16(metaLen))
				copy(payload[12:], ev.meta)
				if n, err := encodeWALRecord(bw, walOpMetaDef, payload); err != nil {
					log.Printf("lrudisk: failed to write WAL meta record: %v", err)
				} else {
					walBytes += n
					persistedMetas[ev.metaID] = true
					dirty = true
				}
			}
		}

		var stackPayload [walPutPayloadLen]byte
		var payload []byte
		switch ev.op {
		case walOpPut:
			binary.LittleEndian.PutUint64(stackPayload[0:8], ev.seq)
			copy(stackPayload[8:8+entities.HashSize], ev.key[:])
			binary.LittleEndian.PutUint64(stackPayload[8+entities.HashSize:8+entities.HashSize+8], uint64(ev.size))
			binary.LittleEndian.PutUint16(stackPayload[8+entities.HashSize+8:walPutPayloadLen], ev.metaID)
			payload = stackPayload[:walPutPayloadLen]
		case walOpTouch, walOpDelete:
			binary.LittleEndian.PutUint64(stackPayload[0:8], ev.seq)
			copy(stackPayload[8:8+entities.HashSize], ev.key[:])
			payload = stackPayload[:walTouchPayloadLen]
		default:
			return
		}

		n, err := encodeWALRecord(bw, ev.op, payload)
		if err != nil {
			log.Printf("lrudisk: failed to write WAL record: %v", err)
			return
		}
		walBytes += n
		dirty = true
	}

	flushWAL := func() error {
		if !dirty || walFile == nil {
			return nil
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		if s.fsync {
			if err := walFile.Sync(); err != nil {
				return err
			}
		}
		dirty = false
		return nil
	}

	compact := func() error {
		s.mu.Lock()
		snapSeq := s.seq
		entries, metas := s.lru.snapshotLRUtoMRU()
		s.mu.Unlock()

		if err := writeSnapshot(s.dir, snapSeq, metas, entries, s.fsync); err != nil {
			return err
		}
		// Reset WAL after atomic snapshot swap.
		if walFile != nil {
			_ = bw.Flush()
			if err := walFile.Close(); err != nil {
				log.Printf("lrudisk: error closing old WAL during compaction: %v", err)
			}
			walFile = nil
		}
		newWAL, err := os.OpenFile(s.walPath(), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
		if err != nil {
			return err
		}
		walFile = newWAL
		bw.Reset(walFile)
		walBytes = 0
		dirty = false
		lastSnapSeq = snapSeq
		persistedMetas = make(map[uint16]bool, len(metas))
		for i := range metas {
			persistedMetas[uint16(i)] = true
		}
		s.manifestCompacts.Add(1)
		return nil
	}

	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()

	walCh := s.walCh
	touchCh := s.touchCh

	for walCh != nil || touchCh != nil {
		select {
		case ev, ok := <-walCh:
			if !ok {
				walCh = nil
				continue
			}
			writeEvent(ev)
			if walBytes >= s.compactThreshold {
				if err := compact(); err != nil {
					log.Printf("lrudisk: manifest compaction failed: %v", err)
				}
			}

		case ev, ok := <-touchCh:
			if !ok {
				touchCh = nil
				continue
			}
			writeEvent(ev)
			if walBytes >= s.compactThreshold {
				if err := compact(); err != nil {
					log.Printf("lrudisk: manifest compaction failed: %v", err)
				}
			}

		case <-ticker.C:
			if err := flushWAL(); err != nil {
				log.Printf("lrudisk: WAL flush failed: %v", err)
			}

		case reply := <-s.manifestSyncCh:
			// Drain currently queued events before flushing.
			for drained := false; !drained; {
				select {
				case ev, ok := <-walCh:
					if !ok {
						walCh = nil
					} else {
						writeEvent(ev)
					}
				case ev, ok := <-touchCh:
					if !ok {
						touchCh = nil
					} else {
						writeEvent(ev)
					}
				default:
					drained = true
				}
			}
			var syncErr error
			if walBytes >= s.compactThreshold {
				syncErr = compact()
			} else {
				syncErr = flushWAL()
			}
			reply <- syncErr
		}
	}

	// Both channels are closed and drained during Close(): persist a clean
	// snapshot and close the truncated WAL.
	var finalErr error
	if err := compact(); err != nil {
		finalErr = err
		if flushErr := flushWAL(); flushErr != nil {
			finalErr = errors.Join(finalErr, flushErr)
		}
	}
	if walFile != nil {
		if err := walFile.Close(); err != nil {
			finalErr = errors.Join(finalErr, err)
		}
	}
	s.manifestCloseErr = finalErr
}

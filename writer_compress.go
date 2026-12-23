// Copyright 2026 The go-erofs Authors.
//
// SPDX-License-Identifier: Apache-2.0

package erofs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"github.com/ulikunitz/xz/lzma"

	"github.com/erofs/go-erofs/internal/disk"
)

// Compression selects an EROFS compression algorithm for the writer.
// CompressionNone preserves the uncompressed layout.
type Compression uint8

const (
	// CompressionNone disables compression.
	CompressionNone Compression = iota
	// CompressionLZ4 uses raw LZ4 blocks with EROFS zero-padding.
	CompressionLZ4
	// CompressionLZMA uses microLZMA streams.
	CompressionLZMA
	// CompressionZstd uses standard Zstandard frames.
	CompressionZstd
)

// WithCompression enables compression for regular files in the produced image.
// Files small enough for inline storage keep the inline layout; larger files
// use COMPRESSED_FULL and are grouped into one-block physical clusters.
func WithCompression(c Compression) CreateOpt {
	return func(o *createOptions) {
		o.compression = c
	}
}

const (
	lzmaCompressionDictionary = 1 << 24
	zstdCompressionWindowLog  = 20
	zstdCompressionWindowSize = 1 << zstdCompressionWindowLog
)

// lclusterEntry is one logical-cluster index entry emitted for a compressed
// inode. HEAD1/PLAIN entries carry their pcluster address; NONHEAD entries
// carry the distance back to their owning HEAD.
type lclusterEntry struct {
	typ    uint8
	pblk   uint32
	delta0 uint16
}

// blockCompressor is the codec-facing part of the compressed writer. The
// encoder returns nil for an incompressible input so the caller can emit a
// PLAIN lcluster that stays in one physical block.
type blockCompressor interface {
	algorithmID() uint8
	compress(src []byte) ([]byte, error)
	compressionConfig() []byte
	closeCompressor() error
}

type lz4BlockCompressor struct {
	encoder lz4.Compressor
}

func (c *lz4BlockCompressor) compress(src []byte) ([]byte, error) {
	dst := make([]byte, lz4.CompressBlockBound(len(src)))
	n, err := c.encoder.CompressBlock(src, dst)
	if err != nil {
		return nil, fmt.Errorf("lz4 compress: %w", err)
	}
	if n == 0 || n >= len(src) {
		return nil, nil
	}
	return dst[:n], nil
}

func (c *lz4BlockCompressor) algorithmID() uint8 { return disk.CompressionLZ4 }

func (c *lz4BlockCompressor) compressionConfig() []byte { return nil }

func (c *lz4BlockCompressor) closeCompressor() error { return nil }

type lzmaBlockCompressor struct{}

func (lzmaBlockCompressor) compress(src []byte) ([]byte, error) {
	var output bytes.Buffer
	config := lzma.WriterConfig{
		DictCap:      lzmaCompressionDictionary,
		Size:         int64(len(src)),
		SizeInHeader: true,
	}
	writer, err := config.NewWriter(&output)
	if err != nil {
		return nil, fmt.Errorf("lzma compress init: %w", err)
	}
	if _, err := writer.Write(src); err != nil {
		return nil, fmt.Errorf("lzma compress: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("lzma compress close: %w", err)
	}
	classic := output.Bytes()
	if len(classic) < lzma.HeaderLen+1 {
		return nil, nil
	}
	// EROFS stores LZMA as microLZMA: the inverted properties byte followed by
	// the range-coder stream. The xz writer emits a classic 13-byte header and
	// a dummy zero byte before that stream; drop both.
	micro := make([]byte, 0, len(classic)-lzma.HeaderLen)
	micro = append(micro, ^classic[0])
	micro = append(micro, classic[lzma.HeaderLen+1:]...)
	if len(micro) >= len(src) {
		return nil, nil
	}
	return micro, nil
}

func (lzmaBlockCompressor) algorithmID() uint8 { return disk.CompressionLZMA }

func (lzmaBlockCompressor) compressionConfig() []byte {
	payload := make([]byte, 14)
	binary.LittleEndian.PutUint32(payload[0:4], lzmaCompressionDictionary)
	// format (bytes 4:6) and the eight reserved bytes are zero.
	return payload
}

func (lzmaBlockCompressor) closeCompressor() error { return nil }

type zstdBlockCompressor struct {
	encoder *zstd.Encoder
}

func newZstdBlockCompressor() (*zstdBlockCompressor, error) {
	encoder, err := zstd.NewWriter(nil,
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithWindowSize(zstdCompressionWindowSize),
	)
	if err != nil {
		return nil, fmt.Errorf("zstd compress init: %w", err)
	}
	return &zstdBlockCompressor{encoder: encoder}, nil
}

func (c *zstdBlockCompressor) compress(src []byte) ([]byte, error) {
	output := c.encoder.EncodeAll(src, make([]byte, 0, len(src)))
	if len(output) >= len(src) {
		return nil, nil
	}
	return output, nil
}

func (c *zstdBlockCompressor) algorithmID() uint8 { return disk.CompressionZstd }

func (c *zstdBlockCompressor) compressionConfig() []byte {
	payload := make([]byte, 6)
	// format = 0 (standard Zstandard frame), window_log - 10.
	payload[1] = zstdCompressionWindowLog - 10
	return payload
}

func (c *zstdBlockCompressor) closeCompressor() error {
	return c.encoder.Close()
}

func pickBlockCompressor(compression Compression) (blockCompressor, error) {
	switch compression {
	case CompressionLZ4:
		return &lz4BlockCompressor{}, nil
	case CompressionLZMA:
		return lzmaBlockCompressor{}, nil
	case CompressionZstd:
		return newZstdBlockCompressor()
	default:
		return nil, fmt.Errorf("compression %d: %w", compression, ErrNotImplemented)
	}
}

// compressionConfigRecord wraps a per-codec payload in the COMPR_CFGS record
// framing (u16 length, payload, 4-byte alignment). Only the single configured
// codec is emitted by this writer.
func compressionConfigRecord(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}
	record := make([]byte, 2+len(payload))
	binary.LittleEndian.PutUint16(record[0:2], uint16(len(payload)))
	copy(record[2:], payload)
	for len(record)%4 != 0 {
		record = append(record, 0)
	}
	return record
}

// resolveCompressor resolves the configured codec and its COMPR_CFGS record.
func (w *erofsWriter) resolveCompressor() error {
	if w.compResolved {
		return nil
	}
	compressor, err := pickBlockCompressor(w.compression)
	if err != nil {
		return err
	}
	w.comp = compressor
	w.algoID = compressor.algorithmID()
	w.comprCfgs = compressionConfigRecord(compressor.compressionConfig())
	w.compResolved = true
	return nil
}

func (w *erofsWriter) closeCompressor() {
	if w.comp != nil {
		_ = w.comp.closeCompressor()
		w.comp = nil
	}
}

// compressEntries compresses every COMPRESSED_FULL regular file into the
// shared compressed-data spool. Grouping multiple lclusters into one physical
// block is what makes compression reduce the image size; no BIG_PCLUSTER
// feature is needed because each pcluster is exactly one block.
func (w *erofsWriter) compressEntries() error {
	hasCompressed := false
	for _, e := range w.entries {
		if e.layout == disk.LayoutCompressedFull && e.hardLinkPrimary == nil {
			hasCompressed = true
			break
		}
	}
	if !hasCompressed {
		return nil
	}
	if err := w.resolveCompressor(); err != nil {
		return err
	}
	defer w.closeCompressor()
	for _, e := range w.entries {
		if e.layout != disk.LayoutCompressedFull || e.hardLinkPrimary != nil {
			continue
		}
		if err := w.compressEntry(e); err != nil {
			return err
		}
	}
	return nil
}

// compressEntry reads one file's source data and emits its pclusters into the
// compressed-data spool. The index entries are filled in alongside the spool
// writes; assignDataBlocks later only adds each entry's data-block base to the
// HEAD/PLAIN addresses.
func (w *erofsWriter) compressEntry(e *erofsEntry) error {
	if e.size == 0 {
		return nil
	}
	if e.data == nil {
		return fmt.Errorf("compressed file %s has no data", e.path)
	}
	if err := w.ensureCspool(); err != nil {
		return err
	}
	e.cspoolOff = w.cspoolOff
	if closer, ok := e.data.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}

	nLclusters := int(e.nLclusters)
	entries := make([]lclusterEntry, 0, nLclusters)
	remaining := int64(e.size)
	pblk := uint32(0)

	var open bool
	var openHead int
	var openSrc []byte
	var openCompressed []byte

	finalizeOpen := func() error {
		if !open {
			return nil
		}
		if err := w.emitCompressedPcluster(openCompressed); err != nil {
			return err
		}
		pblk++
		open = false
		openSrc = nil
		openCompressed = nil
		return nil
	}

	for i := 0; i < nLclusters; i++ {
		chunkSize := w.blockSize
		if remaining < int64(chunkSize) {
			chunkSize = int(remaining)
		}
		if chunkSize <= 0 {
			return fmt.Errorf("compressed file %s ended before lcluster %d", e.path, i)
		}
		chunk := make([]byte, chunkSize)
		if _, err := io.ReadFull(e.data, chunk); err != nil {
			return fmt.Errorf("read data for %s at lcluster %d: %w", e.path, i, err)
		}
		remaining -= int64(chunkSize)

		if open && uint32(i-openHead) <= 0xffff {
			trial := make([]byte, 0, len(openSrc)+len(chunk))
			trial = append(trial, openSrc...)
			trial = append(trial, chunk...)
			compressed, err := w.comp.compress(trial)
			if err != nil {
				return fmt.Errorf("compress %s at lcluster %d: %w", e.path, i, err)
			}
			if compressed != nil && len(compressed) <= w.blockSize && len(compressed) < len(trial) {
				openSrc = trial
				openCompressed = compressed
				entries = append(entries, lclusterEntry{
					typ:    zErofsLclusterTypeNonhead,
					delta0: uint16(i - openHead),
				})
				continue
			}
		}
		if err := finalizeOpen(); err != nil {
			return err
		}

		compressed, err := w.comp.compress(chunk)
		if err != nil {
			return fmt.Errorf("compress %s at lcluster %d: %w", e.path, i, err)
		}
		if compressed != nil && len(compressed) <= w.blockSize && len(compressed) < len(chunk) {
			entries = append(entries, lclusterEntry{
				typ:  zErofsLclusterTypeHead1,
				pblk: pblk,
			})
			open = true
			openHead = i
			openSrc = chunk
			openCompressed = compressed
			continue
		}
		entries = append(entries, lclusterEntry{
			typ:  zErofsLclusterTypePlain,
			pblk: pblk,
		})
		if err := w.emitPlainPcluster(chunk); err != nil {
			return err
		}
		pblk++
	}

	if err := finalizeOpen(); err != nil {
		return err
	}
	if remaining != 0 {
		return fmt.Errorf("compressed file %s has %d unread bytes", e.path, remaining)
	}
	if len(entries) != nLclusters {
		return fmt.Errorf("compressed file %s emitted %d lcluster entries, want %d",
			e.path, len(entries), nLclusters)
	}
	e.lclusterEntries = entries
	e.nPblks = pblk
	if got := w.cspoolOff - e.cspoolOff; got != int64(pblk)*int64(w.blockSize) {
		return fmt.Errorf("compressed file %s wrote %d bytes, want %d",
			e.path, got, int64(pblk)*int64(w.blockSize))
	}
	return nil
}

// emitCompressedPcluster pads one compressed pcluster to a full block and
// appends it to the compressed-data spool. EROFS right-aligns compressed
// payloads in the physical cluster: leading zero bytes are the pad required by
// EROFS_FEATURE_INCOMPAT_LZ4_0PADDING (and mandatory for the other codecs).
func (w *erofsWriter) emitCompressedPcluster(data []byte) error {
	if len(data) > w.blockSize {
		return fmt.Errorf("compressed pcluster is %d bytes, block size is %d: %w",
			len(data), w.blockSize, ErrInvalid)
	}
	block := make([]byte, w.blockSize)
	copy(block[w.blockSize-len(data):], data)
	return w.writeCspool(block)
}

// emitPlainPcluster emits one uncompressed pcluster block, left-aligned with
// trailing zeros.
func (w *erofsWriter) emitPlainPcluster(data []byte) error {
	if len(data) > w.blockSize {
		return fmt.Errorf("plain pcluster is %d bytes, block size is %d: %w",
			len(data), w.blockSize, ErrInvalid)
	}
	block := make([]byte, w.blockSize)
	copy(block, data)
	return w.writeCspool(block)
}

func (w *erofsWriter) ensureCspool() error {
	if w.cspool != nil {
		return nil
	}
	tmp, err := os.CreateTemp(w.tempDir, "erofs-compressed-*")
	if err != nil {
		return fmt.Errorf("create compressed data spool: %w", err)
	}
	w.cspool = tmp
	if err := os.Remove(tmp.Name()); err != nil {
		_ = tmp.Close()
		w.cspool = nil
		return fmt.Errorf("unlink compressed data spool: %w", err)
	}
	return nil
}

func (w *erofsWriter) writeCspool(block []byte) error {
	if err := w.ensureCspool(); err != nil {
		return err
	}
	if _, err := w.cspool.Write(block); err != nil {
		return fmt.Errorf("write compressed data spool: %w", err)
	}
	w.cspoolOff += int64(len(block))
	return nil
}

func (w *erofsWriter) closeCspool() {
	if w.cspool != nil {
		_ = w.cspool.Close()
		w.cspool = nil
	}
}

// writeCompressedData writes one entry's compressed pcluster blocks and
// converts the relative pcluster addresses in its index to absolute blocks.
func (w *erofsWriter) writeCompressedData(out io.Writer, e *erofsEntry) error {
	if e.nPblks == 0 {
		return nil
	}
	for i := range e.lclusterEntries {
		entry := &e.lclusterEntries[i]
		if entry.typ != zErofsLclusterTypeNonhead {
			entry.pblk += e.dataBlkAddr
		}
	}
	size := int64(e.nPblks) * int64(w.blockSize)
	src := io.NewSectionReader(w.cspool, e.cspoolOff, size)
	n, err := io.CopyBuffer(onlyWriter{out}, src, w.copyBuf)
	if err != nil {
		return fmt.Errorf("copy compressed data for %s: %w", e.path, err)
	}
	if n != size {
		return fmt.Errorf("copy compressed data for %s: short copy: got %d bytes, want %d",
			e.path, n, size)
	}
	return nil
}

// writeCompressedTrailing writes a COMPRESSED_FULL inode's map header and
// legacy lcluster index. It includes the optional 4-byte alignment before the
// 8-byte header and the 8-byte legacy index gap.
func (w *erofsWriter) writeCompressedTrailing(buf io.Writer, e *erofsEntry) error {
	if len(e.lclusterEntries) != int(e.nLclusters) {
		return fmt.Errorf("compressed file %s has %d lcluster entries, want %d",
			e.path, len(e.lclusterEntries), e.nLclusters)
	}
	headerSize := inodeCoreSize(e) + e.xattrSize
	alignPad := (8 - (headerSize % 8)) % 8
	if alignPad > 0 {
		if _, err := buf.Write(w.zeroBuf[:alignPad]); err != nil {
			return err
		}
	}

	var header [disk.SizeZErofsMapHeader]byte
	// fragment/idata union (0: no inline tail), h_advise (0: legacy index),
	// h_algorithmtype, h_clusterbits (0: lcluster == block size).
	header[6] = w.algoID
	if _, err := buf.Write(header[:]); err != nil {
		return err
	}
	if _, err := buf.Write(w.zeroBuf[:8]); err != nil {
		return err
	}

	var entry [disk.SizeZErofsLclusterIndex]byte
	for _, lcluster := range e.lclusterEntries {
		clear(entry[:])
		binary.LittleEndian.PutUint16(entry[0:2], uint16(lcluster.typ)&0x3)
		if lcluster.typ == zErofsLclusterTypeNonhead {
			binary.LittleEndian.PutUint32(entry[4:8], uint32(lcluster.delta0))
		} else {
			binary.LittleEndian.PutUint32(entry[4:8], lcluster.pblk)
		}
		if _, err := buf.Write(entry[:]); err != nil {
			return err
		}
	}
	return nil
}

// entryDataBlocks returns the number of local data blocks owned by e.
func (w *erofsWriter) entryDataBlocks(e *erofsEntry) int {
	if e.hardLinkPrimary != nil {
		return 0
	}
	switch e.layout {
	case disk.LayoutFlatPlain:
		ds := w.flatPlainDataSize(e)
		if ds == 0 {
			return 0
		}
		return (ds + w.blockSize - 1) / w.blockSize
	case disk.LayoutCompressedFull:
		return int(e.nPblks)
	default:
		return 0
	}
}

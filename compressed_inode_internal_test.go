// Copyright 2026 The go-erofs Authors.
//
// SPDX-License-Identifier: Apache-2.0

package erofs

import (
	"bytes"
	"os"
	"testing"

	"github.com/erofs/go-erofs/internal/disk"
)

func TestCompressedWriterStockCompatibleLayout(t *testing.T) {
	payload := bytes.Repeat([]byte("stock-compatible compressed writer payload\n"), 2048)

	output, err := os.CreateTemp(t.TempDir(), "writer-*.erofs")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()

	writer := Create(output, WithCompression(CompressionLZMA))
	entry, err := writer.Create("/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := entry.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	opened, err := Open(output)
	if err != nil {
		t.Fatal(err)
	}
	img, ok := opened.(*image)
	if !ok {
		t.Fatalf("Open returned %T, want *image", opened)
	}
	openedFile, err := img.Open("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	fileHandle, ok := openedFile.(*file)
	if !ok {
		t.Fatalf("Open returned %T, want *file", openedFile)
	}
	ino, err := fileHandle.readInfo()
	if err != nil {
		t.Fatal(err)
	}
	if ino.inodeLayout != disk.LayoutCompressedFull {
		t.Fatalf("inode layout = %d, want %d", ino.inodeLayout, disk.LayoutCompressedFull)
	}

	z, err := img.zmapFor(ino)
	if err != nil {
		t.Fatal(err)
	}
	extent, err := z.resolveExtent(0)
	if err != nil {
		t.Fatal(err)
	}
	if extent.algo != compressionLZMA {
		t.Fatalf("compression algorithm = %d, want lzma", extent.algo)
	}
	if extent.pclusterBlocks != 1 {
		t.Fatalf("pcluster blocks = %d, want 1", extent.pclusterBlocks)
	}
	if ino.inodeData != uint32(extent.pclusterBlocks) {
		t.Fatalf("i_u.compressed_blocks = %d, want %d", ino.inodeData, extent.pclusterBlocks)
	}

	blockSize := int(img.blockSize())
	block := make([]byte, blockSize)
	if _, err := img.meta.ReadAt(block, int64(extent.pblk)*int64(blockSize)); err != nil {
		t.Fatal(err)
	}
	compressed, err := (lzmaBlockCompressor{}).compress(payload)
	if err != nil {
		t.Fatal(err)
	}
	if compressed == nil {
		t.Fatal("test payload did not compress")
	}
	expected := make([]byte, blockSize)
	copy(expected[blockSize-len(compressed):], compressed)
	if !bytes.Equal(block, expected) {
		t.Fatal("compressed pcluster is not the expected right-aligned microLZMA payload")
	}
}

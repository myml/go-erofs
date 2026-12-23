// Copyright 2026 The go-erofs Authors.
//
// SPDX-License-Identifier: Apache-2.0

package erofs_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io/fs"
	"testing"

	erofs "github.com/erofs/go-erofs"
	"github.com/erofs/go-erofs/internal/erofstest"
)

// compressedWriterFixture returns:
//   - a compressible file whose size is not block-aligned,
//   - a high-entropy file that should take the PLAIN pcluster path,
//   - a small file that stays inline.
func compressedWriterFixture(t *testing.T) ([]byte, []byte, []byte) {
	t.Helper()
	big := bytes.Repeat([]byte("go-erofs compressed writer payload\n"), 1024)
	big = append(big, bytes.Repeat([]byte("tail"), 31)...)

	random := make([]byte, 3*4096+17)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	small := []byte("small file\n")
	return big, random, small
}

func buildCompressedWriterImage(t *testing.T, compression erofs.Compression, big, random, small []byte) []byte {
	t.Helper()
	var buf testBuffer
	w := erofs.Create(&buf, erofs.WithCompression(compression))

	writeFile := func(name string, data []byte) {
		t.Helper()
		f, err := w.Create(name)
		if err != nil {
			t.Fatalf("Create(%s): %v", name, err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatalf("Write(%s): %v", name, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close(%s): %v", name, err)
		}
	}
	if err := w.Mkdir("/data", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	writeFile("/big.bin", big)
	writeFile("/data/random.bin", random)
	writeFile("/data/small.txt", small)
	// Make the compressed inode's trailer start at a 4-byte (not 8-byte)
	// boundary to exercise the map-header alignment padding.
	if err := w.Setxattr("/big.bin", "user.test", "v"); err != nil {
		t.Fatalf("Setxattr: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close image: %v", err)
	}
	return append([]byte(nil), buf.Bytes()...)
}

func TestCompressedWriterRoundTrip(t *testing.T) {
	big, random, small := compressedWriterFixture(t)
	codecs := []erofs.Compression{
		erofs.CompressionNone,
		erofs.CompressionLZ4,
		erofs.CompressionLZMA,
		erofs.CompressionZstd,
	}
	var uncompressedSize int
	for _, compression := range codecs {
		image := buildCompressedWriterImage(t, compression, big, random, small)
		if compression == erofs.CompressionNone {
			uncompressedSize = len(image)
		} else if len(image) >= uncompressedSize {
			t.Errorf("compression %d image is %d bytes, uncompressed image is %d bytes",
				compression, len(image), uncompressedSize)
		}

		// fsck.erofs validates metadata and the overall image structure. It
		// deliberately does not run --extract here: like images from the frozen
		// Rust reference writer, LZMA/Zstd pclusters are padding-carrying
		// streams without the stock mkfs microLZMA/compact stream marking, so
		// the stock extractor rejects them. The Go reader below and the
		// reference Rust reader both decode this exact layout.
		erofstest.FsckErofsBytes(t, image)

		efs, err := erofs.Open(bytes.NewReader(image))
		if err != nil {
			t.Fatalf("Open(compression %d): %v", compression, err)
		}
		for name, want := range map[string][]byte{
			"big.bin":         big,
			"data/random.bin": random,
			"data/small.txt":  small,
		} {
			got, err := fs.ReadFile(efs, name)
			if err != nil {
				t.Fatalf("ReadFile(%s, compression %d): %v", name, compression, err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("contents of %s differ with compression %d", name, compression)
			}
		}
	}
}

func TestCompressedWriterRejectsUnknownCodec(t *testing.T) {
	var buf testBuffer
	w := erofs.Create(&buf, erofs.WithCompression(erofs.Compression(99)))
	f, err := w.Create("/large.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Repeat([]byte("compressible"), 1024)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); !errors.Is(err, erofs.ErrNotImplemented) {
		t.Fatalf("Close error = %v, want ErrNotImplemented", err)
	}
}

// Package adb reads the ADB container that apk-tools v3 uses for packages,
// repository indexes and the installed database.
//
// A file holds one ADB block with a tree of typed values, then signature and
// data blocks. NewReader decompresses the file and reads the tree. Next steps
// through the other blocks. The meaning of each object field is up to the
// caller, since a file names its schema but does not describe it.
//
// Signatures are exposed as blocks but not verified. Data blocks are not
// checked against the hashes in the tree.
package adb

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/git-pkgs/archives/internal/decompress"
	"github.com/klauspost/compress/flate"
)

// Schema identifies the layout of a file's root object.
type Schema uint32

// Schemas defined by apk-tools.
const (
	SchemaIndex       Schema = 0x78646e69 // "indx"
	SchemaPackage     Schema = 0x676b6370 // "pckg"
	SchemaInstalledDB Schema = 0x00626469 // "idb\0"
)

// BlockType is the type of a block that follows the ADB block.
type BlockType uint8

const (
	BlockSignature BlockType = 1
	BlockData      BlockType = 2
)

// Block describes a signature or data block.
type Block struct {
	Type BlockType
	Size int64 // payload bytes, without the block header or padding
}

// Options configures a Reader.
type Options struct {
	// MaxDecompressedBytes bounds the whole decompressed file, blocks and
	// headers included. Zero means 512 MiB.
	MaxDecompressedBytes int64
	// MaxTreeBytes bounds the content of the ADB block, which is held in
	// memory. Zero means MaxDecompressedBytes.
	MaxTreeBytes int64
}

var (
	// ErrFormat reports input that is not a well-formed ADB file.
	ErrFormat = errors.New("invalid ADB data")
	// ErrDecompressLimit is the same error as archives.ErrDecompressLimit.
	ErrDecompressLimit = decompress.ErrLimit
)

const (
	defaultMaxDecompressed = 512 << 20

	magicSize       = 4
	blockHeaderSize = 4
	extHeaderSize   = 16
	blockAlignment  = 8
	treeHeaderSize  = 8

	blockADB       = 0
	blockExt       = 3 // the size does not fit in 30 bits
	blockTypeShift = 30
	blockValueMask = 1<<blockTypeShift - 1

	compressionNone    = 0
	compressionDeflate = 1
	compressionZstd    = 2
)

// Reader reads an ADB file. It is not safe for concurrent use, but the values
// returned by Root are.
type Reader struct {
	r      *limitedReader
	input  *inputReader
	closer io.Closer
	schema Schema
	root   Value

	last      BlockType // type of the current block, zero before the first
	remaining int64     // unread payload of the current block
	padding   int64
	err       error // ends iteration
}

// NewReader reads the file header and the ADB block. The caller must close the
// Reader, which does not close r.
func NewReader(r io.Reader, options Options) (*Reader, error) {
	limit := options.MaxDecompressedBytes
	if limit < 0 {
		return nil, fmt.Errorf("adb: negative MaxDecompressedBytes %d", limit)
	}
	if limit == 0 {
		limit = defaultMaxDecompressed
	}
	treeLimit := options.MaxTreeBytes
	if treeLimit < 0 {
		return nil, fmt.Errorf("adb: negative MaxTreeBytes %d", treeLimit)
	}
	if treeLimit == 0 {
		treeLimit = limit
	}
	input := &inputReader{r: r}
	content, closer, err := decompressed(input)
	if err != nil {
		return nil, err
	}
	a := &Reader{r: &limitedReader{r: content, remaining: limit, limit: limit}, input: input, closer: closer}
	if err := a.readTree(treeLimit); err != nil {
		_ = a.Close()
		return nil, err
	}
	return a, nil
}

// decompressed returns the uncompressed stream, which starts with "ADB.".
func decompressed(input *inputReader) (io.Reader, io.Closer, error) {
	br := bufio.NewReader(input)
	magic, err := br.Peek(magicSize)
	if err != nil {
		return nil, nil, input.readError("file header", err)
	}
	if string(magic[:magicSize-1]) != "ADB" {
		return nil, nil, fmt.Errorf("%w: bad magic %q", ErrFormat, magic)
	}

	var algorithm byte
	switch magic[magicSize-1] {
	case '.':
		return br, nil, nil
	case 'd':
		algorithm = compressionDeflate
		_, _ = br.Discard(magicSize)
	case 'c':
		var header [magicSize + 2]byte // magic, algorithm, level
		if _, err := io.ReadFull(br, header[:]); err != nil {
			return nil, nil, input.readError("compression header", err)
		}
		algorithm = header[magicSize]
	default:
		return nil, nil, fmt.Errorf("%w: bad magic %q", ErrFormat, magic)
	}

	switch algorithm {
	case compressionNone:
		return br, nil, nil
	case compressionDeflate:
		fr := flate.NewReader(br)
		return fr, fr, nil
	case compressionZstd:
		zr, err := decompress.NewZstdReader(br)
		if err != nil {
			return nil, nil, fmt.Errorf("adb: opening zstd: %w", err)
		}
		return zr, zr, nil
	default:
		return nil, nil, fmt.Errorf("%w: unsupported compression algorithm %d", ErrFormat, algorithm)
	}
}

func (a *Reader) readTree(limit int64) error {
	var header [2 * magicSize]byte
	if _, err := io.ReadFull(a.r, header[:]); err != nil {
		return a.input.readError("file header", err)
	}
	if string(header[:magicSize]) != "ADB." {
		return fmt.Errorf("%w: bad magic %q", ErrFormat, header[:magicSize])
	}
	a.schema = Schema(binary.LittleEndian.Uint32(header[magicSize:]))

	blockType, err := a.readBlockHeader()
	if err != nil {
		if err == io.EOF {
			err = a.input.readError("ADB block", err)
		}
		return err
	}
	if blockType != blockADB {
		return fmt.Errorf("%w: first block has type %d, want ADB", ErrFormat, blockType)
	}
	if a.remaining < treeHeaderSize {
		return fmt.Errorf("%w: ADB block has %d bytes", ErrFormat, a.remaining)
	}
	if a.remaining > limit {
		return fmt.Errorf("%w: ADB block has %d bytes, limit is %d", ErrDecompressLimit, a.remaining, limit)
	}
	if a.remaining > a.r.remaining {
		return a.r.limitError()
	}
	// Grow with the content, as the declared size is untrusted.
	var tree bytes.Buffer
	if _, err := io.CopyN(&tree, a.r, a.remaining); err != nil {
		return a.input.readError("ADB block", err)
	}
	a.remaining = 0
	data := tree.Bytes()
	if data[0] != 0 {
		return fmt.Errorf("%w: unsupported ADB version %d", ErrFormat, data[0])
	}
	a.root = Value{tree: data, tag: binary.LittleEndian.Uint32(data[4:])}
	return nil
}

// readBlockHeader reads the next block's header and sets its payload size and
// padding. It returns io.EOF at the end of the file.
func (a *Reader) readBlockHeader() (uint32, error) {
	var header [extHeaderSize]byte
	if _, err := io.ReadFull(a.r, header[:blockHeaderSize]); err != nil {
		if err == io.EOF {
			return 0, err
		}
		return 0, a.input.readError("block header", err)
	}
	word := binary.LittleEndian.Uint32(header[:])
	blockType, size, headerSize := word>>blockTypeShift, uint64(word&blockValueMask), uint64(blockHeaderSize)
	if blockType == blockExt {
		if _, err := io.ReadFull(a.r, header[blockHeaderSize:]); err != nil {
			return 0, a.input.readError("block header", err)
		}
		blockType = word & blockValueMask
		size = binary.LittleEndian.Uint64(header[extHeaderSize-8:])
		headerSize = extHeaderSize
	}
	if size < headerSize || size > math.MaxInt64 {
		return 0, fmt.Errorf("%w: block size %d", ErrFormat, size)
	}
	a.remaining = int64(size - headerSize)
	a.padding = int64(-size % blockAlignment)
	return blockType, nil
}

// Schema returns the schema ID from the file header.
func (a *Reader) Schema() Schema { return a.schema }

// Root returns the root of the tree. It stays valid after Close.
func (a *Reader) Root() Value { return a.root }

// Next advances to the next signature or data block, discarding what is left
// of the current one. It returns io.EOF after the last block. Signature blocks
// come before data blocks. Errors are terminal.
func (a *Reader) Next() (Block, error) {
	if a.err != nil {
		return Block{}, a.err
	}
	block, err := a.next()
	if err != nil {
		a.err = err
		a.remaining = 0
	}
	return block, err
}

func (a *Reader) next() (Block, error) {
	// The two are skipped apart because their sum can overflow.
	for _, n := range []int64{a.remaining, a.padding} {
		if _, err := io.CopyN(io.Discard, a.r, n); err != nil {
			return Block{}, a.input.readError("block", err)
		}
	}
	a.remaining, a.padding = 0, 0

	word, err := a.readBlockHeader()
	if err != nil {
		return Block{}, err
	}
	if word != uint32(BlockSignature) && word != uint32(BlockData) {
		return Block{}, fmt.Errorf("%w: unexpected block type %d", ErrFormat, word)
	}
	blockType := BlockType(word)
	if blockType < a.last {
		return Block{}, fmt.Errorf("%w: signature block after a data block", ErrFormat)
	}
	a.last = blockType
	return Block{Type: blockType, Size: a.remaining}, nil
}

// Read reads the payload of the current block, returning io.EOF at its end.
func (a *Reader) Read(p []byte) (int, error) {
	if a.err != nil {
		return 0, a.err
	}
	if a.remaining == 0 {
		return 0, io.EOF
	}
	n, err := a.r.Read(p[:min(int64(len(p)), a.remaining)])
	a.remaining -= int64(n)
	if err == io.EOF && a.remaining == 0 {
		err = nil
	}
	if err != nil {
		a.err = a.input.readError("block", err)
		return n, a.err
	}
	return n, nil
}

// Close releases the decompressor.
func (a *Reader) Close() error {
	a.err = errors.New("adb: reader is closed")
	if a.closer == nil {
		return nil
	}
	closer := a.closer
	a.closer = nil
	return closer.Close()
}

// inputReader keeps the error its input failed with, to tell it apart from the
// errors a decompressor reports for corrupt data.
type inputReader struct {
	r   io.Reader
	err error
}

func (i *inputReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if err != nil && err != io.EOF {
		i.err = err
	}
	return n, err
}

// readError wraps err, which is ErrFormat unless the input failed or the
// content is over the limit. The input's own error is used if it has one, as
// decompressors can replace it.
func (i *inputReader) readError(what string, err error) error {
	switch {
	case errors.Is(err, ErrDecompressLimit):
		return fmt.Errorf("adb: reading %s: %w", what, err)
	case i.err != nil:
		return fmt.Errorf("adb: reading %s: %w", what, i.err)
	case err == io.EOF:
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("%w: reading %s: %w", ErrFormat, what, err)
}

type limitedReader struct {
	r         io.Reader
	remaining int64
	limit     int64
}

func (l *limitedReader) limitError() error {
	return fmt.Errorf("%w: exceeds %d bytes", ErrDecompressLimit, l.limit)
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if l.remaining == 0 {
		// Only content past the limit is an error, not reaching it.
		var probe [1]byte
		if n, err := io.ReadFull(l.r, probe[:]); n == 0 {
			return 0, err
		}
		return 0, l.limitError()
	}
	n, err := l.r.Read(p[:min(int64(len(p)), l.remaining)])
	l.remaining -= int64(n)
	return n, err
}

package adb_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/git-pkgs/archives"
	"github.com/git-pkgs/archives/adb"
	"github.com/klauspost/compress/zstd"
)

// Field IDs from apk-tools' apk_adb.h.
const (
	depName, depVersion, depMatch                = 1, 2, 3
	infoName, infoVersion, infoHashes            = 1, 2, 3
	infoInstalledSize, infoFileSize, infoDepends = 12, 13, 15
	aclMode, aclUser                             = 1, 2
	fileName, fileACL, fileSize, fileMTime       = 1, 2, 3, 4
	fileHashes, fileTarget                       = 5, 6
	dirName, dirACL, dirFiles                    = 1, 2, 3
	packageInfo, packagePaths                    = 1, 2
	indexDescription, indexPackages              = 1, 2
)

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func open(t testing.TB, data []byte) *adb.Reader {
	t.Helper()
	r, err := adb.NewReader(bytes.NewReader(data), adb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func must[T any](t testing.TB) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func object(t testing.TB, v adb.Value) adb.Object {
	t.Helper()
	return must[adb.Object](t)(v.Object())
}

func array(t testing.TB, v adb.Value) adb.Array {
	t.Helper()
	return must[adb.Array](t)(v.Array())
}

func text(t testing.TB, v adb.Value) string {
	t.Helper()
	return string(must[[]byte](t)(v.Bytes()))
}

func number(t testing.TB, v adb.Value) uint64 {
	t.Helper()
	return must[uint64](t)(v.Uint())
}

// zstdFile compresses a plain file, as Alpine's apk is built without zstd.
func zstdFile(t testing.TB, plain []byte) []byte {
	t.Helper()
	enc := must[*zstd.Encoder](t)(zstd.NewWriter(nil))
	return enc.EncodeAll(plain, []byte("ADBc\x02\x03"))
}

// drain reads every remaining block.
func drain(r *adb.Reader) error {
	for {
		if _, err := r.Next(); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func TestPackage(t *testing.T) {
	plain := fixture(t, "package-none.apk")
	for name, data := range map[string][]byte{
		"none":          plain,
		"explicit none": append([]byte("ADBc\x00\x01"), plain...),
		"deflate":       fixture(t, "package-deflate.apk"),
		"deflate:9":     fixture(t, "package-deflate-9.apk"),
		"zstd":          zstdFile(t, plain),
	} {
		t.Run(name, func(t *testing.T) { checkPackage(t, open(t, data)) })
	}
	t.Run("short reads", func(t *testing.T) {
		r, err := adb.NewReader(iotest.OneByteReader(bytes.NewReader(plain)), adb.Options{})
		if err != nil {
			t.Fatal(err)
		}
		checkPackage(t, r)
	})
}

// checkPackage compares a package with the output of apk adbdump.
func checkPackage(t *testing.T, r *adb.Reader) {
	t.Helper()
	if r.Schema() != adb.SchemaPackage {
		t.Fatalf("schema = %#x", r.Schema())
	}
	pkg := object(t, r.Root())
	info := object(t, pkg.Field(packageInfo))
	if got := text(t, info.Field(infoName)) + " " + text(t, info.Field(infoVersion)); got != "adbtest 1.2.3-r4" {
		t.Errorf("package = %q", got)
	}
	if got := number(t, info.Field(infoInstalledSize)); got != 707 {
		t.Errorf("installed size = %d", got)
	}
	if !info.Field(infoFileSize).IsNull() || !info.Field(99).IsNull() || !info.Field(0).IsNull() {
		t.Error("fields the object does not have are not null")
	}

	paths := array(t, pkg.Field(packagePaths))
	var names []string
	type location struct{ path, file uint32 }
	files := map[location]adb.Object{}
	for i := range paths.Len() {
		dir := object(t, paths.Item(i))
		names = append(names, text(t, dir.Field(dirName))+"/")
		if mode := number(t, object(t, dir.Field(dirACL)).Field(aclMode)); mode != 0o755 {
			t.Errorf("%s mode = %o", names[len(names)-1], mode)
		}
		entries := array(t, dir.Field(dirFiles))
		for j := range entries.Len() {
			file := object(t, entries.Item(j))
			names = append(names, text(t, file.Field(fileName)))
			// Data blocks count paths and files from 1.
			files[location{uint32(i + 1), uint32(j + 1)}] = file
		}
	}
	if got, want := strings.Join(names, " "), "/ usr/ usr/share/ usr/share/adbtest/ blank hello.txt link numbers.txt usr/share/adbtest/empty/"; got != want {
		t.Errorf("paths = %q, want %q", got, want)
	}
	link := files[location{4, 3}]
	if got := text(t, link.Field(fileTarget)); got != "\x00\xa0hello.txt" {
		t.Errorf("link target = %q", got)
	}
	acl := object(t, link.Field(fileACL))
	if number(t, acl.Field(aclMode)) != 0o777 || text(t, acl.Field(aclUser)) != "root" || number(t, link.Field(fileMTime)) != 1704164645 {
		t.Error("link metadata does not match")
	}

	block := must[adb.Block](t)(r.Next())
	signature := must[[]byte](t)(io.ReadAll(r))
	if block.Type != adb.BlockSignature || int64(len(signature)) != block.Size || !bytes.HasPrefix(signature, []byte{0, 4}) {
		t.Errorf("signature block = %+v, payload %x", block, signature)
	}
	for _, want := range []struct {
		location
		size int64
	}{{location{4, 2}, 15}, {location{4, 4}, 692}} {
		block := must[adb.Block](t)(r.Next())
		if block.Type != adb.BlockData || block.Size != want.size+8 {
			t.Fatalf("data block = %+v, want %d bytes of content", block, want.size)
		}
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			t.Fatal(err)
		}
		got := location{binary.LittleEndian.Uint32(header[:]), binary.LittleEndian.Uint32(header[4:])}
		if got != want.location {
			t.Fatalf("data block is for %+v, want %+v", got, want.location)
		}
		sum := sha256.Sum256(must[[]byte](t)(io.ReadAll(r)))
		file := files[got]
		if !bytes.Equal(sum[:], must[[]byte](t)(file.Field(fileHashes).Bytes())) || number(t, file.Field(fileSize)) != uint64(want.size) {
			t.Errorf("content of %s does not match its metadata", text(t, file.Field(fileName)))
		}
	}
	for range 2 {
		if _, err := r.Next(); err != io.EOF {
			t.Fatalf("Next after the last block = %v, want io.EOF", err)
		}
	}
}

func TestIndex(t *testing.T) {
	r := open(t, fixture(t, "index.adb"))
	if r.Schema() != adb.SchemaIndex {
		t.Fatalf("schema = %#x", r.Schema())
	}
	if err := drain(r); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	// The tree outlives the reader.
	index := object(t, r.Root())
	if got := text(t, index.Field(indexDescription)); got != "adb test index" {
		t.Errorf("description = %q", got)
	}
	packages := array(t, index.Field(indexPackages))
	if packages.Len() != 1 || !packages.Item(1).IsNull() || !packages.Item(-1).IsNull() {
		t.Fatalf("index has %d packages", packages.Len())
	}
	info := object(t, packages.Item(0))
	if got := hex.EncodeToString(must[[]byte](t)(info.Field(infoHashes).Bytes())); got != "32c93eafb933f44261d7586a95f1dfd7401c90b5b2e5aa4b469e208cfa369cdc" {
		t.Errorf("hash = %s", got)
	}
	if got := number(t, info.Field(infoFileSize)); got != uint64(len(fixture(t, "package-none.apk"))) {
		t.Errorf("file size = %d", got)
	}
	depends := array(t, info.Field(infoDepends))
	if depends.Len() != 2 {
		t.Fatalf("index has %d dependencies", depends.Len())
	}
	if dep := object(t, depends.Item(0)); text(t, dep.Field(depName)) != "busybox" || !dep.Field(depVersion).IsNull() {
		t.Error("first dependency does not match")
	}
	// apk-tools encodes >= as equal (1) plus greater (4).
	if dep := object(t, depends.Item(1)); text(t, dep.Field(depName)) != "so:libc.musl" || text(t, dep.Field(depVersion)) != "1.2" || number(t, dep.Field(depMatch)) != 5 {
		t.Error("second dependency does not match")
	}
}

func word(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// block encodes a block with its padding.
func block(blockType uint32, payload []byte) []byte {
	b := append(word(blockType<<30|uint32(len(payload)+4)), payload...)
	return append(b, make([]byte, -len(b)&7)...)
}

// extBlock encodes a block with the 16-byte header.
func extBlock(blockType uint32, size uint64, payload []byte) []byte {
	b := append(word(3<<30|blockType), 0, 0, 0, 0)
	b = append(binary.LittleEndian.AppendUint64(b, size), payload...)
	return append(b, make([]byte, -len(b)&7)...)
}

// tree encodes an ADB block payload with nodes starting at offset 8.
func tree(root uint32, nodes ...[]byte) []byte {
	return append(append(make([]byte, 4), word(root)...), bytes.Join(nodes, nil)...)
}

func file(blocks ...[]byte) []byte {
	return append([]byte("ADB.pckg"), bytes.Join(blocks, nil)...)
}

func TestExtendedBlocks(t *testing.T) {
	payload := tree(0x10000007)
	r := open(t, file(extBlock(0, 24, payload), extBlock(1, 19, []byte("sig")), extBlock(2, 20, []byte("data"))))
	if got := number(t, r.Root()); got != 7 {
		t.Errorf("root = %d", got)
	}
	for _, want := range []string{"sig", "data"} {
		block := must[adb.Block](t)(r.Next())
		if got := must[[]byte](t)(io.ReadAll(r)); string(got) != want || block.Size != int64(len(want)) {
			t.Errorf("block = %+v %q, want %q", block, got, want)
		}
	}
	if _, err := r.Next(); err != io.EOF {
		t.Errorf("Next = %v, want io.EOF", err)
	}
}

func TestMalformed(t *testing.T) {
	root := block(0, tree(0))
	newer := tree(0)
	newer[0] = 1
	for name, data := range map[string][]byte{
		"empty":                      nil,
		"short magic":                []byte("ADB"),
		"not ADB":                    []byte("PK\x03\x04"),
		"unknown compression":        []byte("ADBx"),
		"short compression":          []byte("ADBc\x01"),
		"unsupported algorithm":      []byte("ADBc\x03\x00"),
		"compression inside itself":  append([]byte("ADBc\x00\x01"), "ADBdpckg"...),
		"no schema":                  []byte("ADB.pck"),
		"no blocks":                  file(),
		"short block header":         file([]byte{0, 0}),
		"short extended header":      file(extBlock(0, 24, nil)[:12]),
		"signature first":            file(block(1, tree(0))),
		"data first":                 file(block(2, tree(0))),
		"block smaller than header":  file(word(3)),
		"data smaller than header":   file(root, word(2<<30)),
		"extended data below header": file(root, extBlock(2, 8, nil)),
		"extended below header":      file(extBlock(0, 15, tree(0))),
		"size over int64":            file(extBlock(0, 1<<63, tree(0))),
		"tree without a header":      file(block(0, make([]byte, 7))),
		"newer version":              file(block(0, newer)),
		"second ADB block":           file(root, root),
		"extended ADB block":         file(root, extBlock(0, 24, tree(0))),
		"nested extended type":       file(root, extBlock(3, 24, tree(0))),
		"unknown extended type":      file(root, extBlock(1<<20, 24, tree(0))),
		"signature after data":       file(root, block(2, []byte("data")), block(1, []byte("sig"))),
		"largest block size":         file(root, extBlock(2, 1<<63-1, []byte("data"))),
	} {
		t.Run(name, func(t *testing.T) {
			r, err := adb.NewReader(bytes.NewReader(data), adb.Options{})
			if err == nil {
				err = drain(r)
			}
			if !errors.Is(err, adb.ErrFormat) {
				t.Fatalf("err = %v, want ErrFormat", err)
			}
			if r != nil {
				if _, again := r.Next(); again != err {
					t.Errorf("second Next = %v, want the same error", again)
				}
				if _, again := r.Read(make([]byte, 1)); again != err {
					t.Errorf("Read = %v, want the same error", again)
				}
			}
		})
	}
}

// Only a file cut at the end of a block is complete.
func TestTruncated(t *testing.T) {
	data := fixture(t, "package-none.apk")
	ends := map[int]bool{}
	for at := 8; at < len(data); {
		size := int(binary.LittleEndian.Uint32(data[at:]) & (1<<30 - 1))
		at += (size + 7) &^ 7
		ends[at] = true
	}
	if len(ends) != 4 || !ends[len(data)] {
		t.Fatalf("fixture blocks end at %v", ends)
	}
	for size := range len(data) + 1 {
		r, err := adb.NewReader(bytes.NewReader(data[:size]), adb.Options{})
		if err == nil {
			err = drain(r)
		}
		if ends[size] {
			if err != nil {
				t.Errorf("%d bytes: %v", size, err)
			}
		} else if !errors.Is(err, adb.ErrFormat) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%d bytes: err = %v, want a truncation", size, err)
		}
	}

	for name, compressed := range map[string][]byte{
		"deflate": fixture(t, "package-deflate.apk"),
		"zstd":    zstdFile(t, data),
	} {
		for size := range len(compressed) - 1 {
			r, err := adb.NewReader(bytes.NewReader(compressed[:size]), adb.Options{})
			if err == nil {
				err = drain(r)
			}
			if !errors.Is(err, adb.ErrFormat) {
				t.Errorf("%s cut to %d of %d bytes: err = %v, want ErrFormat", name, size, len(compressed), err)
			}
		}
	}
}

func TestReadStopsAtTruncation(t *testing.T) {
	data := file(block(0, tree(0)), block(2, []byte("0123456789")))
	r := open(t, data[:len(data)-8])
	must[adb.Block](t)(r.Next())
	got, err := io.ReadAll(r)
	if string(got) != "0123" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
	if !errors.Is(err, adb.ErrFormat) {
		t.Fatalf("err = %v, want ErrFormat", err)
	}
}

func TestCorruptCompression(t *testing.T) {
	for name, tc := range map[string]struct {
		data    []byte
		corrupt int // a byte whose change breaks the compressed stream itself
	}{
		"deflate": {fixture(t, "package-deflate.apk"), 8},
		"zstd":    {zstdFile(t, fixture(t, "package-none.apk")), 20},
	} {
		for at := range tc.data {
			for _, mask := range []byte{0x01, 0x80, 0xff} {
				data := bytes.Clone(tc.data)
				data[at] ^= mask
				r, err := adb.NewReader(bytes.NewReader(data), adb.Options{})
				if err == nil {
					err = drain(r)
					_ = r.Close()
				}
				if at == tc.corrupt && mask == 0xff && !errors.Is(err, adb.ErrFormat) {
					t.Errorf("%s, byte %d: err = %v, want ErrFormat", name, at, err)
				}
				// Other changes can also alter content that is not checked here
				// or declare a size over the limit.
				if err != nil && !errors.Is(err, adb.ErrFormat) && !errors.Is(err, adb.ErrDecompressLimit) {
					t.Errorf("%s, byte %d ^ %#x: err = %v, want ErrFormat", name, at, mask, err)
				}
			}
		}
	}
}

func TestInputErrorIsKept(t *testing.T) {
	plain := fixture(t, "package-none.apk")
	for name, data := range map[string][]byte{
		"none":    plain,
		"deflate": fixture(t, "package-deflate.apk"),
		"zstd":    zstdFile(t, plain),
	} {
		// A dropped HTTP body fails with io.ErrUnexpectedEOF.
		for _, broken := range []error{errors.New("connection reset"), io.ErrUnexpectedEOF} {
			for size := range len(data) - 1 {
				r, err := adb.NewReader(io.MultiReader(bytes.NewReader(data[:size]), iotest.ErrReader(broken)), adb.Options{})
				if err == nil {
					err = drain(r)
					_ = r.Close()
				}
				if !errors.Is(err, broken) || errors.Is(err, adb.ErrFormat) {
					t.Errorf("%s, %d bytes: err = %v, want only %q", name, size, err, broken)
				}
			}
		}
	}
}

func TestDecompressLimit(t *testing.T) {
	plain := fixture(t, "package-none.apk")
	for name, data := range map[string][]byte{
		"none":    plain,
		"deflate": fixture(t, "package-deflate.apk"),
		"zstd":    zstdFile(t, plain),
	} {
		r := open(t, data)
		if err := drain(r); err != nil {
			t.Fatal(err)
		}
		size := int64(8)
		r = open(t, data)
		size += 704 // ADB block
		for {
			block, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			size += (block.Size + 4 + 7) &^ 7
		}
		for _, limit := range []int64{1, 8, 100, 711, size - 1, size} {
			r, err := adb.NewReader(bytes.NewReader(data), adb.Options{MaxDecompressedBytes: limit})
			if err == nil {
				err = drain(r)
			}
			if limit == size {
				if err != nil {
					t.Errorf("%s: limit %d, the exact size: %v", name, limit, err)
				}
			} else if !errors.Is(err, archives.ErrDecompressLimit) || !errors.Is(err, adb.ErrDecompressLimit) {
				t.Errorf("%s: limit %d: err = %v, want ErrDecompressLimit", name, limit, err)
			}
		}
	}

	// A declared size over the limit fails before the block is read.
	huge := file(extBlock(0, 1<<40, nil))
	if _, err := adb.NewReader(bytes.NewReader(huge), adb.Options{}); !errors.Is(err, adb.ErrDecompressLimit) {
		t.Errorf("1 TiB tree: err = %v, want ErrDecompressLimit", err)
	}
	if _, err := adb.NewReader(bytes.NewReader(plain), adb.Options{MaxDecompressedBytes: -1}); err == nil {
		t.Error("a negative limit was accepted")
	}
}

func TestTreeLimit(t *testing.T) {
	data := fixture(t, "package-deflate.apk")
	plain := fixture(t, "package-none.apk")
	size := int64(binary.LittleEndian.Uint32(plain[8:])) - 4 // without the block header
	for _, tc := range []struct {
		options adb.Options
		want    error
	}{
		{adb.Options{MaxTreeBytes: size}, nil},
		{adb.Options{MaxTreeBytes: size - 1}, adb.ErrDecompressLimit},
		{adb.Options{MaxTreeBytes: size, MaxDecompressedBytes: size}, adb.ErrDecompressLimit},
	} {
		r, err := adb.NewReader(bytes.NewReader(data), tc.options)
		if err == nil {
			err = drain(r)
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%+v: err = %v, want %v", tc.options, err, tc.want)
		}
	}

	// The declared size is rejected before the block is read.
	declared := file(extBlock(0, 1<<20, nil))
	if _, err := adb.NewReader(bytes.NewReader(declared), adb.Options{MaxTreeBytes: 1 << 10}); !errors.Is(err, adb.ErrDecompressLimit) {
		t.Errorf("1 MiB tree: err = %v, want ErrDecompressLimit", err)
	}
	if _, err := adb.NewReader(bytes.NewReader(data), adb.Options{MaxTreeBytes: -1}); err == nil {
		t.Error("a negative limit was accepted")
	}
}

func TestClosed(t *testing.T) {
	r := open(t, fixture(t, "package-deflate.apk"))
	for range 2 {
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Next(); err == nil || err == io.EOF {
		t.Errorf("Next after Close = %v", err)
	}
}

func TestValues(t *testing.T) {
	read := func(root uint32, nodes ...[]byte) adb.Value {
		return open(t, file(block(0, tree(root, nodes...)))).Root()
	}
	for _, tc := range []struct {
		name  string
		value adb.Value
		want  uint64
	}{
		{"null", read(0), 0},
		{"direct", read(0x1fffffff), 1<<28 - 1},
		{"32-bit", read(0x20000008, word(0xfedcba98)), 0xfedcba98},
		{"64-bit", read(0x30000008, word(1), word(0x80000000)), 1<<63 + 1},
	} {
		if got := number(t, tc.value); got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, got, tc.want)
		}
	}
	for name, value := range map[string]adb.Value{
		"8-bit length":  read(0x80000008, []byte("\x03abc")),
		"16-bit length": read(0x90000008, []byte("\x03\x00abc")),
		"32-bit length": read(0xa0000008, []byte("\x03\x00\x00\x00abc")),
	} {
		if got := text(t, value); got != "abc" {
			t.Errorf("%s = %q", name, got)
		}
	}
	null := read(0)
	if b, err := null.Bytes(); b != nil || err != nil {
		t.Errorf("null blob = %v, %v", b, err)
	}
	if !object(t, null).Field(1).IsNull() || array(t, null).Len() != 0 {
		t.Error("null object or array is not empty")
	}
	if a := array(t, read(0xd0000008, word(1))); a.Len() != 0 {
		t.Errorf("array with only its count has %d items", a.Len())
	}
	if a := array(t, read(0xd0000008, word(3), word(0x10000005), word(0x10000006))); a.Len() != 2 || number(t, a.Item(1)) != 6 {
		t.Error("array items do not match")
	}
}

func TestInvalidValues(t *testing.T) {
	readUint := func(v adb.Value) error { _, err := v.Uint(); return err }
	readBytes := func(v adb.Value) error { _, err := v.Bytes(); return err }
	readObject := func(v adb.Value) error { _, err := v.Object(); return err }
	readArray := func(v adb.Value) error { _, err := v.Array(); return err }
	for _, tc := range []struct {
		name string
		read func(adb.Value) error
		root uint32
		node []byte
	}{
		{"true as integer", readUint, 1, nil},
		{"false as blob", readBytes, 2, nil},
		{"unknown type", readUint, 0xf0000000, nil},
		{"blob as integer", readUint, 0x80000008, []byte{1, 1}},
		{"integer as blob", readBytes, 0x10000001, nil},
		{"blob as object", readObject, 0x80000008, word(1)},
		{"integer as array", readArray, 0x10000008, word(1)},
		{"32-bit integer cut", readUint, 0x20000008, []byte{1, 2, 3}},
		{"64-bit integer cut", readUint, 0x30000008, make([]byte, 7)},
		{"largest offset", readUint, 0x2fffffff, nil},
		{"blob length outside", readBytes, 0x80000008, nil},
		{"blob content outside", readBytes, 0x80000008, []byte("\x04abc")},
		{"32-bit blob outside", readBytes, 0xa0000008, word(0xffffffff)},
		{"object count outside", readObject, 0xe0000008, nil},
		{"object without slots", readObject, 0xe0000008, word(0)},
		{"object slots outside", readObject, 0xe0000008, append(word(3), word(0)...)},
		{"array of 2^32-1 slots", readArray, 0xd0000008, word(0xffffffff)},
	} {
		v := open(t, file(block(0, tree(tc.root, tc.node)))).Root()
		if err := tc.read(v); !errors.Is(err, adb.ErrFormat) {
			t.Errorf("%s: err = %v, want ErrFormat", tc.name, err)
		}
	}
}

func FuzzReader(f *testing.F) {
	for _, name := range []string{"package-none.apk", "package-deflate.apk", "index.adb"} {
		f.Add(fixture(f, name))
	}
	f.Add(zstdFile(f, fixture(f, "package-none.apk")))
	f.Fuzz(func(t *testing.T, data []byte) {
		const limit = 1 << 20
		r, err := adb.NewReader(bytes.NewReader(data), adb.Options{MaxDecompressedBytes: limit})
		if err != nil {
			return
		}
		defer func() { _ = r.Close() }()
		budget := 10_000
		visit(r.Root(), &budget, 0)
		var total int64
		for {
			if _, err := r.Next(); err != nil {
				break
			}
			n, _ := io.Copy(io.Discard, r)
			total += n
		}
		if total > limit {
			t.Fatalf("read %d bytes past a limit of %d", total, limit)
		}
	})
}

// visit reads v as every type, within a budget since a tree can be cyclic.
func visit(v adb.Value, budget *int, depth int) {
	if *budget--; *budget < 0 || depth > 100 {
		return
	}
	_, _ = v.Uint()
	_, _ = v.Bytes()
	if o, err := v.Object(); err == nil {
		for id := range 25 {
			if field := o.Field(id); !field.IsNull() {
				visit(field, budget, depth+1)
			}
		}
	}
	if a, err := v.Array(); err == nil {
		for i := range min(a.Len(), 100) {
			visit(a.Item(i), budget, depth+1)
		}
	}
}

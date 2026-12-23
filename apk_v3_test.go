package archives

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha1" //nolint:gosec // a hash length apk-tools accepts
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/git-pkgs/archives/adb"
	"github.com/klauspost/compress/zstd"
)

// apkV3Fixture reads a signed package built by adb/testdata/generate.sh.
func apkV3Fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("adb", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAPKv3(t *testing.T) {
	var numbers strings.Builder
	for i := range 200 {
		fmt.Fprintln(&numbers, i+1)
	}
	want := []struct {
		path    string
		mode    fs.FileMode
		content string
	}{
		{"usr/", fs.ModeDir | 0o755, ""},
		{"usr/share/", fs.ModeDir | 0o755, ""},
		{"usr/share/adbtest/", fs.ModeDir | 0o755, ""},
		{"usr/share/adbtest/blank", 0o644, ""},
		{"usr/share/adbtest/hello.txt", 0o644, "hello from adb\n"},
		{"usr/share/adbtest/link", fs.ModeSymlink | 0o777, ""},
		{"usr/share/adbtest/numbers.txt", 0o644, numbers.String()},
		{"usr/share/adbtest/empty/", fs.ModeDir | 0o755, ""},
	}

	plain := apkV3Fixture(t, "package-none.apk")
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"none":    plain,
		"deflate": apkV3Fixture(t, "package-deflate.apk"),
		// Alpine's apk is built without zstd.
		"zstd": enc.EncodeAll(plain, []byte("ADBc\x02\x03")),
	} {
		for api, open := range map[string]func() (Reader, error){
			"Open":      func() (Reader, error) { return Open("adbtest-1.2.3-r4.apk", bytes.NewReader(data)) },
			"OpenBytes": func() (Reader, error) { return OpenBytes("adbtest-1.2.3-r4.apk", data) },
		} {
			t.Run(name+"/"+api, func(t *testing.T) {
				r, err := open()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = r.Close() }()
				files, err := r.List()
				if err != nil {
					t.Fatal(err)
				}
				if len(files) != len(want) {
					t.Fatalf("List = %d entries, want %d: %+v", len(files), len(want), files)
				}
				for i, w := range want {
					f := files[i]
					if f.Path != w.path || f.Name != filepath.Base(w.path) || fs.FileMode(f.Mode) != w.mode || !f.HasMode ||
						f.Size != int64(len(w.content)) || f.IsDir != w.mode.IsDir() {
						t.Errorf("entry %d = %+v, want %+v", i, f, w)
					}
					if f.IsDir {
						continue
					}
					if !f.ModTime.Equal(time.Unix(1704164645, 0)) {
						t.Errorf("%s was modified at %v", f.Path, f.ModTime)
					}
					if got := extractString(t, r, f.Path); got != w.content {
						t.Errorf("%s = %q, want %q", f.Path, got, w.content)
					}
				}
				dir, err := r.ListDir("usr/share/adbtest")
				if err != nil || len(dir) != 6 {
					t.Errorf("ListDir = %+v, %v", dir, err)
				}
				sum := sha256.Sum256(data)
				if got, err := r.Hash(SHA256); err != nil || got != fmt.Sprintf("%x", sum) {
					t.Errorf("Hash = %s, %v", got, err)
				}

				stream, err := OpenStream("adbtest-1.2.3-r4.apk", bytes.NewReader(data), StreamOptions{})
				if err != nil {
					t.Fatal(err)
				}
				assertStreamMatches(t, stream, r, files)
			})
		}
	}
}

func TestAPKv3Browser(t *testing.T) {
	data := apkV3Fixture(t, "package-deflate.apk")
	reopen := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	b, err := OpenBrowser("package.apk", bytes.NewReader(data), reopen, BrowseOptions{DetectRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	file, err := b.Extract("share/adbtest/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if got, err := io.ReadAll(file); err != nil || string(got) != "hello from adb\n" {
		t.Fatalf("content = %q, %v", got, err)
	}
}

func TestAPKv3IndexIsNotAnArchive(t *testing.T) {
	if _, err := OpenBytes("Packages.adb", apkV3Fixture(t, "index.adb")); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}

// adbBuilder encodes an ADB tree. Values are returned as tagged slots.
type adbBuilder struct{ tree []byte }

func newADBBuilder() *adbBuilder { return &adbBuilder{tree: make([]byte, 8)} }

func (b *adbBuilder) node(tag uint32, data []byte) uint32 {
	offset := len(b.tree)
	b.tree = append(b.tree, data...)
	b.tree = append(b.tree, make([]byte, -len(b.tree)&7)...)
	return tag<<28 | uint32(offset)
}

func (b *adbBuilder) uint(v uint64) uint32 {
	return b.node(0x3, binary.LittleEndian.AppendUint64(nil, v))
}

func (b *adbBuilder) blob(data string) uint32 {
	return b.node(0xa, append(binary.LittleEndian.AppendUint32(nil, uint32(len(data))), data...))
}

func (b *adbBuilder) object(fields ...uint32) uint32 {
	data := binary.LittleEndian.AppendUint32(nil, uint32(len(fields)+1))
	for _, field := range fields {
		data = binary.LittleEndian.AppendUint32(data, field)
	}
	return b.node(0xe, data)
}

func (b *adbBuilder) mode(bits uint64) uint32 { return b.object(b.uint(bits)) }

func (b *adbBuilder) dir(name string, files ...uint32) uint32 {
	return b.object(b.blob(name), b.mode(0o755), b.object(files...))
}

func (b *adbBuilder) file(name string, size uint64, hash []byte) uint32 {
	return b.object(b.blob(name), b.mode(0o644), b.uint(size), b.uint(1), b.blob(string(hash)))
}

// regular describes a file whose data block holds content.
func (b *adbBuilder) regular(name, content string) uint32 {
	sum := sha256.Sum256([]byte(content))
	return b.file(name, uint64(len(content)), sum[:])
}

// special describes a link or device. Its size and hash must be ignored.
func (b *adbBuilder) special(name string, mode uint64, fileType uint16, target string) uint32 {
	return b.object(b.blob(name), b.mode(mode), b.uint(5), b.uint(1), 0,
		b.blob(string(binary.LittleEndian.AppendUint16(nil, fileType))+target))
}

func (b *adbBuilder) build(paths []uint32, blocks ...[]byte) []byte {
	root := b.object(0, b.object(paths...))
	binary.LittleEndian.PutUint32(b.tree[4:], root)
	return append(append([]byte("ADB.pckg"), adbBlock(0, b.tree)...), bytes.Join(blocks, nil)...)
}

func adbBlock(blockType uint32, payload []byte) []byte {
	block := append(binary.LittleEndian.AppendUint32(nil, blockType<<30|uint32(len(payload)+4)), payload...)
	return append(block, make([]byte, -len(block)&7)...)
}

func dataBlock(path, file uint32, content string) []byte {
	header := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, path), file)
	return adbBlock(2, append(header, content...))
}

func TestAPKv3SpecialFiles(t *testing.T) {
	b := newADBBuilder()
	device := strings.Repeat("\x00", 8)
	noACL := b.object(b.blob("plain"), 0, 0, b.uint(1), b.blob(string(sha256.New().Sum(nil))))
	data := b.build([]uint32{
		b.dir("", b.regular("top", "at the root")),
		b.dir("bin",
			b.object(b.blob("setuid"), b.mode(0o7755), b.uint(1), b.uint(1), b.blob(string(sha1Sum("x")))),
			b.special("hard", 0o644, 0x8000, "bin/setuid"),
			b.special("hardroot", 0o644, 0x8000, "./top"),
			b.special("soft", 0o777, 0xa000, "./../top"),
			b.special("block", 0o600, 0x6000, device),
			b.special("char", 0o600, 0x2000, device),
			b.special("fifo", 0o600, 0x1000, device),
			noACL,
		),
	}, dataBlock(1, 1, "at the root"), dataBlock(2, 1, "x"))

	stream, err := OpenStreamBytes("package.apk", data, StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for _, want := range []struct {
		path     string
		mode     fs.FileMode
		size     int64
		linkname string
		hardlink bool
	}{
		{"top", 0o644, 11, "", false},
		{"bin/", fs.ModeDir | 0o755, 0, "", false},
		{"bin/setuid", fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky | 0o755, 1, "", false},
		{"bin/hard", fs.ModeIrregular | 0o644, 0, "bin/setuid", true},
		{"bin/hardroot", fs.ModeIrregular | 0o644, 0, "top", true},
		{"bin/soft", fs.ModeSymlink | 0o777, 0, "./../top", false},
		{"bin/block", fs.ModeDevice | 0o600, 0, "", false},
		{"bin/char", fs.ModeDevice | fs.ModeCharDevice | 0o600, 0, "", false},
		{"bin/fifo", fs.ModeNamedPipe | 0o600, 0, "", false},
		{"bin/plain", 0, 0, "", false},
	} {
		entry, err := stream.Next()
		if err != nil {
			t.Fatal(err)
		}
		if entry.Path != want.path || fs.FileMode(entry.Mode) != want.mode || entry.Size != want.size ||
			entry.Linkname != want.linkname || entry.IsHardlink != want.hardlink || entry.HasMode != (want.path != "bin/plain") {
			t.Errorf("entry = %+v, want %+v", entry, want)
		}
	}
	if _, err := stream.Next(); err != io.EOF {
		t.Fatalf("Next = %v, want io.EOF", err)
	}
}

func sha1Sum(content string) []byte {
	sum := sha1.Sum([]byte(content)) //nolint:gosec // see the import
	return sum[:]
}

func TestAPKv3SHA512(t *testing.T) {
	b := newADBBuilder()
	sum := sha512.Sum512([]byte("abc"))
	r, err := OpenBytes("package.apk", b.build([]uint32{b.dir("", b.file("a", 3, sum[:]))}, dataBlock(1, 1, "abc")))
	if err != nil {
		t.Fatal(err)
	}
	if got := extractString(t, r, "a"); got != "abc" {
		t.Fatalf("content = %q", got)
	}
}

func TestAPKv3Malformed(t *testing.T) {
	dirNamed := func(name string) func(*adbBuilder) []byte {
		return func(b *adbBuilder) []byte { return b.build([]uint32{b.dir(name)}) }
	}
	fileNamed := func(name string) func(*adbBuilder) []byte {
		return func(b *adbBuilder) []byte { return b.build([]uint32{b.dir("a", b.regular(name, ""))}) }
	}
	target := func(target string) func(*adbBuilder) []byte {
		return func(b *adbBuilder) []byte {
			return b.build([]uint32{b.dir("", b.object(b.blob("a"), 0, 0, 0, 0, b.blob(target)))})
		}
	}
	oneFile := func(blocks ...[]byte) func(*adbBuilder) []byte {
		return func(b *adbBuilder) []byte { return b.build([]uint32{b.dir("", b.regular("a", "abc"))}, blocks...) }
	}
	hashed := func(size uint64, hash []byte, blocks ...[]byte) func(*adbBuilder) []byte {
		return func(b *adbBuilder) []byte { return b.build([]uint32{b.dir("", b.file("a", size, hash))}, blocks...) }
	}
	empty := sha256.Sum256(nil)
	for name, build := range map[string]func(*adbBuilder) []byte{
		"absolute directory":         dirNamed("/etc"),
		"parent directory":           dirNamed("../etc"),
		"nested parent directory":    dirNamed("usr/../../etc"),
		"current directory":          dirNamed("./etc"),
		"empty directory element":    dirNamed("usr//etc"),
		"control byte in directory":  dirNamed("us\x00r"),
		"long directory":             dirNamed(strings.Repeat("a/", 2048) + "a"),
		"empty file name":            fileNamed(""),
		"parent as file name":        fileNamed(".."),
		"slash in file name":         fileNamed("b/c"),
		"delete byte in file name":   fileNamed("b\x7f"),
		"long path":                  fileNamed(strings.Repeat("b", 4094)),
		"short target":               target("\x00"),
		"unknown target type":        target("\x00\x40dir"),
		"long target":                target("\x00\xa0" + strings.Repeat("a", 4096)),
		"short device number":        target("\x00\x60\x00\x00"),
		"missing data block":         oneFile(),
		"wrong path index":           oneFile(dataBlock(2, 1, "abc")),
		"wrong file index":           oneFile(dataBlock(1, 2, "abc")),
		"short data":                 oneFile(dataBlock(1, 1, "ab")),
		"long data":                  oneFile(dataBlock(1, 1, "abcd")),
		"data without a header":      oneFile(adbBlock(2, []byte("abc"))),
		"wrong content":              oneFile(dataBlock(1, 1, "abd")),
		"extra data block":           oneFile(dataBlock(1, 1, "abc"), dataBlock(1, 1, "abc")),
		"data for an empty file":     hashed(0, empty[:], dataBlock(1, 1, "")),
		"empty file with wrong hash": hashed(0, make([]byte, 32)),
		"no hash":                    hashed(3, nil, dataBlock(1, 1, "abc")),
		"unknown hash length":        hashed(3, make([]byte, 16), dataBlock(1, 1, "abc")),
		"size over int64":            hashed(1<<64-5, empty[:], adbBlock(2, []byte("abc"))),
		"directory is not an object": func(b *adbBuilder) []byte {
			return b.build([]uint32{b.blob("a")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			data := build(newADBBuilder())
			if _, err := OpenBytes("package.apk", data); !errors.Is(err, adb.ErrFormat) {
				t.Errorf("OpenBytes: err = %v, want ErrFormat", err)
			}
			// Skipped content is checked too.
			stream, err := OpenStreamBytes("package.apk", data, StreamOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			for err == nil {
				_, err = stream.Next()
			}
			if !errors.Is(err, adb.ErrFormat) {
				t.Errorf("Next: err = %v, want ErrFormat", err)
			}
		})
	}
}

func TestAPKv3Truncated(t *testing.T) {
	data := apkV3Fixture(t, "package-none.apk")
	for size := adbMinPrefix; size < len(data); size++ {
		if _, err := OpenBytes("package.apk", data[:size]); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%d bytes: err = %v, want unexpected EOF", size, err)
		}
	}
}

// adbMinPrefix is the shortest content detected as ADB.
const adbMinPrefix = 4

func TestAPKv3Limits(t *testing.T) {
	plain := apkV3Fixture(t, "package-none.apk")
	setLimit := func(t *testing.T, limit int64) {
		old := maxDecompressedSize
		maxDecompressedSize = limit
		t.Cleanup(func() { maxDecompressedSize = old })
	}
	t.Run("whole package", func(t *testing.T) {
		data := apkV3Fixture(t, "package-deflate.apk")
		setLimit(t, int64(len(plain)))
		if _, err := OpenBytes("package.apk", data); err != nil {
			t.Errorf("at the exact size: %v", err)
		}
		setLimit(t, int64(len(plain)-1))
		if _, err := OpenBytes("package.apk", data); !errors.Is(err, ErrDecompressLimit) {
			t.Errorf("err = %v, want ErrDecompressLimit", err)
		}
	})
	for name, tc := range map[string]struct {
		options StreamOptions
		want    error
	}{
		"entry":   {StreamOptions{MaxEntryBytes: 100}, ErrEntrySizeLimit},
		"entries": {StreamOptions{MaxEntries: 7}, ErrEntryLimit},
		"input":   {StreamOptions{MaxInputBytes: 1000}, ErrInputLimit},
	} {
		stream, err := OpenStream("package.apk", bytes.NewReader(plain), tc.options)
		if err != nil {
			t.Fatal(err)
		}
		for err == nil {
			_, err = stream.Next()
		}
		_ = stream.Close()
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

func TestAPKv3TreeLimit(t *testing.T) {
	// A null root is a valid empty package, so only the limit rejects these.
	for size, want := range map[int]error{apkMaxTree: nil, apkMaxTree + 1: ErrDecompressLimit} {
		var data bytes.Buffer
		data.WriteString("ADBd")
		w, err := flate.NewWriter(&data, flate.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("ADB.pckg"))
		_, _ = w.Write(adbBlock(0, make([]byte, size)))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		stream, err := OpenStream("package.apk", &data, StreamOptions{})
		if !errors.Is(err, want) {
			t.Errorf("tree of %d bytes: err = %v, want %v", size, err, want)
		}
		if err == nil {
			_ = stream.Close()
		}
	}
}

// Directories that return no entry must not keep Next from noticing.
func TestAPKv3CanceledInDirectories(t *testing.T) {
	b := newADBBuilder()
	root := b.dir("")
	ctx, cancel := context.WithCancel(t.Context())
	s, err := newAPKStream(ctx, bytes.NewReader(b.build([]uint32{root, root, root})), StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	cancel()
	if _, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestAPKv3Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := OpenStreamContext(ctx, "package.apk", bytes.NewReader(apkV3Fixture(t, "package-none.apk")), StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if _, err := stream.Next(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := stream.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

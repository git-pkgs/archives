package archives

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

func debTar(t *testing.T, compression string, entries [][2]string) []byte {
	t.Helper()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	for _, e := range entries {
		if strings.HasSuffix(e[0], "/") {
			if err := tw.WriteHeader(&tar.Header{Name: e[0], Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeTarFile(t, tw, e[0], e[1], 0o644)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var w io.WriteCloser
	var err error
	switch compression {
	case "":
		return tarBuf.Bytes()
	case "gz":
		w = gzip.NewWriter(&out)
	case "xz":
		w, err = xz.NewWriter(&out)
	case "zst":
		w, err = zstd.NewWriter(&out)
	default:
		t.Fatalf("unknown compression %q", compression)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(tarBuf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func arMemberBytes(name string, data []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", name+"/", 0, 0, 0, "100644", len(data))
	b.Write(data)
	if len(data)%2 == 1 {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func arArchive(members ...[]byte) []byte {
	return append([]byte(arMagic), bytes.Join(members, nil)...)
}

var (
	debDataFiles = [][2]string{
		{"./", ""},
		{"./usr/", ""},
		{"./usr/bin/", ""},
		{"./usr/bin/hello", "#!/bin/sh\necho hello\n"},
		{"./usr/share/doc/hello/copyright", "MIT"},
	}
	debControlFiles = [][2]string{
		{"./", ""},
		{"./control", "Package: hello\nVersion: 1.0\n"},
		{"./md5sums", "d41d8cd98f00b204e9800998ecf8427e  usr/bin/hello\n"},
	}
)

func createTestDeb(t *testing.T, compression string) []byte {
	t.Helper()
	ext := ""
	if compression != "" {
		ext = "." + compression
	}
	return arArchive(
		arMemberBytes("debian-binary", []byte("2.0\n")),
		arMemberBytes("control.tar"+ext, debTar(t, compression, debControlFiles)),
		arMemberBytes("data.tar"+ext, debTar(t, compression, debDataFiles)),
	)
}

func TestOpenDeb(t *testing.T) {
	for _, compression := range []string{"", "gz", "xz", "zst"} {
		t.Run("compression "+compression, func(t *testing.T) {
			raw := createTestDeb(t, compression)
			r, err := OpenBytes("hello_1.0_amd64.deb", raw)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()

			files, err := r.List()
			if err != nil {
				t.Fatal(err)
			}
			var paths []string
			for _, f := range files {
				paths = append(paths, f.Path)
			}
			slices.Sort(paths)
			want := []string{
				"DEBIAN/control", "DEBIAN/md5sums",
				"usr/", "usr/bin/", "usr/bin/hello", "usr/share/doc/hello/copyright",
			}
			if !slices.Equal(paths, want) {
				t.Errorf("paths = %q, want %q", paths, want)
			}
			for _, f := range files {
				if f.Name == "" || f.Name != extractName(f.Path) {
					t.Errorf("%q has name %q", f.Path, f.Name)
				}
			}

			fsys, err := NewFS(r)
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string]string{
				"DEBIAN/control": "Package: hello\nVersion: 1.0\n",
				"usr/bin/hello":  "#!/bin/sh\necho hello\n",
			} {
				got, err := fs.ReadFile(fsys, path)
				if err != nil || string(got) != content {
					t.Errorf("ReadFile(%s) = %q, %v", path, got, err)
				}
			}

			sum := sha256.Sum256(raw)
			if got, err := r.Hash("sha256"); err != nil || got != hex.EncodeToString(sum[:]) {
				t.Errorf("Hash = %q, %v; want the digest of the outer .deb", got, err)
			}
		})
	}
}

func TestOpenDebControlOverridesDataCollision(t *testing.T) {
	data := debTar(t, "gz", [][2]string{{"./DEBIAN/control", "Package: fake\n"}, {"./usr/bin/hello", "hi\n"}})
	control := debTar(t, "gz", [][2]string{{"./control", "Package: real\n"}})
	raw := arArchive(
		arMemberBytes("debian-binary", []byte("2.0\n")),
		arMemberBytes("control.tar.gz", control),
		arMemberBytes("data.tar.gz", data),
	)
	r, err := OpenBytes("x_1.0_all.deb", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	rc, err := r.Extract("DEBIAN/control")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != "Package: real\n" {
		t.Errorf("DEBIAN/control = %q, %v; want the control tarball's file, as dpkg-deb -R extracts it", got, err)
	}
}

func TestOpenDebBuiltByDpkgDeb(t *testing.T) {
	data, err := os.ReadFile("testdata/debtest_1.2.3-4_all.deb")
	if err != nil {
		t.Fatal(err)
	}
	// dpkg-deb writes member names without the trailing slash the other tests use.
	if !bytes.HasPrefix(data[len(arMagic):], []byte("debian-binary ")) {
		t.Fatalf("fixture has an unexpected first member: %q", data[len(arMagic):len(arMagic)+16])
	}
	var numbers strings.Builder
	for i := range 1000 {
		fmt.Fprintln(&numbers, i+1)
	}
	want := map[string]struct {
		mode    fs.FileMode
		content string // not compared for directories and the symlink
	}{
		"DEBIAN/control":                {0o644, "Package: debtest\nVersion: 1.2.3-4\nArchitecture: all\nMaintainer: Test <test@example.com>\nDescription: deb reader fixture\n A package for testing the deb reader.\n"},
		"DEBIAN/postinst":               {0o755, "#!/bin/sh\nexit 0\n"},
		"usr/":                          {fs.ModeDir | 0o755, ""},
		"usr/share/":                    {fs.ModeDir | 0o755, ""},
		"usr/share/debtest/":            {fs.ModeDir | 0o755, ""},
		"usr/share/debtest/empty/":      {fs.ModeDir | 0o755, ""},
		"usr/share/debtest/hello.txt":   {0o644, "hello from deb\n"},
		"usr/share/debtest/link":        {fs.ModeSymlink | 0o777, ""},
		"usr/share/debtest/numbers.txt": {0o644, numbers.String()},
	}
	built := time.Unix(1704164645, 0)

	for name, open := range map[string]func() (Reader, error){
		"Open":      func() (Reader, error) { return Open("debtest_1.2.3-4_all.deb", bytes.NewReader(data)) },
		"OpenBytes": func() (Reader, error) { return OpenBytes("debtest_1.2.3-4_all.deb", data) },
	} {
		t.Run(name, func(t *testing.T) {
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
			for _, f := range files {
				w, ok := want[f.Path]
				if !ok {
					t.Errorf("unexpected entry %q", f.Path)
					continue
				}
				if fs.FileMode(f.Mode) != w.mode || f.IsDir != w.mode.IsDir() || !f.ModTime.Equal(built) {
					t.Errorf("%s = mode %v dir %v mtime %v, want mode %v mtime %v", f.Path, fs.FileMode(f.Mode), f.IsDir, f.ModTime, w.mode, built)
				}
				if f.IsDir || w.mode&fs.ModeSymlink != 0 {
					continue
				}
				rc, err := r.Extract(f.Path)
				if err != nil {
					t.Errorf("Extract(%s): %v", f.Path, err)
					continue
				}
				got, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil || string(got) != w.content {
					t.Errorf("%s = %q, %v", f.Path, got, err)
				}
			}
			sum := sha256.Sum256(data)
			if got, err := r.Hash("sha256"); err != nil || got != hex.EncodeToString(sum[:]) {
				t.Errorf("Hash = %q, %v; want the digest of the outer .deb", got, err)
			}
		})
	}
}

func TestOpenDebListDir(t *testing.T) {
	r, err := OpenBytes("hello.udeb", createTestDeb(t, "gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	top, err := r.ListDir("")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range top {
		names = append(names, f.Path)
	}
	slices.Sort(names)
	if want := []string{"DEBIAN/", "usr/"}; !slices.Equal(names, want) {
		t.Errorf("top level = %q, want %q", names, want)
	}
	control, err := r.ListDir("DEBIAN")
	if err != nil || len(control) != 2 {
		t.Errorf("ListDir(DEBIAN) = %v, %v", control, err)
	}
}

func TestOpenDebRejectsMalformedPackages(t *testing.T) {
	control := debTar(t, "gz", debControlFiles)
	data := debTar(t, "gz", debDataFiles)
	binary := arMemberBytes("debian-binary", []byte("2.0\n"))
	good := createTestDeb(t, "gz")

	for name, raw := range map[string][]byte{
		"not ar":                    []byte("PK\x03\x04 not an ar archive at all"),
		"no members":                []byte(arMagic),
		"debian-binary not first":   arArchive(arMemberBytes("control.tar.gz", control), binary, arMemberBytes("data.tar.gz", data)),
		"unsupported format 3.0":    arArchive(arMemberBytes("debian-binary", []byte("3.0\n")), arMemberBytes("control.tar.gz", control), arMemberBytes("data.tar.gz", data)),
		"missing control":           arArchive(binary, arMemberBytes("data.tar.gz", data)),
		"missing data":              arArchive(binary, arMemberBytes("control.tar.gz", control)),
		"unsupported compression":   arArchive(binary, arMemberBytes("control.tar.gz", control), arMemberBytes("data.tar.lz4", data)),
		"truncated header":          good[:len(arMagic)+30],
		"truncated member":          good[:len(good)-10],
		"long GNU name":             arArchive(binary, arMemberBytes("/12", control), arMemberBytes("data.tar.gz", data)),
		"corrupt compressed member": arArchive(binary, arMemberBytes("control.tar.gz", []byte("not gzip")), arMemberBytes("data.tar.gz", data)),
	} {
		t.Run(name, func(t *testing.T) {
			if r, err := OpenBytes("x.deb", raw); err == nil {
				_ = r.Close()
				t.Fatal("want an error")
			}
		})
	}

	t.Run("bad header terminator", func(t *testing.T) {
		bad := bytes.Clone(good)
		i := len(arMagic) + 58
		bad[i], bad[i+1] = 'X', 'X'
		if _, err := OpenBytes("x.deb", bad); err == nil {
			t.Fatal("want an error")
		}
	})
	t.Run("non-numeric size", func(t *testing.T) {
		bad := bytes.Clone(good)
		copy(bad[len(arMagic)+48:], "abcdefghij")
		if _, err := OpenBytes("x.deb", bad); err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestOpenDebHonoursTheDecompressionLimit(t *testing.T) {
	raw := createTestDeb(t, "gz")
	old := maxDecompressedSize
	maxDecompressedSize = 40
	t.Cleanup(func() { maxDecompressedSize = old })
	_, err := OpenBytes("x.deb", raw)
	if !errors.Is(err, ErrDecompressLimit) {
		t.Fatalf("err = %v, want ErrDecompressLimit", err)
	}
}

func TestOpenDebPadsOddSizedMembers(t *testing.T) {
	// "2.0\n" is even; a "2.0" binary member of odd size is padded in the archive.
	raw := arArchive(
		arMemberBytes("debian-binary", []byte("2.0")),
		arMemberBytes("control.tar.gz", debTar(t, "gz", debControlFiles)),
		arMemberBytes("data.tar.gz", debTar(t, "gz", debDataFiles)),
	)
	r, err := OpenBytes("x.deb", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if rc, err := r.Extract("usr/bin/hello"); err != nil {
		t.Fatal(err)
	} else {
		_ = rc.Close()
	}
}

func TestStreamingDebIsReportedAsUnsupported(t *testing.T) {
	_, err := OpenStreamBytes("hello.deb", createTestDeb(t, "gz"), StreamOptions{})
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("err = %v, want errors.ErrUnsupported", err)
	}
}

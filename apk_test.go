package archives

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/gzip"
)

func apkV2Fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/alpine-v2.apk")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAPKv2(t *testing.T) {
	data := apkV2Fixture(t)
	var numbers strings.Builder
	for i := range 1000 {
		fmt.Fprintln(&numbers, i+1)
	}
	want := []struct {
		path    string
		mode    fs.FileMode
		size    int64
		content string // not compared for the signature and .PKGINFO
	}{
		{".SIGN.RSA.test.rsa.pub", 0o644, 256, ""},
		{".PKGINFO", 0o644, 387, ""},
		{".post-install", 0o755, 17, "#!/bin/sh\nexit 0\n"},
		{"usr/", fs.ModeDir | 0o755, 0, ""},
		{"usr/share/", fs.ModeDir | 0o755, 0, ""},
		{"usr/share/apktest/", fs.ModeDir | 0o755, 0, ""},
		{"usr/share/apktest/empty/", fs.ModeDir | 0o755, 0, ""},
		{"usr/share/apktest/hello.txt", 0o644, 18, "hello from apk v2\n"},
		{"usr/share/apktest/link", fs.ModeSymlink | 0o777, 0, ""},
		{"usr/share/apktest/numbers.txt", 0o644, 3893, numbers.String()},
	}
	built := time.Unix(1704164645, 0)

	for name, open := range map[string]func() (Reader, error){
		"Open":      func() (Reader, error) { return Open("apktest-1.2.3-r4.apk", bytes.NewReader(data)) },
		"OpenBytes": func() (Reader, error) { return OpenBytes("apktest-1.2.3-r4.apk", data) },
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
			for i, w := range want {
				f := files[i]
				if f.Path != w.path || fs.FileMode(f.Mode) != w.mode || f.Size != w.size || f.IsDir != w.mode.IsDir() || !f.ModTime.Equal(built) {
					t.Errorf("entry %d = %+v, want %+v", i, f, w)
				}
				if f.IsDir {
					continue
				}
				content := extractString(t, r, f.Path)
				if int64(len(content)) != w.size {
					t.Errorf("%s has %d bytes, want %d", f.Path, len(content), w.size)
				}
				if w.content != "" && content != w.content {
					t.Errorf("%s = %q, want %q", f.Path, content, w.content)
				}
			}
			info := extractString(t, r, ".PKGINFO")
			for _, line := range []string{"pkgname = apktest", "pkgver = 1.2.3-r4", "depend = busybox"} {
				if !strings.Contains(info, "\n"+line+"\n") {
					t.Errorf(".PKGINFO has no line %q:\n%s", line, info)
				}
			}
		})
	}

	t.Run("stream", func(t *testing.T) {
		r, err := OpenBytes("package.apk", data)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		files, err := r.List()
		if err != nil {
			t.Fatal(err)
		}
		stream, err := OpenStream("package.apk", bytes.NewReader(data), StreamOptions{})
		if err != nil {
			t.Fatal(err)
		}
		assertStreamMatches(t, stream, r, files)
	})
}

func extractString(t *testing.T, r Reader, path string) string {
	t.Helper()
	body, err := r.Extract(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAPKv2Truncated(t *testing.T) {
	data := apkV2Fixture(t)
	ends := gzipMemberEnds(t, data)
	if len(ends) != 3 {
		t.Fatalf("fixture has %d gzip members, want signature, control and data", len(ends))
	}
	start := 0
	for i, end := range ends {
		for _, cut := range []int{start + 5, (start + end) / 2} {
			if _, err := OpenBytes("package.apk", data[:cut]); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("member %d cut at byte %d: err = %v, want unexpected EOF", i, cut, err)
			}
		}
		if i > 0 {
			corrupt := bytes.Clone(data)
			corrupt[start] = 0
			if _, err := OpenBytes("package.apk", corrupt); !errors.Is(err, gzip.ErrHeader) {
				t.Errorf("member %d with a bad header: err = %v, want gzip header error", i, err)
			}
		}
		start = end
	}

	stream, err := OpenStream("package.apk", bytes.NewReader(data), StreamOptions{})
	for err == nil {
		_, err = stream.Next()
	}
	if err != io.EOF {
		t.Errorf("whole package with unread bodies: err = %v, want EOF", err)
	}

	for i, end := range ends[:2] {
		for name, open := range map[string]func() error{
			"Open": func() error {
				_, err := Open("package.apk", bytes.NewReader(data[:end]))
				return err
			},
			"OpenBytes": func() error {
				_, err := OpenBytes("package.apk", data[:end])
				return err
			},
			"OpenStream": func() error {
				stream, err := OpenStream("package.apk", bytes.NewReader(data[:end]), StreamOptions{})
				for err == nil {
					_, err = stream.Next()
				}
				return err
			},
		} {
			if err := open(); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%s cut after member %d: err = %v, want unexpected EOF", name, i, err)
			}
		}
	}
}

// A PAX extension record is as long as the end-of-archive marker.
func TestAPKv2EndsInExtensionHeader(t *testing.T) {
	var entry, extension bytes.Buffer
	tw := tar.NewWriter(&entry)
	if err := tw.WriteHeader(&tar.Header{Name: ".PKGINFO", Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	tw = tar.NewWriter(&extension)
	if err := tw.WriteHeader(&tar.Header{Name: "file", Mode: 0o644, PAXRecords: map[string]string{"comment": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}

	var data bytes.Buffer
	zw := gzip.NewWriter(&data)
	for _, part := range [][]byte{entry.Bytes(), extension.Bytes()[:1024]} {
		if _, err := zw.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBytes("package.apk", data.Bytes()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want unexpected EOF", err)
	}
}

// gzipMemberEnds returns the offset after each gzip member.
func gzipMemberEnds(t *testing.T, data []byte) []int {
	t.Helper()
	in := bytes.NewReader(data) // an io.ByteReader, so gzip does not read ahead
	zr, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	var ends []int
	for {
		zr.Multistream(false)
		if _, err := io.Copy(io.Discard, zr); err != nil {
			t.Fatal(err)
		}
		ends = append(ends, len(data)-in.Len())
		if err := zr.Reset(in); err == io.EOF {
			return ends
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

// The limit covers the package, not each gzip member.
func TestAPKv2DecompressLimit(t *testing.T) {
	data := apkV2Fixture(t)
	const total = 256 + 387 + 17 + 18 + 3893
	oldMax := maxDecompressedSize
	t.Cleanup(func() { maxDecompressedSize = oldMax })

	maxDecompressedSize = total
	r, err := OpenBytes("package.apk", data)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	maxDecompressedSize = total - 1
	if _, err := OpenBytes("package.apk", data); !errors.Is(err, ErrDecompressLimit) {
		t.Fatalf("err = %v, want ErrDecompressLimit", err)
	}
}

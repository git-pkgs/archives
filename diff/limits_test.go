package diff

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/git-pkgs/archives"
)

func openTarGz(t *testing.T, files map[string]string) archives.Reader {
	t.Helper()
	r, err := archives.Open("pkg.tar.gz", bytes.NewReader(createTestArchiveWithFiles(files)))
	if err != nil {
		t.Fatalf("opening archive: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// openZipOfZeros opens a zip holding one file of size zero bytes, which
// compresses to a few KiB.
func openZipOfZeros(t *testing.T, name string, size int) archives.Reader {
	t.Helper()
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := archives.Open("pkg.zip", bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("opening zip: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestCompareWithOptionsLimits(t *testing.T) {
	small := map[string]string{"a.txt": "a\n"}
	for _, tc := range []struct {
		name       string
		oldR, newR func(t *testing.T) archives.Reader
		opts       Options
		want       error
	}{
		{
			name: "compressed entry over entry limit",
			oldR: func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			newR: func(t *testing.T) archives.Reader { return openZipOfZeros(t, "a.txt", 1<<20) },
			opts: Options{MaxEntryBytes: 64 << 10},
			want: archives.ErrEntrySizeLimit,
		},
		{
			name: "files over expanded limit",
			oldR: func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			newR: func(t *testing.T) archives.Reader {
				return openTarGz(t, map[string]string{"a.txt": strings.Repeat("x", 600), "b.txt": strings.Repeat("y", 600)})
			},
			opts: Options{MaxEntryBytes: 1000, MaxExpandedBytes: 1000},
			want: archives.ErrDecompressLimit,
		},
		{
			name: "too many files",
			oldR: func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			newR: func(t *testing.T) archives.Reader {
				return openTarGz(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n"})
			},
			opts: Options{MaxEntries: 2},
			want: archives.ErrEntryLimit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := CompareWithOptions(tc.oldR(t), tc.newR(t), tc.opts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("CompareWithOptions = %v, %v, want an error wrapping %v", result, err, tc.want)
			}
		})
	}
}

func TestCompareWithOptionsWithinLimits(t *testing.T) {
	oldR := openTarGz(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	newR := openTarGz(t, map[string]string{"a.txt": "a\nchanged\n", "b.txt": "b\n"})
	result, err := CompareWithOptions(oldR, newR, Options{MaxEntryBytes: 64, MaxExpandedBytes: 64, MaxEntries: 2})
	if err != nil {
		t.Fatalf("CompareWithOptions: %v", err)
	}
	if result.FilesChanged != 1 || result.TotalAdded != 1 {
		t.Errorf("result = %+v, want one changed file with one added line", result)
	}
}

func TestOptionsDefaults(t *testing.T) {
	got, err := Options{}.withDefaults()
	want := Options{MaxEntryBytes: 512 << 20, MaxExpandedBytes: 512 << 20, MaxEntries: 100_000}
	if err != nil || got != want {
		t.Fatalf("Options{}.withDefaults() = %+v, %v, want %+v", got, err, want)
	}
}

func TestCompareWithOptionsRejectsNegativeLimits(t *testing.T) {
	r := openTarGz(t, map[string]string{"a.txt": "a\n"})
	if _, err := CompareWithOptions(r, r, Options{MaxEntries: -1}); err == nil {
		t.Fatal("CompareWithOptions accepted a negative limit")
	}
}

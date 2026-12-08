package diff

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"math"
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
		archive    string
	}{
		{
			name:    "compressed entry over entry limit",
			oldR:    func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			newR:    func(t *testing.T) archives.Reader { return openZipOfZeros(t, "a.txt", 1<<20) },
			opts:    Options{MaxEntryBytes: 64 << 10},
			want:    archives.ErrEntrySizeLimit,
			archive: "reading new archive",
		},
		{
			name:    "deleted file over entry limit",
			oldR:    func(t *testing.T) archives.Reader { return openZipOfZeros(t, "gone.txt", 1<<20) },
			newR:    func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			opts:    Options{MaxEntryBytes: 64 << 10},
			want:    archives.ErrEntrySizeLimit,
			archive: "reading old archive",
		},
		{
			name:    "modified file over entry limit in old archive",
			oldR:    func(t *testing.T) archives.Reader { return openZipOfZeros(t, "a.txt", 1<<20) },
			newR:    func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			opts:    Options{MaxEntryBytes: 64 << 10},
			want:    archives.ErrEntrySizeLimit,
			archive: "reading old archive",
		},
		{
			name: "files over expanded limit",
			oldR: func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			newR: func(t *testing.T) archives.Reader {
				return openTarGz(t, map[string]string{"a.txt": strings.Repeat("x", 600), "b.txt": strings.Repeat("y", 600)})
			},
			opts:    Options{MaxEntryBytes: 1000, MaxExpandedBytes: 1000},
			want:    archives.ErrDecompressLimit,
			archive: "reading new archive",
		},
		{
			name: "too many files",
			oldR: func(t *testing.T) archives.Reader { return openTarGz(t, small) },
			newR: func(t *testing.T) archives.Reader {
				return openTarGz(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n"})
			},
			opts:    Options{MaxEntries: 2},
			want:    archives.ErrEntryLimit,
			archive: "listing new archive",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := CompareWithOptions(tc.oldR(t), tc.newR(t), tc.opts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("CompareWithOptions = %v, %v, want an error wrapping %v", result, err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.archive) {
				t.Errorf("error %q does not name the archive (%q)", err, tc.archive)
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

func TestCompareWithOptionsSkipsLineDiffOverMaxDiffBytes(t *testing.T) {
	lines := strings.Repeat("\n", 4096)
	oldR := openTarGz(t, map[string]string{"gone.txt": lines, "changed.txt": "a\n", "small.txt": "a\n"})
	newR := openTarGz(t, map[string]string{"added.txt": lines, "changed.txt": lines, "small.txt": "a\nb\n"})
	result, err := CompareWithOptions(oldR, newR, Options{MaxDiffBytes: 1024})
	if err != nil {
		t.Fatalf("CompareWithOptions: %v", err)
	}
	files := map[string]FileDiff{}
	for _, f := range result.Files {
		files[f.Path] = f
	}
	for path, wantType := range map[string]string{"gone.txt": TypeDeleted, "added.txt": TypeAdded, "changed.txt": TypeModified} {
		f, ok := files[path]
		if !ok {
			t.Errorf("%s missing from result", path)
			continue
		}
		if f.Type != wantType || !f.DiffOmitted || f.Diff != "" || f.LinesAdded != 0 || f.LinesDeleted != 0 || f.IsBinary {
			t.Errorf("%s = %+v, want %s with no diff or line counts", path, f, wantType)
		}
	}
	if f := files["small.txt"]; f.DiffOmitted || f.Diff == "" || f.LinesAdded != 1 {
		t.Errorf("small.txt = %+v, want a line diff with one added line", f)
	}
}

func TestCompareWithOptionsMaxInt64Limits(t *testing.T) {
	oldR := openTarGz(t, map[string]string{"a.txt": "old\n"})
	newR := openTarGz(t, map[string]string{"a.txt": "new\n"})
	result, err := CompareWithOptions(oldR, newR, Options{MaxEntryBytes: math.MaxInt64, MaxExpandedBytes: math.MaxInt64})
	if err != nil {
		t.Fatalf("CompareWithOptions: %v", err)
	}
	if result.FilesChanged != 1 || result.TotalAdded != 1 || result.TotalDeleted != 1 {
		t.Errorf("result = %+v, want a.txt modified with one line added and one deleted", result)
	}
}

func TestCompareWithOptionsStopsDiffsAtMaxDiffTotalBytes(t *testing.T) {
	// Each file's diff is "+++/---" headers plus "+\n" per line, so about
	// 2 KiB: under MaxDiffBytes, but three of them pass a 5 KiB total.
	lines := strings.Repeat("\n", 1024)
	oldFiles := map[string]string{"c.txt": "c\n", "e.txt": "e\n", "f.txt": lines}
	newFiles := map[string]string{"a.txt": lines, "b.txt": lines, "c.txt": lines, "d.txt": lines, "e.txt": lines}
	result, err := CompareWithOptions(openTarGz(t, oldFiles), openTarGz(t, newFiles), Options{MaxDiffBytes: 4096, MaxDiffTotalBytes: 5 << 10})
	if err != nil {
		t.Fatalf("CompareWithOptions = %v, want nil", err)
	}
	if len(result.Files) != 6 {
		t.Fatalf("got %d files, want 6: every file listed", len(result.Files))
	}
	var total int64
	for _, f := range result.Files {
		withDiff := f.Diff != "" || f.LinesAdded != 0 || f.LinesDeleted != 0
		if total < 5<<10 {
			if !withDiff || f.DiffOmitted {
				t.Errorf("%s has no diff with %d bytes of diff so far, want one", f.Path, total)
			}
		} else if withDiff || !f.DiffOmitted {
			t.Errorf("%s = %+v after the budget was reached, want no diff or line counts", f.Path, f)
		}
		total += int64(len(f.Diff))
	}
	if got := result.Files[len(result.Files)-1]; got.Path != "f.txt" || got.Type != TypeDeleted {
		t.Errorf("last file = %+v, want deleted f.txt", got)
	}
}

func TestOptionsDefaults(t *testing.T) {
	got, err := Options{}.withDefaults()
	want := Options{MaxEntryBytes: 512 << 20, MaxExpandedBytes: 512 << 20, MaxEntries: 100_000, MaxDiffBytes: 4 << 20, MaxDiffTotalBytes: 16 << 20}
	if err != nil || got != want {
		t.Fatalf("Options{}.withDefaults() = %+v, %v, want %+v", got, err, want)
	}
}

func TestCompareWithOptionsRejectsNegativeLimits(t *testing.T) {
	r := openTarGz(t, map[string]string{"a.txt": "a\n"})
	for _, opts := range []Options{{MaxEntries: -1}, {MaxDiffBytes: -1}, {MaxDiffTotalBytes: -1}} {
		if _, err := CompareWithOptions(r, r, opts); err == nil {
			t.Errorf("CompareWithOptions(%+v) accepted a negative limit", opts)
		}
	}
}

// limitReader is an archive whose reader reports a limit itself, as the zip
// zstd and xz readers do for an oversized window or dictionary.
type limitReader struct {
	archives.Reader
	onExtract bool
}

func (r limitReader) List() ([]archives.FileInfo, error) {
	return []archives.FileInfo{{Path: "a.txt"}}, nil
}

func (r limitReader) Extract(string) (io.ReadCloser, error) {
	err := errors.Join(archives.ErrDecompressLimit, errors.New("window too large"))
	if r.onExtract {
		return nil, err
	}
	return io.NopCloser(io.MultiReader(strings.NewReader("a"), errReader{err})), nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestCompareWithOptionsLabelsReaderLimitErrors(t *testing.T) {
	small := openTarGz(t, map[string]string{"a.txt": "a\n"})
	for _, tc := range []struct {
		name     string
		oldR     archives.Reader
		newR     archives.Reader
		wantText string
	}{
		{"extract in old archive", limitReader{onExtract: true}, small, "reading old archive"},
		{"read in new archive", small, limitReader{}, "reading new archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompareWithOptions(tc.oldR, tc.newR, Options{})
			if !errors.Is(err, archives.ErrDecompressLimit) || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("CompareWithOptions = %v, want ErrDecompressLimit from the %s", err, tc.wantText)
			}
		})
	}
}

type unreadableArchive struct{ archives.Reader }

func (unreadableArchive) Extract(string) (io.ReadCloser, error) {
	return nil, io.ErrUnexpectedEOF
}

func TestCompareUnreadableFileHasNoSizeOmission(t *testing.T) {
	newR := unreadableArchive{openTarGz(t, map[string]string{"added.txt": "a"})}
	result, err := Compare(openTarGz(t, nil), newR)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Files) != 1 {
		t.Fatalf("files = %+v, want one added file", result.Files)
	}
	if f := result.Files[0]; f.Type != TypeAdded || f.Diff != "" || f.DiffOmitted {
		t.Errorf("file = %+v, want an unreadable addition without a size omission", f)
	}
}

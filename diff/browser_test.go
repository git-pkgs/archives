package diff

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/git-pkgs/archives"
)

func openBrowser(ctx context.Context, t *testing.T, data []byte, reopen func() (io.ReadCloser, error)) *archives.Browser {
	t.Helper()
	b, err := archives.OpenBrowserContext(ctx, "pkg.tar.gz", bytes.NewReader(data), reopen, archives.BrowseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func reopenBytes(data []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
}

func TestCompareBrowsers(t *testing.T) {
	oldFiles := map[string]string{"same.txt": "same\n", "changed.txt": "old\n", "deleted.txt": "gone\n"}
	newFiles := map[string]string{"same.txt": "same\n", "changed.txt": "new\n", "added.txt": "hello\n"}
	want, err := Compare(openTarGz(t, oldFiles), openTarGz(t, newFiles))
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Files) != 3 {
		t.Fatalf("buffered comparison = %+v, want 3 files", want.Files)
	}

	oldData, newData := createTestArchiveWithFiles(oldFiles), createTestArchiveWithFiles(newFiles)
	got, err := Compare(
		openBrowser(t.Context(), t, oldData, reopenBytes(oldData)),
		openBrowser(t.Context(), t, newData, reopenBytes(newData)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("browser comparison = %+v, want %+v", got, want)
	}
}

// A browser that cannot start another pass must not look like an archive
// without changes.
func TestCompareBrowserReadErrors(t *testing.T) {
	files := map[string]string{"a.txt": "a\n"}
	data := createTestArchiveWithFiles(files)
	errReopen := errors.New("reopen failed")
	reopenFails := func() (io.ReadCloser, error) { return nil, errReopen }
	canceled := func(t *testing.T) archives.ListExtractor {
		ctx, cancel := context.WithCancel(t.Context())
		return openBrowser(ctx, t, data, func() (io.ReadCloser, error) {
			cancel()
			return reopenBytes(data)()
		})
	}
	browser := func(reopen func() (io.ReadCloser, error)) func(*testing.T) archives.ListExtractor {
		return func(t *testing.T) archives.ListExtractor { return openBrowser(t.Context(), t, data, reopen) }
	}
	for _, tc := range []struct {
		name string
		open func(t *testing.T) archives.ListExtractor
		want error
	}{
		{"no reopen callback", browser(nil), errors.ErrUnsupported},
		{"reopen fails", browser(reopenFails), errReopen},
		{"canceled", canceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := map[string]string{"a.txt": "b\n"}
			if _, err := Compare(tc.open(t), openTarGz(t, changed)); !errors.Is(err, tc.want) {
				t.Errorf("modified, browser as old = %v, want %v", err, tc.want)
			}
			if _, err := Compare(openTarGz(t, changed), tc.open(t)); !errors.Is(err, tc.want) {
				t.Errorf("modified, browser as new = %v, want %v", err, tc.want)
			}
			if _, err := Compare(tc.open(t), openTarGz(t, nil)); !errors.Is(err, tc.want) {
				t.Errorf("deleted = %v, want %v", err, tc.want)
			}
			if _, err := Compare(openTarGz(t, nil), tc.open(t)); !errors.Is(err, tc.want) {
				t.Errorf("added = %v, want %v", err, tc.want)
			}
		})
	}
}

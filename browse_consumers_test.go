package archives_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/git-pkgs/archives"
)

var (
	_ archives.ListExtractor = (archives.Reader)(nil)
	_ archives.ListExtractor = (*archives.Browser)(nil)
)

const consumerArchive = "pkg.tar.gz"

func consumerTarGz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"README.md", "src/a.go", "src/b.go"} {
		body := "body: " + name
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type closeFunc func()

func (f closeFunc) Close() error {
	f()
	return nil
}

// openSharedBrowser reopens by rewinding one shared input, which fails while a
// previously reopened reader is still open.
func openSharedBrowser(t *testing.T, name string, data []byte) *archives.Browser {
	t.Helper()
	input := bytes.NewReader(data)
	inUse := false
	reopen := func() (io.ReadCloser, error) {
		if inUse {
			return nil, errors.New("previous reader is still open")
		}
		if _, err := input.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		inUse = true
		return struct {
			io.Reader
			io.Closer
		}{input, closeFunc(func() { inUse = false })}, nil
	}
	b, err := archives.OpenBrowser(name, input, reopen, archives.BrowseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFSBrowser(t *testing.T) {
	f, err := archives.NewFS(openSharedBrowser(t, consumerArchive, consumerTarGz(t)))
	if err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(f, "README.md", "src/a.go", "src/b.go"); err != nil {
		t.Fatal(err)
	}
}

func TestFSBrowserMultipleOpenFiles(t *testing.T) {
	f, err := archives.NewFS(openSharedBrowser(t, consumerArchive, consumerTarGz(t)))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"src/b.go", "README.md", "src/a.go"}
	files := make([]fs.File, len(names))
	for i, name := range names {
		if files[i], err = f.Open(name); err != nil {
			t.Fatal(err)
		}
	}
	for i, name := range names {
		got, err := io.ReadAll(files[i])
		if err != nil || string(got) != "body: "+name {
			t.Errorf("reading %s = %q, %v", name, got, err)
		}
		if err := files[i].Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestFSBrowserConcurrentReads(t *testing.T) {
	f, err := archives.NewFS(openSharedBrowser(t, consumerArchive, consumerTarGz(t)))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 10 {
		for _, name := range []string{"README.md", "src/a.go", "src/b.go"} {
			wg.Go(func() {
				got, err := f.ReadFile(name)
				if err != nil || string(got) != "body: "+name {
					t.Errorf("reading %s = %q, %v", name, got, err)
				}
			})
		}
	}
	wg.Wait()
}

func TestFSBrowserWithoutReopen(t *testing.T) {
	b, err := archives.OpenBrowser(consumerArchive, bytes.NewReader(consumerTarGz(t)), nil, archives.BrowseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f, err := archives.NewFS(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Open("README.md"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Open = %v, want errors.ErrUnsupported", err)
	}
}

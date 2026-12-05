package archives

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"slices"
	"testing"
)

func createPrefixedTarGz(t *testing.T) []byte {
	t.Helper()
	buf := new(bytes.Buffer)
	gw := gzip.NewWriter(buf)
	tw := tar.NewWriter(gw)
	writeTarFile(t, tw, "package/LICENSE", "license", 0o644)
	writeTarFile(t, tw, "package/lib/index.js", "index", 0o644)
	writeTarFile(t, tw, "package/lib/util/x.js", "x", 0o644)
	writeTarFile(t, tw, "packages-extra/README", "other", 0o644)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPrefixWithoutTrailingSeparator(t *testing.T) {
	data := createPrefixedTarGz(t)
	for _, prefix := range []string{"package", "package/", "package//"} {
		t.Run(prefix, func(t *testing.T) {
			r, err := OpenBytesWithPrefix("package.tgz", data, prefix)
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
			if want := []string{"LICENSE", "lib/index.js", "lib/util/x.js"}; !slices.Equal(paths, want) {
				t.Errorf("List paths = %q, want %q", paths, want)
			}

			fsys, err := NewFS(r)
			if err != nil {
				t.Fatalf("NewFS: %v", err)
			}
			got, err := fs.ReadFile(fsys, "lib/index.js")
			if err != nil || string(got) != "index" {
				t.Errorf("ReadFile(lib/index.js) = %q, %v", got, err)
			}

			dir, err := r.ListDir("lib")
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, f := range dir {
				names = append(names, f.Name)
			}
			slices.Sort(names)
			if want := []string{"index.js", "util"}; !slices.Equal(names, want) {
				t.Errorf("ListDir(lib) names = %q, want %q", names, want)
			}

			rc, err := r.Extract("LICENSE")
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || string(body) != "license" {
				t.Errorf("Extract(LICENSE) = %q, %v", body, err)
			}
		})
	}
}

func TestOpenWithPrefixWithoutTrailingSeparator(t *testing.T) {
	r, err := OpenWithPrefix("package.tgz", bytes.NewReader(createPrefixedTarGz(t)), "package")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := NewFS(r); err != nil {
		t.Fatalf("NewFS: %v", err)
	}
}

func TestRootPrefixStripsLeadingSlash(t *testing.T) {
	buf := new(bytes.Buffer)
	tw := tar.NewWriter(buf)
	writeTarFile(t, tw, "/abs/file.txt", "x", 0o644)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenBytesWithPrefix("abs.tar", buf.Bytes(), "/")
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "abs/file.txt" {
		t.Errorf("List = %+v, want one entry abs/file.txt", files)
	}
}

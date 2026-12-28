# archives

A Go library for reading and browsing archive files in memory. Supports ZIP, TAR (with gzip, bzip2, xz, zstd compression), Ruby gem, Hex, conda, Debian and Alpine package formats.

## Installation

```bash
go get github.com/git-pkgs/archives
```

## Usage

```go
package main

import (
	"fmt"
	"os"

	"github.com/git-pkgs/archives"
)

func main() {
	f, _ := os.Open("package.tar.gz")
	defer f.Close()

	reader, _ := archives.Open("package.tar.gz", f)
	defer reader.Close()

	// List all files
	files, _ := reader.List()
	for _, fi := range files {
		fmt.Println(fi.Path, fi.Size)
	}

	// List a specific directory
	dirFiles, _ := reader.ListDir("src")
	for _, fi := range dirFiles {
		fmt.Println(fi.Name, fi.IsDir)
	}

	// Extract a file
	rc, _ := reader.Extract("README.md")
	defer rc.Close()
	// read from rc...
}
```

### Hashing

`Open` buffers the raw archive bytes in memory, so the reader can compute checksums of the original artifact without re-reading from the source. This is useful for verifying a downloaded package against the digest published by its registry.

```go
reader, _ := archives.Open("rails-7.1.0.gem", f)
defer reader.Close()

sha, _ := reader.Hash(archives.SHA256)
fmt.Println(sha) // hex-encoded sha256 of the .gem file

// also available: archives.SHA512, archives.SHA1, archives.MD5
```

The hash is computed over the archive as it was passed to `Open`, not the decompressed contents. For nested formats like gems this means the outer `.gem` file, which is what rubygems.org publishes. If you already have the bytes in hand, `OpenBytes` skips the extra read:

```go
reader, _ := archives.OpenBytes("pkg.tgz", data)
```

Filename mappings are used first. When a name has no supported extension,
`Open` and `OpenBytes` detect ZIP, TAR, ADB, gzip, bzip2, xz and zstd from the content.
Compressed content is inspected for TAR headers; other payloads become a single
member named `content`. `Open` reads at most 512 bytes before rejecting an
unsupported stream with no recognised extension.

### Streaming browsing

`OpenBrowser` lists entries and directories and extracts files without retaining
expanded bodies. It uses the same formats and limits as `OpenStream`.

```go
reopen := func() (io.ReadCloser, error) { return os.Open("package.tar.gz") }
content, err := reopen()
if err != nil {
    return err
}
defer content.Close()
browser, err := archives.OpenBrowser("package.tar.gz", content, reopen, archives.BrowseOptions{
    Limits: archives.StreamOptions{MaxInputBytes: 64 << 20},
    DetectRoot: true,
})
if err != nil {
    return err
}
files, err := browser.ListDir("")
if err != nil {
    return err
}
fmt.Println(files)
file, err := browser.Extract("README.md")
if err != nil {
    return err
}
defer file.Close()
```

`DetectRoot` strips one shared top-level directory. Top-level files, including
an archive containing only `README.md`, remain visible. `StripPrefix` sets an
explicit prefix such as `package/` and takes precedence over root detection.
`CommonRoot(files)` exposes the same detection for metadata from a buffered reader.

`List()` returns all entries, including nested paths, in one pass. `ListDir(path)`
returns immediate children. Both retain metadata in archive order, including
duplicate files, and apply the configured prefix stripping. Extraction
returns the first matching entry and leaves later entries unchecked. Missing paths
wrap `fs.ErrNotExist`; directories wrap `archives.ErrIsDir`. Limits apply per pass.

The caller owns the initial input, including when construction fails. Keep it open
until the first operation and any extracted file finish. TAR, gem, Hex and Alpine packages use `reopen`
for later passes; the browser closes those readers. Root detection adds a pass
before extraction. A nil callback is allowed, but attempting another sequential
pass wraps `errors.ErrUnsupported`. ZIP and conda buffer their compressed input
once and reuse it across passes. Close each extracted file before another
operation; a browser is not safe for concurrent use.

Use `OpenBrowserContext(ctx, ...)` to cancel listing, prefix detection, and file
reads, including decompression of buffered ZIP and conda input. The same context
applies to every pass. Supply a request context or one with a deadline, and make
the reopen callback honor it if opening can block. Close extracted files after
cancellation too; the browser still leaves the initial input owned by the caller.

### Sequential reading

`OpenStream` reads entries one at a time through `Next` and `Read`, without
retaining expanded file bodies. It supports every format listed below,
including the inner files of gem, Hex, and conda packages.

```go
stream, err := archives.OpenStream("package.tgz", f, archives.StreamOptions{
    MaxInputBytes:    64 << 20,
    MaxEntryBytes:     8 << 20,
    MaxExpandedBytes: 64 << 20,
    MaxEntries:       2000,
})
if err != nil {
    return err
}
defer stream.Close()

for {
    entry, err := stream.Next()
    if err == io.EOF {
        break
    }
    if err != nil {
        return err
    }
    fmt.Println(entry.Path, entry.Size)
    if _, err := io.Copy(io.Discard, stream); err != nil {
        return err
    }
}
```

Import `io` for this example. `Next` discards unread entry data, and skipped
entries still count towards the limits. Entries remain in archive order,
including duplicates. Each entry's `Read` ends at `io.EOF`; iteration errors
are terminal. The caller owns the input, and `Close` releases decoder resources
without closing or draining it. A TAR end marker ends iteration, so trailing
data and compression trailers beyond that marker may remain unchecked.

After a ZIP member error, callers can explicitly call `stream.Recover()` to
discard that member and continue with `Next`. The central directory provides
the next member's offset. Alpine v3 packages and TAR-based formats, including conda, return
`errors.ErrUnsupported` from `Recover`, as does a stream with no pending error.
Cancellation and limit errors remain terminal. Recovery does not validate unread
data in the discarded member.

`stream.Skip()` abandons an unread ZIP entry without decompressing or validating
its body. This also clears a size-limit rejection from `Next`, which returns the
rejected entry alongside its error. The entry still counts toward `MaxEntries`,
but its unread body does not consume the expanded-byte budget. Later entries can
use the remaining budget. `Skip` rejects entries already read and does not support
TAR-based formats, conda or Alpine v3 packages. Input limits, entry-count limits and cancellation
remain terminal.

ZIP and conda require random access to their compressed input. `OpenStream`
buffers that input within `MaxInputBytes`; `OpenStreamBytes(name, data, options)`
reuses an existing byte slice without copying it. Keep that slice unchanged
until `Close`. TAR, gem and Alpine packages can consume a forward-only input directly.

For an existing file or another `io.ReaderAt`, use
`OpenStreamReaderAt(name, input, size, options)` or
`OpenBrowserReaderAt(name, input, size, browseOptions)` to avoid copying ZIP
and conda input. Each has a `Context` variant. The size is the complete compressed
archive size and must fit `MaxInputBytes`. Keep the source open and unchanged
until browsing and all extracted files finish. Closing a stream or extracted
file does not close the source.

```go
file, err := os.Open("package.zip")
if err != nil {
    return err
}
defer file.Close()
info, err := file.Stat()
if err != nil {
    return err
}
browser, err := archives.OpenBrowserReaderAt("package.zip", file, info.Size(), archives.BrowseOptions{})
if err != nil {
    return err
}
files, err := browser.List()
```

The random-access APIs apply the same central directory checks as the byte-slice
APIs and accept the same archives. They skip unread ZIP bodies without decoding or checking their CRCs.
Declared sizes of skipped entries still count against expansion limits.
Read a member through EOF to check its CRC. These APIs return `Stream` or
`Browser`, not the `Reader` interface. For whole-artifact hashing, hash the
original source separately. The existing forward-only and byte-slice APIs keep
their behavior.

When content detection finds gzip, bzip2, xz or zstd, the decompressed prefix
determines whether to read TAR entries or expose one member named `content`.
The single member has `Size: -1` in streams and browser listings because its size
is unknown before reading. Entry and expansion limits apply while reading or
skipping it. Buffered readers report its actual size. Explicit TAR filenames
such as `.tar.gz` still require TAR content.

Hex packages use `.tar` filenames. Buffered readers, streams, and browsers detect
the four regular outer files `VERSION`, `CHECKSUM`, `metadata.config`, and
`contents.tar.gz` in any order, with `VERSION` equal to `3` and a 64-character
uppercase hexadecimal checksum. They expose the files inside `contents.tar.gz`.
A TAR without this signature keeps its outer entries. Detection buffers the outer
prefix within `MaxInputBytes`; if the contents member precedes other markers,
that prefix includes its compressed body. Expanded file bodies remain streamed.
`Hash` covers the original outer TAR. Detection does not verify the package checksum.

Alpine v3 packages (ADB) list the directories and files recorded in the package.
Directories that `apk mkpkg` left out appear only in `ListDir` and `NewFS`. Package
metadata and scripts are not files in this format, so there is no `.PKGINFO` entry.
Unsafe paths and data blocks that do not match the recorded file, size or hash return
an error wrapping `adb.ErrFormat`. Buffered readers check everything before returning.
Streams check a file's hash at the end of its body, read or skipped. `MaxExpandedBytes`
also covers the package metadata and block headers, with the metadata itself limited to
16 MiB. Signatures are not verified.

`OpenStreamContext(ctx, ...)` and `OpenStreamBytesContext(ctx, ...)` add
cancellation to the same operations. Checks run between reads, while skipping
entries, and while parsing ZIP metadata. Cancellation errors match
`context.Canceled` or `context.DeadlineExceeded` and end iteration. These methods
cannot interrupt an input read already blocked inside the caller's reader; use
a context-aware input for that. The constructors without a context use
`context.Background()`.

Zero limits default to 512 MiB for each byte limit and 100,000 entries.
Negative limits are rejected. Entry and expanded-byte limits use logical
header sizes, including sparse files, before exposing a body. Container members
in gem, Hex, and conda have a separate entry-count budget, with their combined bodies
bounded by `MaxInputBytes`. Decoder workspace and metadata are additional memory;
these limits do not cap total heap usage. For forward-only input, the input
limit covers bytes consumed, with at most one extra byte read to detect overflow.

For `swhid-go`, regular files can go directly to
`objects.ComputeContentHashReader(stream, entry.Size)`. This preserves its
collision-detecting hash without buffering a file. `StreamEntry` includes the
mode bits, `Linkname`, and `IsHardlink`: TAR symlink targets are in `Linkname`,
while ZIP symlink targets are in the body. A directory-hashing consumer must
retain paths, modes, and content hashes, resolve hard links, and apply its own
duplicate-path policy. The stream cannot rewind to hash the whole artifact;
hash the original byte slice or use a tee on the input and consume it fully.

### Prefix stripping

Some package formats wrap content in a directory (npm uses `package/`). `OpenWithPrefix` strips a path prefix from all entries:

```go
reader, _ := archives.OpenWithPrefix("pkg.tgz", f, "package/")
// files are now accessible without the package/ prefix
```

### Using io/fs

`NewFS` adapts a reader to `fs.FS`, with `ReadDir`, `ReadFile`, and `Stat` support. It indexes metadata once and reads file contents through the reader as needed.

```go
archiveFS, err := archives.NewFS(reader)
if err != nil {
    return err
}
data, err := fs.ReadFile(archiveFS, "lib/util.js")
if err != nil {
    return err
}
fmt.Println(string(data))
if err := fs.WalkDir(archiveFS, ".", func(name string, entry fs.DirEntry, err error) error {
    if err != nil {
        return err
    }
    fmt.Println(name)
    return nil
}); err != nil {
    return err
}
```

Import `io/fs` for these functions. Paths use `/` separators and `"."` for the root, and missing parent directories appear automatically. Archive names may have leading `./` or directory trailing slashes; other invalid paths and file/directory conflicts cause `NewFS` to return `fs.ErrInvalid`. Duplicate paths use the first entry. Symlinks and other special entries appear in listings but cannot be opened.

Keep the reader open while using the filesystem. Closing an individual file leaves the reader open.

### Using a browser

`NewFS`, `ExtractAll` and `diff.Compare` accept a `ListExtractor`, which has only `List` and `Extract`, so they take a `Browser` as well as a `Reader`:

```go
browser, err := archives.OpenBrowser("package.tar.gz", content, reopen, archives.BrowseOptions{})
if err != nil {
    return err
}
if err := archives.ExtractAll(browser, dir); err != nil {
    return err
}
```

TAR, gem, Hex and Alpine packages need a `reopen` callback here. ZIP and conda input is not reopened, but for every format each file read decompresses the archive again up to that file. `DetectRoot` adds another pass per file. For ZIP, `OpenBrowserReaderAt` skips the earlier entries without decompressing them. Reading many files from a large archive through a browser is slow otherwise, so use `Open` if its contents fit in memory.

`BrowseOptions.Limits` applies to each pass, so `ExtractAll` and `diff.Compare` can decompress up to `MaxExpandedBytes` once per file. The defaults allow 100,000 files and 512 MiB of decompression for each one. `WithMaxBytes` and `diff.Options` count the bytes of the files they write or compare, and the bytes decompressed to reach each file count against `BrowseOptions.Limits`. For untrusted input, lower `MaxEntries` and `MaxExpandedBytes`.

A browser allows one extracted file at a time, so `NewFS` over a browser reads each file into memory when it is opened. Several files can then be open at once. `diff.Compare` returns an error if a file cannot be read from a browser.

### Extracting to disk

`ExtractAll` writes every entry under a target directory, creating it and any intermediate directories. Entry names are validated with `filepath.Localize` so absolute paths and `..` segments that would escape the target return `ErrUnsafePath` naming the offending entry.

```go
reader, _ := archives.Open("pkg.whl", f)
defer reader.Close()

if err := archives.ExtractAll(reader, dir); err != nil {
    return err
}
```

File permissions are preserved where the archive records them. Entries that the format marks as symlinks or other non-regular types are skipped.

Under TinyGo, `ExtractAll` returns an error matching `errors.ErrUnsupported` because `os.Root` is unavailable. In-memory reading through `Reader.Extract` remains available.

### Comparing versions

The `diff` subpackage compares two archives and produces unified diffs. It classifies each file as added, deleted, modified, or binary, and includes line-level diff output for text files.

```go
import "github.com/git-pkgs/archives/diff"

result, _ := diff.Compare(oldReader, newReader)
for _, f := range result.Files {
	fmt.Printf("%s %s (+%d -%d)\n", f.Type, f.Path, f.LinesAdded, f.LinesDeleted)
	if f.Diff != "" {
		fmt.Println(f.Diff)
	}
}
```

`Compare` reads at most 512 MiB per file and per archive, and 100,000 files per archive. `CompareWithOptions` sets other limits. Exceeding one returns an error wrapping `archives.ErrEntrySizeLimit`, `archives.ErrDecompressLimit` or `archives.ErrEntryLimit`, not a partial diff. A text file over `MaxDiffBytes` (4 MiB by default) is still listed with `DiffOmitted` set, without a line diff or line counts. Once the diff text of one comparison reaches `MaxDiffTotalBytes` (16 MiB by default), later text files are listed the same way:

```go
result, err := diff.CompareWithOptions(oldReader, newReader, diff.Options{
	MaxEntryBytes:     16 << 20,
	MaxExpandedBytes:  64 << 20,
	MaxEntries:        10_000,
	MaxDiffBytes:      1 << 20,
	MaxDiffTotalBytes: 8 << 20,
})
```

### Reading Alpine ADB files

The `adb` subpackage reads the ADB container that apk-tools v3 uses for packages and repository indexes. `NewReader` decompresses the file (deflate, zstd or none) and reads its tree of typed values. `Next` then steps through the signature and data blocks, with `Read` returning the current block's payload.

```go
import "github.com/git-pkgs/archives/adb"

r, err := adb.NewReader(f, adb.Options{MaxDecompressedBytes: 64 << 20})
if err != nil {
	return err
}
defer r.Close()
if r.Schema() != adb.SchemaIndex {
	return errors.New("not a repository index")
}
index, err := r.Root().Object()
if err != nil {
	return err
}
packages, err := index.Field(2).Array() // ADBI_NDX_PACKAGES
if err != nil {
	return err
}
fmt.Println(packages.Len())
```

Field IDs come from apk-tools' `apk_adb.h`. Unset fields are null, which reads as zero or empty. Offsets and lengths are checked as each value is read. A malformed or corrupt file returns an error wrapping `adb.ErrFormat`, while one over the limit wraps `archives.ErrDecompressLimit`. `MaxTreeBytes` sets a lower limit for the tree, which is held in memory. An error from the input itself is wrapped without `adb.ErrFormat`. Signatures are not verified and data blocks are not checked against the hashes in the tree. To read the files of a v3 package, use `Open`, which checks those hashes.

## Supported formats

- `.zip`, `.jar`, `.whl`, `.nupkg`, `.egg`, `.vsix` (ZIP-based; members stored or compressed with Deflate, bzip2, zstd or xz)
- `.tar`, `.tar.gz`, `.tgz`, `.crate`, `.tar.bz2`, `.tar.xz`, `.tar.zst`
- gzip, bzip2, xz and zstd compressed single files, detected by content
- `.gem` (Ruby gems with nested data.tar.gz)
- `.tar` Hex packages (detected by outer markers, with nested contents.tar.gz)
- `.deb`, `.udeb` (Debian packages: `data.tar.*` as the root tree and `control.tar.*` under `DEBIAN/`, as `dpkg-deb -R` extracts them; gzip, bzip2, xz, zstd or uncompressed members; opened by `Open` and `OpenBytes` only, not the streaming or browsing APIs)
- `.conda` (v2 conda packages: zip of `pkg-*.tar.zst` and `info-*.tar.zst`, presented as one merged tar)
- `.apk` (routed by content: Android packages open as ZIP, Alpine v2 packages open as gzipped tar and v3 packages as ADB)

Filenames without a recognised extension are opened by inspecting the first bytes for a ZIP, tar, ADB, gzip, bzip2, xz or zstd signature.

## License

[MIT](LICENSE).

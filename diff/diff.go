// Package diff provides utilities for comparing package versions.
package diff

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/git-pkgs/archives"
	"github.com/git-pkgs/magic"
)

const (
	// Diff type constants for FileDiff.Type.
	TypeModified = "modified"
	TypeAdded    = "added"
	TypeDeleted  = "deleted"
)

// FileDiff represents the diff for a single file.
type FileDiff struct {
	Path         string `json:"path"`
	Type         string `json:"type"` // "modified", "added", "deleted", "renamed"
	OldPath      string `json:"old_path,omitempty"`
	Diff         string `json:"diff,omitempty"`
	DiffOmitted  bool   `json:"diff_omitted,omitempty"` // A diff size limit excluded this file from the line counts.
	IsBinary     bool   `json:"is_binary,omitempty"`
	LinesAdded   int    `json:"lines_added"`
	LinesDeleted int    `json:"lines_deleted"`
}

// CompareResult contains the complete comparison between two versions.
type CompareResult struct {
	Files        []FileDiff `json:"files"`
	TotalAdded   int        `json:"total_added"`
	TotalDeleted int        `json:"total_deleted"`
	FilesChanged int        `json:"files_changed"`
	FilesAdded   int        `json:"files_added"`
	FilesDeleted int        `json:"files_deleted"`
}

const (
	defaultMaxBytes     int64 = 512 << 20
	defaultMaxEntries         = 100_000
	defaultMaxDiffBytes int64 = 4 << 20
	defaultMaxDiffTotal int64 = 16 << 20
)

// Options limits what Compare reads from each archive. Zero values use
// 512 MiB for byte limits and 100,000 entries, as archives.StreamOptions does,
// 4 MiB for MaxDiffBytes and 16 MiB for MaxDiffTotalBytes; negative values are
// invalid.
type Options struct {
	// MaxEntryBytes caps one file's decompressed size.
	MaxEntryBytes int64
	// MaxExpandedBytes caps the decompressed size read from one archive.
	MaxExpandedBytes int64
	// MaxEntries caps the number of files listed in one archive.
	MaxEntries int
	// MaxDiffBytes caps the size of a text file that gets a line diff. A
	// larger file is still reported, with DiffOmitted set, an empty Diff and
	// zero line counts.
	MaxDiffBytes int64
	// MaxDiffTotalBytes caps the Diff text produced across all files. Once it
	// is reached, later text files are reported like a file over MaxDiffBytes.
	MaxDiffTotalBytes int64
}

func (o Options) withDefaults() (Options, error) {
	if o.MaxEntryBytes < 0 || o.MaxExpandedBytes < 0 || o.MaxEntries < 0 || o.MaxDiffBytes < 0 || o.MaxDiffTotalBytes < 0 {
		return o, errors.New("diff limits must not be negative")
	}
	if o.MaxEntryBytes == 0 {
		o.MaxEntryBytes = defaultMaxBytes
	}
	if o.MaxExpandedBytes == 0 {
		o.MaxExpandedBytes = defaultMaxBytes
	}
	if o.MaxEntries == 0 {
		o.MaxEntries = defaultMaxEntries
	}
	if o.MaxDiffBytes == 0 {
		o.MaxDiffBytes = defaultMaxDiffBytes
	}
	if o.MaxDiffTotalBytes == 0 {
		o.MaxDiffTotalBytes = defaultMaxDiffTotal
	}
	return o, nil
}

// Compare generates a diff between two archives with the default Options.
func Compare(oldReader, newReader archives.ListExtractor) (*CompareResult, error) {
	return CompareWithOptions(oldReader, newReader, Options{})
}

// CompareWithOptions generates a diff between two archives, reading no
// more from each than opts allows. Exceeding a limit returns an error wrapping
// archives.ErrEntrySizeLimit, archives.ErrDecompressLimit or
// archives.ErrEntryLimit instead of a partial diff.
//
// Files are read one at a time. An archives.Browser usually decompresses the
// archive again for every file; see archives.ListExtractor. A file that
// cannot be read from an archives.Reader is left out of the line counts, or out
// of the result if it is in both archives. With any other ListExtractor the
// failure may affect every file, as when a Browser cannot reopen its input, so
// it is returned as an error.
func CompareWithOptions(oldReader, newReader archives.ListExtractor, opts Options) (*CompareResult, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	oldBudget := &readBudget{label: "old", reader: oldReader, opts: opts, remaining: opts.MaxExpandedBytes}
	newBudget := &readBudget{label: "new", reader: newReader, opts: opts, remaining: opts.MaxExpandedBytes}
	diffs := &diffBudget{maxFile: opts.MaxDiffBytes, maxTotal: opts.MaxDiffTotalBytes}

	oldFiles, err := oldReader.List()
	if err != nil {
		return nil, fmt.Errorf("listing old archive: %w", err)
	}
	if err := checkEntryCount(oldFiles, opts.MaxEntries); err != nil {
		return nil, fmt.Errorf("listing old archive: %w", err)
	}

	newFiles, err := newReader.List()
	if err != nil {
		return nil, fmt.Errorf("listing new archive: %w", err)
	}
	if err := checkEntryCount(newFiles, opts.MaxEntries); err != nil {
		return nil, fmt.Errorf("listing new archive: %w", err)
	}

	// Create maps for quick lookup
	oldMap := make(map[string]archives.FileInfo)
	newMap := make(map[string]archives.FileInfo)

	for _, f := range oldFiles {
		if !f.IsDir {
			oldMap[f.Path] = f
		}
	}

	for _, f := range newFiles {
		if !f.IsDir {
			newMap[f.Path] = f
		}
	}

	result := &CompareResult{
		Files: []FileDiff{},
	}

	// Find all unique paths
	allPaths := make(map[string]bool)
	for path := range oldMap {
		allPaths[path] = true
	}
	for path := range newMap {
		allPaths[path] = true
	}

	// Convert to sorted slice
	paths := make([]string, 0, len(allPaths))
	for path := range allPaths {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	// Compare each file
	for _, path := range paths {
		oldExists := oldMap[path]
		newExists := newMap[path]

		fileDiff, ok, err := compareFile(path, oldExists, newExists, oldBudget, newBudget, diffs)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}

		switch fileDiff.Type {
		case TypeDeleted:
			result.FilesDeleted++
		case TypeAdded:
			result.FilesAdded++
		case TypeModified:
			result.FilesChanged++
		}
		result.TotalAdded += fileDiff.LinesAdded
		result.TotalDeleted += fileDiff.LinesDeleted

		result.Files = append(result.Files, fileDiff)
	}

	return result, nil
}

// compareFile compares a single file between old and new archives.
// Returns the diff and false if the file should be skipped, or an error when
// reading it fails in a way that ends the comparison.
func compareFile(path string, oldInfo, newInfo archives.FileInfo, oldBudget, newBudget *readBudget, diffs *diffBudget) (FileDiff, bool, error) {
	inOld := oldInfo.Path != ""
	inNew := newInfo.Path != ""

	switch {
	case inOld && !inNew:
		fd := FileDiff{Path: path, Type: TypeDeleted}
		content, err := oldBudget.read(path)
		if oldBudget.fatal(err) {
			return FileDiff{}, false, err
		}
		if err == nil {
			switch {
			case !isDiffableText(content):
				fd.IsBinary = true
			case !diffs.allows(content):
				fd.DiffOmitted = true
			default:
				fd.LinesDeleted = countLines(content)
			}
		}
		return fd, true, nil

	case !inOld && inNew:
		fd := FileDiff{Path: path, Type: TypeAdded}
		content, err := newBudget.read(path)
		if newBudget.fatal(err) {
			return FileDiff{}, false, err
		}
		if err == nil {
			switch {
			case !isDiffableText(content):
				fd.IsBinary = true
			case !diffs.allows(content):
				fd.DiffOmitted = true
			default:
				fd.Diff = generateAddedDiff(path, content)
				fd.LinesAdded = countLines(content)
				diffs.spend(fd.Diff)
			}
		}
		return fd, true, nil

	default:
		oldContent, err1 := oldBudget.read(path)
		if oldBudget.fatal(err1) {
			return FileDiff{}, false, err1
		}
		newContent, err2 := newBudget.read(path)
		if newBudget.fatal(err2) {
			return FileDiff{}, false, err2
		}
		if err1 != nil || err2 != nil {
			return FileDiff{}, false, nil
		}
		if bytes.Equal(oldContent, newContent) {
			return FileDiff{}, false, nil
		}

		fd := FileDiff{Path: path, Type: TypeModified}
		switch {
		case !isDiffableText(oldContent) || !isDiffableText(newContent):
			fd.IsBinary = true
		case !diffs.allows(oldContent, newContent):
			fd.DiffOmitted = true
		default:
			diffText, added, deleted := generateUnifiedDiff(path, oldContent, newContent)
			fd.Diff = diffText
			fd.LinesAdded = added
			fd.LinesDeleted = deleted
			diffs.spend(fd.Diff)
		}
		return fd, true, nil
	}
}

// diffBudget decides which text files get a line diff: each must be within
// maxFile, and the Diff text so far must be under maxTotal. Checking before
// each file lets the total overshoot by at most one file's diff.
type diffBudget struct {
	maxFile, maxTotal, used int64
}

func (d *diffBudget) allows(contents ...[]byte) bool {
	if d.used >= d.maxTotal {
		return false
	}
	for _, c := range contents {
		if int64(len(c)) > d.maxFile {
			return false
		}
	}
	return true
}

func (d *diffBudget) spend(diff string) { d.used += int64(len(diff)) }

func checkEntryCount(files []archives.FileInfo, limit int) error {
	n := 0
	for _, f := range files {
		if !f.IsDir {
			n++
		}
	}
	if n > limit {
		return fmt.Errorf("%w: %d files exceed %d", archives.ErrEntryLimit, n, limit)
	}
	return nil
}

func isLimitError(err error) bool {
	return errors.Is(err, archives.ErrEntrySizeLimit) ||
		errors.Is(err, archives.ErrDecompressLimit) ||
		errors.Is(err, archives.ErrEntryLimit)
}

// readBudget reads files from one archive within its limits.
type readBudget struct {
	label     string // "old" or "new", for errors
	reader    archives.ListExtractor
	opts      Options
	remaining int64
}

// fatal reports whether an error from read ends the comparison.
func (b *readBudget) fatal(err error) bool {
	if err == nil {
		return false
	}
	_, buffered := b.reader.(archives.Reader)
	return !buffered || isLimitError(err)
}

func (b *readBudget) read(path string) ([]byte, error) {
	rc, err := b.reader.Extract(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s archive: %w", b.label, err)
	}
	defer func() { _ = rc.Close() }()

	limit := min(b.opts.MaxEntryBytes, b.remaining)
	// Read one byte past the limit to detect going over it, unless the
	// limit is already the largest int64, where limit+1 would overflow.
	var r io.Reader = rc
	if limit < math.MaxInt64 {
		r = io.LimitReader(rc, limit+1)
	}
	content, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading %s archive: %w", b.label, err)
	}
	if int64(len(content)) > limit {
		if limit == b.opts.MaxEntryBytes {
			return nil, fmt.Errorf("reading %s archive: %w: %s exceeds %d bytes", b.label, archives.ErrEntrySizeLimit, path, limit)
		}
		return nil, fmt.Errorf("reading %s archive: %w: %s exceeds %d expanded bytes", b.label, archives.ErrDecompressLimit, path, b.opts.MaxExpandedBytes)
	}
	b.remaining -= int64(len(content))
	return content, nil
}

func isDiffableText(content []byte) bool {
	detection := magic.Detect(content)
	return detection.Kind == magic.KindText &&
		(detection.Encoding == "" || detection.Encoding == "utf-8")
}

// generateUnifiedDiff generates a unified diff between two file contents.
// Uses line-based diffing for proper unified diff output.
func generateUnifiedDiff(path string, oldContent, newContent []byte) (string, int, int) {
	return generateSimpleDiff(path, oldContent, newContent)
}

// generateSimpleDiff generates a line-based unified diff.
func generateSimpleDiff(path string, oldContent, newContent []byte) (string, int, int) {
	oldLines := strings.Split(string(oldContent), "\n")
	newLines := strings.Split(string(newContent), "\n")

	var buf strings.Builder
	safePath := sanitizeDiffPath(path)
	fmt.Fprintf(&buf, "--- a/%s\n", safePath)
	fmt.Fprintf(&buf, "+++ b/%s\n", safePath)

	linesAdded := 0
	linesDeleted := 0

	// Find common prefix
	commonPrefix := 0
	maxCommon := len(oldLines)
	if len(newLines) < maxCommon {
		maxCommon = len(newLines)
	}
	for commonPrefix < maxCommon && oldLines[commonPrefix] == newLines[commonPrefix] {
		commonPrefix++
	}

	// Find common suffix
	commonSuffix := 0
	oldEnd := len(oldLines) - 1
	newEnd := len(newLines) - 1
	for commonSuffix < maxCommon-commonPrefix &&
		oldEnd-commonSuffix >= commonPrefix &&
		newEnd-commonSuffix >= commonPrefix &&
		oldLines[oldEnd-commonSuffix] == newLines[newEnd-commonSuffix] {
		commonSuffix++
	}

	// Calculate range
	oldStart := commonPrefix
	oldCount := len(oldLines) - commonPrefix - commonSuffix
	newStart := commonPrefix
	newCount := len(newLines) - commonPrefix - commonSuffix

	if oldCount == 0 && newCount == 0 {
		return "", 0, 0
	}

	// Context lines
	contextBefore := 3
	contextAfter := 3

	hunkOldStart := oldStart - contextBefore
	if hunkOldStart < 0 {
		hunkOldStart = 0
	}

	hunkNewStart := newStart - contextBefore
	if hunkNewStart < 0 {
		hunkNewStart = 0
	}

	// Build hunk
	var hunk strings.Builder

	// Context before
	for i := hunkOldStart; i < oldStart && i < len(oldLines); i++ {
		writeDiffLine(&hunk, ' ', oldLines[i])
	}

	// Deleted lines
	for i := oldStart; i < oldStart+oldCount && i < len(oldLines); i++ {
		writeDiffLine(&hunk, '-', oldLines[i])
		linesDeleted++
	}

	// Added lines
	for i := newStart; i < newStart+newCount && i < len(newLines); i++ {
		writeDiffLine(&hunk, '+', newLines[i])
		linesAdded++
	}

	// Context after
	afterStart := oldStart + oldCount
	for i := 0; i < contextAfter && afterStart+i < len(oldLines); i++ {
		writeDiffLine(&hunk, ' ', oldLines[afterStart+i])
	}

	// Calculate hunk size
	hunkOldCount := (oldStart - hunkOldStart) + oldCount + contextAfter
	hunkNewCount := (newStart - hunkNewStart) + newCount + contextAfter

	// Write hunk header
	fmt.Fprintf(&buf, "@@ -%d,%d +%d,%d @@\n", hunkOldStart+1, hunkOldCount, hunkNewStart+1, hunkNewCount)
	buf.WriteString(hunk.String())

	return buf.String(), linesAdded, linesDeleted
}

// generateAddedDiff generates a diff for a newly added file.
func generateAddedDiff(path string, content []byte) string {
	var buf strings.Builder
	safePath := sanitizeDiffPath(path)
	buf.WriteString("--- /dev/null\n")
	fmt.Fprintf(&buf, "+++ b/%s\n", safePath)

	lines := bytes.Split(content, []byte("\n"))
	fmt.Fprintf(&buf, "@@ -0,0 +1,%d @@\n", len(lines))

	for _, line := range lines {
		buf.WriteByte('+')
		buf.Write(line)
		buf.WriteByte('\n')
	}

	return buf.String()
}

func writeDiffLine(b *strings.Builder, prefix byte, line string) {
	b.WriteByte(prefix)
	b.WriteString(line)
	b.WriteByte('\n')
}

var diffPathReplacer = strings.NewReplacer("\n", "", "\r", "")

func sanitizeDiffPath(path string) string {
	return diffPathReplacer.Replace(path)
}

// countLines counts the number of lines in content. bufio.Scanner is not
// used here because it silently stops on any line longer than 64 KiB
// (minified JS, source maps) and returns a short count.
func countLines(content []byte) int {
	if len(content) == 0 {
		return 0
	}
	n := bytes.Count(content, []byte{'\n'})
	if content[len(content)-1] != '\n' {
		n++
	}
	return n
}

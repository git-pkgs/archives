package archives

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // apk-tools identifies file hashes by length, SHA-1 included
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"strings"
	"time"

	"github.com/git-pkgs/archives/adb"
)

// Field IDs of the package schema, from apk-tools' apk_adb.h.
const (
	apkPackagePaths = 2

	apkDirName  = 1
	apkDirACL   = 2
	apkDirFiles = 3

	apkFileName   = 1
	apkFileACL    = 2
	apkFileSize   = 3
	apkFileMTime  = 4
	apkFileHashes = 5
	apkFileTarget = 6

	apkACLMode = 1
)

// Unix file type and mode bits, which apk-tools stores as they are.
const (
	unixFIFO    = 0x1000
	unixChar    = 0x2000
	unixBlock   = 0x6000
	unixRegular = 0x8000
	unixSymlink = 0xa000

	unixSetuid = 0o4000
	unixSetgid = 0o2000
	unixSticky = 0o1000
)

const (
	apkDataHeaderSize = 8 // path and file index, counted from 1
	apkTargetTypeSize = 2 // file type before a link target or device number
	apkDeviceSize     = 8

	// apkMaxPath is PATH_MAX on Linux. Values in the tree can be shared, so
	// without a limit a small package could repeat a very long name.
	apkMaxPath = 4096

	// apkMaxTree bounds the metadata held in memory. The other stream limits
	// only cover entry bodies and compressed input.
	apkMaxTree = 16 << 20
)

// apkStream reads an Alpine v3 package. The tree lists directories with their
// files, then each regular file with content has a data block, in tree order.
// Package metadata and scripts are not files, so they are not listed.
type apkStream struct {
	ctx    context.Context
	reader *adb.Reader
	paths  adb.Array
	files  adb.Array // of the current directory
	path   int       // number of directories started
	file   int       // number of its files returned
	dir    string    // current directory with a trailing slash, empty for the root

	name   string    // file whose content is being read
	digest hash.Hash // nil if there is no content left to verify
	want   []byte
}

func newAPKStream(ctx context.Context, content io.Reader, options StreamOptions) (*apkStream, error) {
	reader, err := adb.NewReader(content, adb.Options{MaxDecompressedBytes: options.MaxExpandedBytes, MaxTreeBytes: apkMaxTree})
	if err != nil {
		return nil, err
	}
	s := &apkStream{ctx: ctx, reader: reader}
	if reader.Schema() != adb.SchemaPackage {
		err = fmt.Errorf("%w: ADB file is not a package (schema %#x)", errors.ErrUnsupported, uint32(reader.Schema()))
	} else {
		s.paths, err = apkArray(reader.Root(), apkPackagePaths)
	}
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	return s, nil
}

func apkArray(object adb.Value, field int) (adb.Array, error) {
	o, err := object.Object()
	if err != nil {
		return adb.Array{}, err
	}
	return o.Field(field).Array()
}

func (s *apkStream) Next() (*StreamEntry, error) {
	if s.digest != nil {
		if _, err := io.Copy(io.Discard, contextReader{ctx: s.ctx, reader: s}); err != nil {
			return nil, err
		}
	}
	for {
		if s.file < s.files.Len() {
			s.file++
			return s.nextFile()
		}
		if s.path == s.paths.Len() {
			return nil, s.finish()
		}
		// Root directories without files return no entry, so many of them
		// would keep this loop away from the check in Stream.Next.
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := s.nextDir()
		if entry != nil || err != nil {
			return entry, err
		}
	}
}

// nextDir returns a nil entry for the root directory, as TAR packages do not
// list it.
func (s *apkStream) nextDir() (*StreamEntry, error) {
	dir, err := s.paths.Item(s.path).Object()
	if err != nil {
		return nil, err
	}
	s.path++
	s.file = 0
	if s.files, err = dir.Field(apkDirFiles).Array(); err != nil {
		return nil, err
	}
	name, err := dir.Field(apkDirName).Bytes()
	if err != nil {
		return nil, err
	}
	if len(name) == 0 {
		s.dir = ""
		return nil, nil
	}
	if len(name) >= apkMaxPath {
		return nil, apkPathTooLong(len(name))
	}
	for element := range strings.SplitSeq(string(name), "/") {
		if !validAPKFilename(element) {
			return nil, fmt.Errorf("%w: unsafe path %q", adb.ErrFormat, name)
		}
	}
	s.dir = string(name) + "/"
	mode, hasMode, err := apkMode(dir.Field(apkDirACL))
	if err != nil {
		return nil, err
	}
	return &StreamEntry{FileInfo: FileInfo{
		Path: s.dir, Name: extractName(s.dir), IsDir: true,
		Mode: uint32(fs.ModeDir | mode), HasMode: hasMode,
	}}, nil
}

func (s *apkStream) nextFile() (*StreamEntry, error) {
	file, err := s.files.Item(s.file - 1).Object()
	if err != nil {
		return nil, err
	}
	name, err := file.Field(apkFileName).Bytes()
	if err != nil {
		return nil, err
	}
	if len(s.dir)+len(name) >= apkMaxPath {
		return nil, apkPathTooLong(len(s.dir) + len(name))
	}
	if !validAPKFilename(string(name)) {
		return nil, fmt.Errorf("%w: unsafe file name %q in %q", adb.ErrFormat, name, s.dir)
	}
	path := s.dir + string(name)
	mode, hasMode, err := apkMode(file.Field(apkFileACL))
	if err != nil {
		return nil, err
	}
	modified, err := file.Field(apkFileMTime).Uint()
	if err != nil {
		return nil, err
	}
	entry := &StreamEntry{FileInfo: FileInfo{
		Path: path, Name: path[len(s.dir):], ModTime: time.Unix(int64(modified), 0), //nolint:gosec // seconds as a signed value
		Mode: uint32(mode), HasMode: hasMode,
	}}

	target, err := file.Field(apkFileTarget).Bytes()
	if err != nil {
		return nil, err
	}
	if target != nil {
		// Links and devices have no data block. The size apk-tools records for
		// a link is that of its target.
		if err := setAPKTarget(entry, target); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return entry, nil
	}

	size, err := file.Field(apkFileSize).Uint()
	if err != nil {
		return nil, err
	}
	if size > math.MaxInt64-apkDataHeaderSize {
		return nil, fmt.Errorf("%w: %s has size %d", adb.ErrFormat, path, size)
	}
	entry.Size = int64(size)
	hashes, err := file.Field(apkFileHashes).Bytes()
	if err != nil {
		return nil, err
	}
	digest, err := apkDigest(hashes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if entry.Size == 0 { // no data block
		if !bytes.Equal(digest.Sum(nil), hashes) {
			return nil, apkHashError(path)
		}
		return entry, nil
	}
	if err := s.openData(path, entry.Size); err != nil {
		return nil, err
	}
	s.name, s.digest, s.want = path, digest, hashes
	return entry, nil
}

// openData moves to the data block that must hold the current file.
func (s *apkStream) openData(path string, size int64) error {
	block, err := s.nextData()
	if err == io.EOF {
		return fmt.Errorf("%w: no data block for %s: %w", adb.ErrFormat, path, io.ErrUnexpectedEOF)
	}
	if err != nil {
		return err
	}
	if block.Size != apkDataHeaderSize+size {
		return fmt.Errorf("%w: data block of %d bytes for %s, want %d", adb.ErrFormat, block.Size, path, apkDataHeaderSize+size)
	}
	var header [apkDataHeaderSize]byte
	if _, err := io.ReadFull(s.reader, header[:]); err != nil {
		return err
	}
	pathIndex, fileIndex := binary.LittleEndian.Uint32(header[:]), binary.LittleEndian.Uint32(header[4:])
	if int64(pathIndex) != int64(s.path) || int64(fileIndex) != int64(s.file) {
		return fmt.Errorf("%w: data block is for file %d/%d, want %d/%d (%s)", adb.ErrFormat, pathIndex, fileIndex, s.path, s.file, path)
	}
	return nil
}

// nextData skips signature blocks. adb.Reader rejects any after a data block.
func (s *apkStream) nextData() (adb.Block, error) {
	for {
		block, err := s.reader.Next()
		if err != nil || block.Type == adb.BlockData {
			return block, err
		}
	}
}

// finish returns io.EOF if no data block is left.
func (s *apkStream) finish() error {
	_, err := s.nextData()
	if err == nil {
		return fmt.Errorf("%w: data block without a file", adb.ErrFormat)
	}
	return err
}

func (s *apkStream) Read(p []byte) (int, error) {
	if s.digest == nil {
		return 0, io.EOF
	}
	n, err := s.reader.Read(p)
	_, _ = s.digest.Write(p[:n])
	if err == io.EOF {
		if !bytes.Equal(s.digest.Sum(nil), s.want) {
			return n, apkHashError(s.name)
		}
		s.digest = nil
	}
	return n, err
}

func (s *apkStream) Close() error { return s.reader.Close() }

// validAPKFilename applies the rules of apk-tools, which rejects a package
// with an unsafe name.
func validAPKFilename(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsFunc(name, func(r rune) bool {
		return r < ' ' || r == 0x7f || r == '/'
	})
}

func apkMode(acl adb.Value) (mode fs.FileMode, recorded bool, err error) {
	o, err := acl.Object()
	if err != nil {
		return 0, false, err
	}
	bits, err := o.Field(apkACLMode).Uint()
	if err != nil {
		return 0, false, err
	}
	mode = fs.FileMode(bits) & fs.ModePerm //nolint:gosec // masked
	if bits&unixSetuid != 0 {
		mode |= fs.ModeSetuid
	}
	if bits&unixSetgid != 0 {
		mode |= fs.ModeSetgid
	}
	if bits&unixSticky != 0 {
		mode |= fs.ModeSticky
	}
	return mode, !acl.IsNull(), nil
}

// setAPKTarget reads the target of a link or the number of a device.
func setAPKTarget(entry *StreamEntry, target []byte) error {
	if len(target) < apkTargetTypeSize || len(target) >= apkTargetTypeSize+apkMaxPath {
		return fmt.Errorf("%w: link target of %d bytes", adb.ErrFormat, len(target))
	}
	fileType, target := binary.LittleEndian.Uint16(target), target[apkTargetTypeSize:]
	var mode fs.FileMode
	switch fileType {
	case unixSymlink:
		mode = fs.ModeSymlink
	case unixRegular:
		// As for TAR, hard links name another path and have no body.
		mode = fs.ModeIrregular
		entry.IsHardlink = true
	case unixBlock:
		mode = fs.ModeDevice
	case unixChar:
		mode = fs.ModeDevice | fs.ModeCharDevice
	case unixFIFO:
		mode = fs.ModeNamedPipe
	default:
		return fmt.Errorf("%w: unknown file type %#x", adb.ErrFormat, fileType)
	}
	entry.Mode |= uint32(mode)
	if entry.IsHardlink {
		// apk mkpkg writes "./name" for a file in the root directory.
		entry.Linkname = strings.TrimPrefix(string(target), "./")
	} else if fileType == unixSymlink {
		entry.Linkname = string(target)
	} else if len(target) != apkDeviceSize {
		return fmt.Errorf("%w: device number of %d bytes", adb.ErrFormat, len(target))
	}
	return nil
}

//nolint:ireturn // the algorithm depends on the recorded hash
func apkDigest(want []byte) (hash.Hash, error) {
	switch len(want) {
	case sha1.Size:
		return sha1.New(), nil //nolint:gosec // see the import
	case sha256.Size:
		return sha256.New(), nil
	case sha512.Size:
		return sha512.New(), nil
	default:
		return nil, fmt.Errorf("%w: unknown hash of %d bytes", adb.ErrFormat, len(want))
	}
}

func apkPathTooLong(size int) error {
	return fmt.Errorf("%w: path of %d bytes", adb.ErrFormat, size)
}

func apkHashError(path string) error {
	return fmt.Errorf("%w: content of %s does not match its hash", adb.ErrFormat, path)
}

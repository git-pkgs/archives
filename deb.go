package archives

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

const (
	arMagic      = "!<arch>\n"
	arHeaderSize = 60
	arHeaderEnd  = "`\n"
	debControl   = "control.tar"
	debData      = "data.tar"
	debPrefix    = "DEBIAN/"
)

// openDeb reads a Debian binary package: an ar archive whose members are
// debian-binary, control.tar.* and data.tar.*. The reader presents the data
// tarball as the root tree and the control tarball under DEBIAN/, the layout
// of dpkg-deb -R, merged into one tarReader the way a .conda package is.
// raw stays the outer .deb so Hash matches the digest the archive publishes.
func openDeb(raw []byte) (*tarReader, error) {
	members, err := readArMembers(raw)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 || members[0].name != "debian-binary" {
		return nil, fmt.Errorf("deb package must start with a debian-binary member")
	}
	if !bytes.HasPrefix(members[0].data, []byte("2.")) {
		return nil, fmt.Errorf("unsupported deb format version %q", strings.TrimSpace(string(members[0].data)))
	}

	var control, data *arMember
	for i := range members {
		switch {
		case control == nil && isDebTar(members[i].name, debControl):
			control = &members[i]
		case data == nil && isDebTar(members[i].name, debData):
			data = &members[i]
		}
	}
	if control == nil || data == nil {
		return nil, fmt.Errorf("deb package needs both a %s and a %s member", debControl, debData)
	}

	var files []tarFileEntry
	var total int64
	for _, part := range []struct {
		member *arMember
		prefix string
	}{{data, ""}, {control, debPrefix}} {
		compression, err := debCompression(part.member.name)
		if err != nil {
			return nil, err
		}
		tr, err := openTarWithInitialEntryCount(part.member.data, compression, len(members)+len(files))
		if err != nil {
			return nil, fmt.Errorf("opening %s: %w", part.member.name, err)
		}
		for _, entry := range tr.files {
			total += int64(len(entry.data))
			entry, keep := debEntry(entry, part.prefix)
			if keep {
				files = append(files, entry)
			}
		}
		if total > maxDecompressedSize {
			return nil, fmt.Errorf("%w: exceeds %d bytes", ErrDecompressLimit, maxDecompressedSize)
		}
	}

	index := make(map[string]int, len(files))
	for i, f := range files {
		if _, seen := index[f.info.Path]; !seen {
			index[f.info.Path] = i
		}
	}
	return &tarReader{raw: raw, files: files, index: index}, nil
}

// debEntry gives an entry the path dpkg-deb -R would extract it to: without
// the leading "./" of the tarball, under prefix. The "." entry for the root is dropped.
func debEntry(entry tarFileEntry, prefix string) (tarFileEntry, bool) {
	name := strings.TrimPrefix(entry.info.Path, "./")
	if name == "" || name == "." || name == "./" {
		return entry, false
	}
	entry.info.Path = prefix + name
	entry.info.Name = extractName(entry.info.Path)
	return entry, true
}

func isDebTar(name, base string) bool {
	return name == base || strings.HasPrefix(name, base+".")
}

func debCompression(name string) (string, error) {
	switch {
	case strings.HasSuffix(name, ".tar"):
		return "", nil
	case strings.HasSuffix(name, ".gz"):
		return compressionGzip, nil
	case strings.HasSuffix(name, ".bz2"):
		return compressionBzip2, nil
	case strings.HasSuffix(name, ".xz"):
		return compressionXZ, nil
	case strings.HasSuffix(name, ".zst"):
		return compressionZstd, nil
	}
	return "", fmt.Errorf("unsupported deb member compression: %s", name)
}

type arMember struct {
	name string
	data []byte
}

// readArMembers parses the common ar format: an 8 byte magic, then for each
// member a 60 byte ASCII header and its data, padded to an even length. Member
// data aliases raw. Long GNU names ("//" and "/N") are not needed for the three
// members of a deb and are reported rather than guessed at.
func readArMembers(raw []byte) ([]arMember, error) {
	if !bytes.HasPrefix(raw, []byte(arMagic)) {
		return nil, fmt.Errorf("not an ar archive")
	}
	var members []arMember
	for off := len(arMagic); off < len(raw); {
		if err := checkArchiveEntryCount(len(members) + 1); err != nil {
			return nil, err
		}
		if len(raw)-off < arHeaderSize {
			return nil, fmt.Errorf("truncated ar header at offset %d", off)
		}
		header := raw[off : off+arHeaderSize]
		if string(header[58:60]) != arHeaderEnd {
			return nil, fmt.Errorf("bad ar header at offset %d", off)
		}
		name := strings.TrimRight(string(header[:16]), " ")
		if name == "//" || (strings.HasPrefix(name, "/") && len(name) > 1) || strings.HasPrefix(name, "#1/") {
			return nil, fmt.Errorf("unsupported ar member name %q", name)
		}
		name = strings.TrimSuffix(name, "/")
		size, err := strconv.ParseInt(strings.TrimRight(string(header[48:58]), " "), 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("bad ar member size at offset %d", off)
		}
		off += arHeaderSize
		if size > int64(len(raw)-off) {
			return nil, fmt.Errorf("ar member %q is truncated", name)
		}
		if size > maxDecompressedSize {
			return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrDecompressLimit, name, maxDecompressedSize)
		}
		members = append(members, arMember{name: name, data: raw[off : off+int(size)]})
		off += int(size)
		if size%2 == 1 && off < len(raw) {
			off++
		}
	}
	return members, nil
}

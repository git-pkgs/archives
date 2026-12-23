package archives

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"strings"
)

const (
	tarBlockSize   = 512
	tarTrailerSize = 2 * tarBlockSize
)

type tarStream struct {
	reader *tar.Reader
	closer io.Closer
	// consumed is set for content that may be an Alpine package.
	consumed *countingReader
	started  bool
	alpine   bool
}

// countingReader tracks the bytes read and the run of zero bytes ending them.
type countingReader struct {
	r     io.Reader
	n     int64
	zeros int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	i := n
	for i > 0 && p[i-1] == 0 {
		i--
	}
	if i > 0 {
		c.zeros = 0
	}
	c.zeros += int64(n - i)
	return n, err
}

// newAlpineTarStream requires the end-of-archive marker when the first entry
// is an Alpine signature or .PKGINFO. The signature and control gzip members
// of a package have no marker, so archive/tar reads a package cut between
// members as complete.
func newAlpineTarStream(r io.Reader, closer io.Closer) *tarStream {
	consumed := &countingReader{r: r}
	return &tarStream{reader: tar.NewReader(consumed), closer: closer, consumed: consumed}
}

func (t *tarStream) nextHeader() (*tar.Header, error) {
	if !t.alpine {
		h, err := t.reader.Next()
		if err == nil && t.consumed != nil && !t.started {
			t.alpine = h.Name == ".PKGINFO" || strings.HasPrefix(h.Name, ".SIGN.")
		}
		t.started = true
		return h, err
	}
	// Drain the body so the bytes counted below are only padding and headers.
	if _, err := io.Copy(io.Discard, t.reader); err != nil {
		return nil, err
	}
	before := t.consumed.n
	h, err := t.reader.Next()
	if err != io.EOF {
		return h, err
	}
	// The marker is two zero blocks after at most one block of padding. A
	// hidden extension header read in the same call adds a block or more.
	read := t.consumed.n - before
	if t.consumed.zeros < tarTrailerSize || read < tarTrailerSize || read >= tarTrailerSize+tarBlockSize {
		return nil, fmt.Errorf("alpine package has no end-of-archive marker: %w", io.ErrUnexpectedEOF)
	}
	return nil, io.EOF
}

func newTarStream(ctx context.Context, content io.Reader, compression string) (*tarStream, error) {
	r, closer, err := tarContentReader(contextReader{ctx: ctx, reader: content}, compression)
	if err != nil {
		return nil, err
	}
	return &tarStream{reader: tar.NewReader(contextReader{ctx: ctx, reader: r}), closer: closer}, nil
}

func (t *tarStream) Next() (*StreamEntry, error) {
	for {
		h, err := t.nextHeader()
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		return &StreamEntry{
			FileInfo: fileInfoFromTar(h), Linkname: h.Linkname,
			IsHardlink: h.Typeflag == tar.TypeLink,
		}, nil
	}
}

func (t *tarStream) Read(p []byte) (int, error) {
	return t.reader.Read(p)
}

func (t *tarStream) Close() error {
	t.reader = nil
	if t.closer != nil {
		return t.closer.Close()
	}
	return nil
}

func containerOptions(options StreamOptions) StreamOptions {
	options.MaxEntryBytes = options.MaxInputBytes
	options.MaxExpandedBytes = options.MaxInputBytes
	return options
}

func newContainerTar(ctx context.Context, content io.Reader, options StreamOptions) *Stream {
	return &Stream{
		ctx:     ctx,
		source:  &tarStream{reader: tar.NewReader(contextReader{ctx: ctx, reader: content})},
		options: containerOptions(options),
	}
}

type nestedTarStream struct {
	outer  *Stream
	inner  *tarStream
	member string
	kind   string
}

func (g *nestedTarStream) Next() (*StreamEntry, error) {
	if g.inner == nil {
		for {
			entry, err := g.outer.Next()
			if err == io.EOF {
				return nil, fmt.Errorf("%s not found in %s", g.member, g.kind)
			}
			if err != nil {
				return nil, err
			}
			if entry.Path != g.member {
				continue
			}
			g.inner, err = newTarStream(g.outer.ctx, g.outer, compressionGzip)
			if err != nil {
				return nil, fmt.Errorf("opening %s: %w", g.member, err)
			}
			break
		}
	}
	return g.inner.Next()
}

func (g *nestedTarStream) Read(p []byte) (int, error) {
	if g.inner == nil {
		return 0, io.EOF
	}
	return g.inner.Read(p)
}

func (g *nestedTarStream) Close() error {
	var err error
	if g.inner != nil {
		err = g.inner.Close()
	}
	outerErr := g.outer.Close()
	if err != nil {
		return err
	}
	return outerErr
}

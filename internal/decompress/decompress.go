// Package decompress holds the decoder limits shared by archives and adb.
package decompress

import (
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

// ErrLimit is exported by archives and adb as ErrDecompressLimit.
var ErrLimit = errors.New("decompressed content exceeds size limit")

// maxZstdWindow is the largest window a zstd frame may declare. The decoder
// allocates the declared window, up to 512 MiB by default; zstd --ultra -22
// uses 128 MiB.
const maxZstdWindow = 128 << 20

// NewZstdReader reports a frame over maxZstdWindow as ErrLimit.
func NewZstdReader(r io.Reader) (io.ReadCloser, error) {
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxZstdWindow))
	if err != nil {
		return nil, err
	}
	return zstdReader{dec}, nil
}

type zstdReader struct{ dec *zstd.Decoder }

func (z zstdReader) Read(p []byte) (int, error) {
	n, err := z.dec.Read(p)
	if errors.Is(err, zstd.ErrWindowSizeExceeded) || errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		err = fmt.Errorf("%w: %w", ErrLimit, err)
	}
	return n, err
}

func (z zstdReader) Close() error {
	z.dec.Close()
	return nil
}

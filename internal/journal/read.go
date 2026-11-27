package journal

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
)

// maxFrame bounds a frame read from a file: a corrupt length must not allocate gigabytes.
const maxFrame = 64 << 20

// ErrKey is a frame that does not open with the key: the wrong key, or a damaged frame whose CRC still matched.
var ErrKey = errors.New("journal: a frame does not open with this key")

// Read calls f with every record of a segment, in order. A torn last frame (a crash while it was being
// written) ends the segment without an error and is reported in torn; any other damage is an error.
func Read(r io.Reader, key []byte, f func(rec []byte) error) (torn bool, err error) {
	if len(key) != 32 {
		return false, errors.New("journal: the key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return false, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return false, err
	}
	br := bufio.NewReader(r)
	var head [8]byte
	for {
		if _, err := io.ReadFull(br, head[:]); err != nil {
			if err == io.EOF {
				return false, nil
			}
			return true, nil // a header cut short: the last frame was torn
		}
		n := binary.BigEndian.Uint32(head[0:4])
		if n < uint32(aead.NonceSize()+aead.Overhead()) || n > maxFrame {
			if _, err := br.Peek(1); err == io.EOF {
				return true, nil
			}
			return false, errors.New("journal: a damaged frame in the middle of the segment")
		}
		rest := make([]byte, n)
		if _, err := io.ReadFull(br, rest); err != nil {
			return true, nil
		}
		if crc32.ChecksumIEEE(rest) != binary.BigEndian.Uint32(head[4:8]) {
			// a torn frame can only be the last one; anything after it means damage in the middle
			if _, err := br.Peek(1); err == io.EOF {
				return true, nil
			}
			return false, errors.New("journal: a damaged frame in the middle of the segment")
		}
		ns := aead.NonceSize()
		z, err := aead.Open(nil, rest[:ns], rest[ns:], nil)
		if err != nil {
			return false, ErrKey
		}
		zr, err := gzip.NewReader(bytes.NewReader(z))
		if err != nil {
			return false, err
		}
		plain, err := io.ReadAll(io.LimitReader(zr, 16*maxFrame+1))
		_ = zr.Close()
		if err != nil {
			return false, err
		}
		if len(plain) > 16*maxFrame {
			return false, errors.New("journal: decompressed frame exceeds size limit")
		}
		for len(plain) > 0 {
			i := bytes.IndexByte(plain, '\n')
			if i < 0 {
				i = len(plain)
			}
			if i > 0 {
				if err := f(plain[:i]); err != nil {
					return false, err
				}
			}
			plain = plain[min(i+1, len(plain)):]
		}
	}
}

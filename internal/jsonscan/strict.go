package jsonscan

import (
	"encoding/json"
	"errors"
	"io"
)

// ErrTrailing is returned when anything but the end of input follows the JSON value.
var ErrTrailing = errors.New("unexpected data after the JSON value")

// DecodeStrict decodes one JSON value from r into v for owner-written input (config, profiles, limits,
// admin bodies): unknown fields are refused, and only the end of input may follow the value. Decoder.More
// is not that check: it is false before a stray } or ] (BUG-80), and each site that copied the pattern
// by hand could forget it (BUG-89).
func DecodeStrict(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrTrailing
	}
	return nil
}

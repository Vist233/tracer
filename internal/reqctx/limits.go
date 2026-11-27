package reqctx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Limits are what one key may use (D-59): requests and tokens per minute, requests open at once. Zero means no
// limit. Models adds limits for one model on top of the key's own: both apply.
type Limits struct {
	RPM         int64             `json:"rpm"`
	TPM         int64             `json:"tpm"`
	Concurrency int64             `json:"concurrency"`
	Models      map[string]Limits `json:"models"`
}

// ParseLimits reads a key's limits, written {"rpm":60,"tpm":100000,"concurrency":5,"models":{"m":{"rpm":10}}}.
// Empty or {} is no limit. Unknown members, negative numbers and models inside models are refused, so a typo
// never silently means "no limit". It runs when keys are created and when a snapshot is loaded, never per request.
func ParseLimits(b []byte) (Limits, error) {
	var l Limits
	if len(bytes.TrimSpace(b)) == 0 {
		return l, nil
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&l); err != nil {
		return Limits{}, fmt.Errorf("limits: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return Limits{}, fmt.Errorf("limits: unexpected data after JSON value")
	}
	if err := l.check(true); err != nil {
		return Limits{}, err
	}
	return l, nil
}

func (l Limits) check(top bool) error {
	if l.RPM < 0 || l.TPM < 0 || l.Concurrency < 0 {
		return fmt.Errorf("limits: rpm, tpm and concurrency must not be negative")
	}
	if !top && l.Models != nil {
		return fmt.Errorf("limits: models cannot have models")
	}
	for name, m := range l.Models {
		if name == "" {
			return fmt.Errorf("limits: empty model name")
		}
		if err := m.check(false); err != nil {
			return fmt.Errorf("model %q: %w", name, err)
		}
	}
	return nil
}

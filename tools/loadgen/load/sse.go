package load

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// The load generator has its own SSE reader on purpose: sharing the gateway's would let one parser
// bug hide on both sides (D-45).

var errStreamEnded = errors.New("stream ended without [DONE]")

type chunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		Details          struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *chunk) hasContent() bool {
	for i := range c.Choices {
		d := &c.Choices[i].Delta
		if d.Content != "" || d.Reasoning != "" || d.ReasoningContent != "" {
			return true
		}
	}
	return false
}

// readSSE calls fn for every event's data until [DONE], the end of the stream or an error.
func readSSE(r *bufio.Reader, fn func(data []byte) error) error {
	var data []byte
	has := false
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				return errStreamEnded
			}
			return err
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if has {
				if bytes.Equal(data, []byte("[DONE]")) {
					return nil
				}
				if err := fn(data); err != nil {
					return err
				}
			}
			data, has = data[:0], false
			continue
		}
		if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if has {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(v, []byte(" "))...)
			has = true
		}
	}
}

func decode(data []byte) (c chunk, err error) {
	err = json.Unmarshal(data, &c)
	return c, err
}

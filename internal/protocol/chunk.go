package protocol

import (
	"strconv"

	"github.com/Vist233/tracer/internal/jsonscan"
)

// Usage is the token accounting an upstream reports.
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	CachedTokens     int64 // prompt_tokens_details.cached_tokens
	ReasoningTokens  int64 // completion_tokens_details.reasoning_tokens
}

// Chunk is what the gateway learns from one stream event (or a whole non-stream response).
type Chunk struct {
	HasUsage     bool
	Usage        Usage
	FinishReason string
	Choices      int    // number of entries in choices (0 for a usage-only event)
	HasContent   bool   // some choice's delta (or message) carries content, reasoning or tool calls
	Err          *Error // the upstream sent an error object
}

// ClassifyChunk reads an event's data, or a non-stream response body, with one structural scan of
// its top-level members (D-42). Only "usage", "choices" and "error" at the top level count, so
// text the model writes, or a "usage" key nested elsewhere, can never be mistaken for them.
// On an error it returns no facts at all: half of a cut event must not be recorded as usage or as
// a finished answer (BUG-20).
func ClassifyChunk(data []byte) (Chunk, error) {
	c, err := classify(data)
	if err != nil {
		return Chunk{}, err
	}
	return c, nil
}

func classify(data []byte) (Chunk, error) {
	var c Chunk
	s := jsonscan.New(data)
	if err := s.Object(); err != nil {
		return c, err
	}
	for {
		key, ok, _, err := s.Key()
		if err != nil {
			return c, err
		}
		if !ok {
			break
		}
		switch string(key) {
		case "usage":
			if s.Peek() == jsonscan.ObjectKind {
				c.HasUsage = true
				err = readUsage(s, &c.Usage)
			} else {
				_, _, err = s.Skip()
			}
		case "choices":
			if s.Peek() == jsonscan.ArrayKind {
				err = readChoices(s, data, &c)
			} else {
				_, _, err = s.Skip()
			}
		case "error":
			if s.Peek() == jsonscan.ObjectKind {
				c.Err, err = readError(s, data)
			} else {
				_, _, err = s.Skip()
			}
		default:
			_, _, err = s.Skip()
		}
		if err != nil {
			return c, err
		}
	}
	return c, s.End()
}

func readUsage(s *jsonscan.Scanner, u *Usage) error {
	return members(s, func(k string) error {
		var err error
		switch k {
		case "prompt_tokens":
			u.PromptTokens, err = intOrSkip(s)
		case "completion_tokens":
			u.CompletionTokens, err = intOrSkip(s)
		case "total_tokens":
			u.TotalTokens, err = intOrSkip(s)
		case "prompt_tokens_details":
			err = detail(s, "cached_tokens", &u.CachedTokens)
		case "completion_tokens_details":
			err = detail(s, "reasoning_tokens", &u.ReasoningTokens)
		default:
			_, _, err = s.Skip()
		}
		return err
	})
}

func detail(s *jsonscan.Scanner, name string, dst *int64) error {
	if s.Peek() != jsonscan.ObjectKind {
		_, _, err := s.Skip()
		return err
	}
	return members(s, func(k string) error {
		if k == name {
			v, err := intOrSkip(s)
			*dst = v
			return err
		}
		_, _, err := s.Skip()
		return err
	})
}

func readChoices(s *jsonscan.Scanner, data []byte, c *Chunk) error {
	if err := s.Array(); err != nil {
		return err
	}
	for {
		more, err := s.Elem()
		if err != nil || !more {
			return err
		}
		c.Choices++
		if s.Peek() != jsonscan.ObjectKind {
			if _, _, err := s.Skip(); err != nil {
				return err
			}
			continue
		}
		err = members(s, func(k string) error {
			switch k {
			case "finish_reason":
				if s.Peek() == jsonscan.String {
					a, b, _, err := s.Str()
					c.FinishReason = string(data[a:b])
					return err
				}
			case "delta", "message":
				if s.Peek() == jsonscan.ObjectKind {
					return members(s, func(k string) error {
						switch k {
						case "content", "reasoning_content", "reasoning":
							if s.Peek() == jsonscan.String {
								a, b, _, err := s.Str()
								c.HasContent = c.HasContent || b > a
								return err
							}
						case "tool_calls":
							if s.Peek() == jsonscan.ArrayKind {
								a, b, err := s.Skip()
								c.HasContent = c.HasContent || b-a > 2
								return err
							}
						}
						_, _, err := s.Skip()
						return err
					})
				}
			}
			_, _, err := s.Skip()
			return err
		})
		if err != nil {
			return err
		}
	}
}

func readError(s *jsonscan.Scanner, data []byte) (*Error, error) {
	e := &Error{Status: 502, Code: CodeUpstream}
	err := members(s, func(k string) error {
		switch k {
		case "message":
			if s.Peek() == jsonscan.String {
				a, b, esc, err := s.Str()
				if esc {
					dec, _ := jsonscan.Unescape(nil, data[a:b])
					e.Message = string(dec)
				} else {
					e.Message = string(data[a:b])
				}
				return err
			}
		}
		_, _, err := s.Skip()
		return err
	})
	if e.Message == "" {
		e.Message = "upstream error"
	}
	return e, err
}

// members walks an object, calling f for each key with the scanner positioned at the value.
// f must consume the value.
func members(s *jsonscan.Scanner, f func(key string) error) error {
	if err := s.Object(); err != nil {
		return err
	}
	for {
		key, ok, _, err := s.Key()
		if err != nil || !ok {
			return err
		}
		if err := f(string(key)); err != nil {
			return err
		}
	}
}

// intOrSkip reads a token count. Some providers send counts as decimals ("10.0"); those are
// accepted (truncated) instead of losing the whole usage record. Anything else counts as 0.
func intOrSkip(s *jsonscan.Scanner) (int64, error) {
	if s.Peek() != jsonscan.Number {
		_, _, err := s.Skip()
		return 0, err
	}
	a, b, err := s.Number()
	if err != nil {
		return 0, err
	}
	f, perr := strconv.ParseFloat(string(s.Bytes(a, b)), 64)
	if perr != nil || f < 0 || f > 1<<53 {
		return 0, nil
	}
	return int64(f), nil
}

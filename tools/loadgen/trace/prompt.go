package trace

import "math/rand/v2"

// Prompt text is made from 4-byte words, so the mock (tokens = bytes ÷ 4) counts exactly In tokens:
// 4 tokens for the message, 2 for the rendered role marker, the rest content. A real tokenizer
// counts differently; results against real backends use the reported usage.
const (
	overheadTokens = 6
	// MinInput is the smallest prompt that still has one content token.
	MinInput = overheadTokens + 1
)

const letters = "abcdefghijklmnopqrstuvwxyz"

// AppendPrompt appends the prompt of r to dst: the text of each shared block, then text unique to
// this request. Block text depends only on the block id, so equal block lists give equal prefixes.
func AppendPrompt(dst []byte, r Request, blockTokens int, unique uint64) []byte {
	left := r.In - overheadTokens
	for _, b := range r.Blocks {
		n := min(left, blockTokens)
		dst = appendWords(dst, n, uint64(b), 1)
		left -= n
	}
	if left > 0 {
		dst = appendWords(dst, left, unique, 2)
	}
	return dst
}

func appendWords(dst []byte, n int, seed, stream uint64) []byte {
	rnd := rand.NewPCG(seed, stream)
	for range n {
		v := rnd.Uint64()
		dst = append(dst, ' ', letters[v%26], letters[(v>>8)%26], letters[(v>>16)%26])
	}
	return dst
}

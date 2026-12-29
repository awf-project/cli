package tokenizer

// CountApproximateTokens returns an approximate token count using the default
// heuristic of four UTF-8 bytes per token.
func CountApproximateTokens(text string) int {
	return len(text) / 4
}

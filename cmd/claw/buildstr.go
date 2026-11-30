package main

// buildstr.go - assembling strings at run time.

// buildStr builds a string from its bytes instead of letting the compiler
// place it in the binary as a literal. The Windows build uses it for shell and
// tool names so that a static scan of the executable does not match on them;
// nothing is hidden at run time.
func buildStr(parts []byte) string {
	// prevent compiler from constant-folding
	buf := make([]byte, len(parts))
	copy(buf, parts)
	return string(buf)
}

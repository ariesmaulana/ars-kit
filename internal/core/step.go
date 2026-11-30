package core

// IsLastIndex reports whether index is the last valid position in a sequence
// of total elements. A negative index is never the last.
func IsLastIndex(index, total int) bool {
	return index >= 0 && index == total-1
}

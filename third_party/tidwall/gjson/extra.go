package gjson

import (
	"strings"
	"unsafe"
)

func (t Result) ClonedString() string {
	return strings.Clone(t.String())
}

// ParseBytesNoCopy parses json without copying it, unlike ParseBytes, which copies the whole input
// into a new string first.
//
// The returned Result, and every value taken from it, point into json. The caller must follow two rules:
//   - json must never be modified after this call, and must not come from a pooled or reused buffer.
//     Go strings are immutable, so changing the bytes would silently change values already parsed
//     (see the unsafe.String documentation).
//   - Values kept after the response is processed (labels, instance keys, map keys) must use
//     ClonedString, otherwise they keep the whole json alive.
//
// This function is Harvest-only and lives in extra.go so that syncs of gjson.go from upstream keep it.
func ParseBytesNoCopy(json []byte) Result {
	return Parse(unsafe.String(unsafe.SliceData(json), len(json)))
}

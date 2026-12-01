package gjson

import (
	"testing"
	"unsafe"
)

// ParseBytesNoCopy must not copy its input, while ParseBytes and ClonedString must copy.
func TestParseBytesNoCopy_DoesNotCopy(t *testing.T) {
	b := []byte(`{"records":[{"name":"vol1"}],"num_records":1}`)
	name := ParseBytesNoCopy(b).Get("records.0.name")

	start := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	inInput := func(s string) bool {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		return p >= start && p < start+uintptr(len(b))
	}

	if !inInput(name.String()) {
		t.Error("ParseBytesNoCopy should not copy its input")
	}
	if inInput(name.ClonedString()) {
		t.Error("ClonedString should copy")
	}
	if inInput(ParseBytes(b).Get("records.0.name").String()) {
		t.Error("ParseBytes should copy its input")
	}
}

func TestParseBytesNoCopy_NilAndEmpty(t *testing.T) {
	if ParseBytesNoCopy(nil).Exists() {
		t.Error("nil input should not exist")
	}
	if ParseBytesNoCopy([]byte{}).Exists() {
		t.Error("empty input should not exist")
	}
}

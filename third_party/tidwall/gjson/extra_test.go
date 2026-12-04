package gjson

import (
	"bytes"
	"testing"
	"unsafe"

	"github.com/netapp/harvest/v2/assert"
)

// ParseBytesNoCopy must not copy its input, while ParseBytes and ClonedString must copy.
func TestParseBytesNoCopy_DoesNotCopy(t *testing.T) {
	b := []byte(`{"records":[{"name":"vol1"}],"num_records":1}`)
	valPtr := &b[bytes.Index(b, []byte("vol1"))]
	name := ParseBytesNoCopy(b).Get("records.0.name")

	assert.True(t, unsafe.StringData(name.String()) == valPtr)
	assert.False(t, unsafe.StringData(name.ClonedString()) == valPtr)
	assert.False(t, unsafe.StringData(ParseBytes(b).Get("records.0.name").String()) == valPtr)
}

func TestParseBytesNoCopy_NilAndEmpty(t *testing.T) {
	assert.False(t, ParseBytesNoCopy(nil).Exists())
	assert.False(t, ParseBytesNoCopy([]byte{}).Exists())
}

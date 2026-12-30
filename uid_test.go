package pinpoint

import (
	"encoding/base64"
	"encoding/binary"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

var goldenVectors = []struct {
	uuid   string
	base64 string
}{
	{"00000000-0000-0000-0000-000000000000", "AAAAAAAAAAAAAAAAAAAAAA"},
	{"ffffffff-ffff-ffff-ffff-ffffffffffff", "_____________________w"},
	{"12345678-90ab-cdef-1234-567890abcdef", "EjRWeJCrze8SNFZ4kKvN7w"},
	{"00112233-4455-6677-8899-aabbccddeeff", "ABEiM0RVZneImaq7zN3u_w"},
	{"0192f1a0-7e8b-7c3d-9f2e-1a2b3c4d5e6f", "AZLxoH6LfD2fLhorPE1ebw"},
	{"deadbeef-dead-beef-dead-beefdeadbeef", "3q2-796tvu_erb7v3q2-7w"},
}

func TestEncodeUID_GoldenVectors(t *testing.T) {
	for _, v := range goldenVectors {
		u := uuid.MustParse(v.uuid)
		got := encodeUID(u)
		assert.Equal(t, v.base64, got, "encode %s", v.uuid)
		assert.Len(t, got, uidBase64Len, "length of %s", v.uuid)
	}
}

// The layout of Java's TimeRandomTraceIdFactory: 48 bits of epoch millis, then
// 80 bits that are random, every one of them.
func TestNewTransactionIdV2(t *testing.T) {
	const epochMillis = 1795660641403
	var highOr, lowOr uint64
	highAnd, lowAnd := ^uint64(0), ^uint64(0)
	for range 1000 {
		tid := newTransactionIdV2(epochMillis)
		id, err := base64.RawURLEncoding.Strict().DecodeString(tid.AgentId)
		if !assert.NoError(t, err) || !assert.Len(t, id, 16) {
			return
		}
		assert.Equal(t, tid.AgentId+"^2^0", tid.String())
		high, low := binary.BigEndian.Uint64(id), binary.BigEndian.Uint64(id[8:])
		assert.Equal(t, uint64(epochMillis), high>>16)
		highOr, highAnd = highOr|high, highAnd&high
		lowOr, lowAnd = lowOr|low, lowAnd&low
	}
	assert.Equal(t, uint64(0xffff), highOr&0xffff)
	assert.Zero(t, highAnd&0xffff)
	assert.Equal(t, ^uint64(0), lowOr)
	assert.Zero(t, lowAnd)
}

// uidBase64Len is the fixed length of a base64-encoded UUID: 16 bytes encoded
// with URL-safe base64 without padding always yields 22 characters.
const uidBase64Len = 22

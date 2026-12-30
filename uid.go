package pinpoint

import (
	"encoding/base64"
	"encoding/binary"
	"math/rand/v2"

	"github.com/google/uuid"
)

// encodeUID serializes a UUID to its 16-byte network-order layout (most
// significant bits first, big-endian, then the least significant bits) and
// encodes it with RFC 4648 §5 URL-and-filename-safe base64 without padding.
//
// The result is always exactly 22 characters.
func encodeUID(u uuid.UUID) string {
	// u is a [16]byte already in big-endian network order.
	return base64.RawURLEncoding.EncodeToString(u[:])
}

// traceIdV2 is the TraceId.Version of 16-byte transaction ids, and what such an
// id carries in its StartTime field.
const traceIdV2 = 2

// newTransactionIdV2 creates a 16-byte transaction id as Java's
// TimeRandomTraceIdFactory does: 48 bits of epochMillis, then 80 random bits.
func newTransactionIdV2(epochMillis int64) TransactionId {
	var id [16]byte
	binary.BigEndian.PutUint64(id[:8], uint64(epochMillis)<<16|rand.Uint64()&0xffff)
	binary.BigEndian.PutUint64(id[8:], rand.Uint64())
	return TransactionId{AgentId: encodeUID(id), StartTime: traceIdV2}
}

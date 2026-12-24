package repo

import (
	"encoding/binary"
	"maps"
	"math"
	"slices"
	"time"
)

// The binary encoding of format 1 is canonical: one value has one encoding,
// and a decoder refuses any other (an overlong varint, a flag other than 0
// or 1, map keys out of order, bytes left over). So decoding then encoding
// gives back the input, and equal contents give equal bytes and equal IDs.

func appendUvarint(b []byte, v uint64) []byte { return binary.AppendUvarint(b, v) }

func appendBytes(b, v []byte) []byte {
	return append(appendUvarint(b, uint64(len(v))), v...)
}

func appendString(b []byte, s string) []byte {
	return append(appendUvarint(b, uint64(len(s))), s...)
}

// zeroTime encodes the zero time.Time.
const zeroTime = math.MinInt64

// validTime reports whether a time can be encoded: zero, or within the
// range of nanoseconds since 1970 that an int64 holds, with a margin.
func validTime(t time.Time) bool {
	return t.IsZero() || (t.Year() >= 1678 && t.Year() <= 2261)
}

func appendTime(b []byte, t time.Time) []byte {
	v := int64(zeroTime)
	if !t.IsZero() {
		v = t.UnixNano()
	}
	return binary.AppendVarint(b, v)
}

func appendMap(b []byte, m map[string]string) []byte {
	keys := sortedKeys(m)
	b = appendUvarint(b, uint64(len(keys)))
	for _, k := range keys {
		b = appendString(appendString(b, k), m[k])
	}
	return b
}

// reader decodes a canonical encoding; the first error sticks.
type reader struct {
	b   []byte
	err error
}

func (r *reader) fail(what string) {
	if r.err == nil {
		r.err = corrupt(what)
	}
}

func (r *reader) uvarint(bound uint64) uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 || n != len(binary.AppendUvarint(nil, v)) || v > bound {
		r.fail("a number")
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) take(n uint64) []byte {
	if r.err != nil {
		return nil
	}
	if n > uint64(len(r.b)) {
		r.fail("a length")
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) bytes(bound uint64) []byte {
	n := r.uvarint(bound)
	v := r.take(n)
	if v == nil {
		return nil
	}
	return append([]byte(nil), v...)
}

func (r *reader) string(bound uint64) string {
	return string(r.take(r.uvarint(bound)))
}

func (r *reader) byte() byte {
	v := r.take(1)
	if v == nil {
		return 0
	}
	return v[0]
}

func (r *reader) uint32() uint32 {
	v := r.take(4)
	if v == nil {
		return 0
	}
	return binary.BigEndian.Uint32(v)
}

func (r *reader) id() ID {
	var id ID
	copy(id[:], r.take(uint64(len(id))))
	return id
}

func (r *reader) time() time.Time {
	if r.err != nil {
		return time.Time{}
	}
	v, n := binary.Varint(r.b)
	if n <= 0 || n != len(binary.AppendVarint(nil, v)) {
		r.fail("a time")
		return time.Time{}
	}
	r.b = r.b[n:]
	if v == zeroTime {
		return time.Time{}
	}
	t := time.Unix(0, v).UTC()
	if !validTime(t) {
		r.fail("a time")
	}
	return t
}

func (r *reader) stringMap(maxEntries, maxBytes uint64) map[string]string {
	n := r.uvarint(maxEntries)
	if n == 0 || r.err != nil {
		return nil
	}
	m := make(map[string]string, n)
	last := ""
	for i := range n {
		k := r.string(maxBytes)
		v := r.string(maxBytes)
		if r.err != nil {
			return nil
		}
		if i > 0 && k <= last {
			r.fail("map keys out of order")
			return nil
		}
		m[k], last = v, k
	}
	return m
}

// end checks that nothing is left.
func (r *reader) end() error {
	if r.err == nil && len(r.b) != 0 {
		r.fail("bytes left over")
	}
	return r.err
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// sat32 converts a count its caller has bounded to uint32, saturating: a
// value past the bound becomes one no check accepts.
func sat32(n uint64) uint32 {
	if n > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(n)
}

// sat32i is sat32 of an int.
func sat32i(n int) uint32 {
	if n < 0 {
		return 0
	}
	return sat32(uint64(n))
}

// toInt64 converts a number its caller has bounded to int64, saturating.
func toInt64(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

// toUint64 converts a size its caller has held to 0 or more to uint64.
func toUint64(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

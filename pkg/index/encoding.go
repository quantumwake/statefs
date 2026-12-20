package index

import (
	"encoding/binary"
	"math"
)

// The key of one posting is
//
//	<index name> 0x00 <kind> <value bytes> <position, 8 bytes big-endian>
//
// laid out so that a plain byte comparison sorts postings by index, then by
// kind, then by value in the value's natural order, then by position. That
// single property makes a lookup a bounded iteration and a range the same
// iteration over wider bounds.
//
// Kinds sort bool, then number, then string. Every number becomes a float64
// (exact for integers up to 2^53, which covers sequence numbers and
// millisecond timestamps), so a row written as 5 and a row written as 5.0
// land under the same key. That includes a row stored before statefs kept
// JSON integers exact (every JSON number was then a float64) and a row
// stored after (an int64): an index built over both stays consistent and
// needs no rebuild.
//
// The record keeps an integer beyond 2^53 exactly; its KEY does not. Two
// such integers that round to the same float64 share a key, so a lookup or
// a range answers both positions. It never misses one: the lookup's own key
// rounds the same way. A caller that needs the exact row compares the
// value in the row it reads.
//
// Strings are escaped so a zero byte inside one cannot be
// mistaken for the terminator, and terminated so a prefix sorts before its
// extensions.
//
// Marker entries live under a 0xFF byte that no index name may start with,
// since names may not contain a zero byte and the 0xFF byte begins no valid
// UTF-8 sequence.

const (
	kindBool   byte = 0x02
	kindNumber byte = 0x03
	kindString byte = 0x04

	positionBytes = 8
)

// indexPrefix is the prefix shared by every posting of one index.
func indexPrefix(indexName string) []byte {
	return append([]byte(indexName), 0)
}

// encodeValue appends the kind byte and the order-preserving bytes of value
// to prefix, and reports whether the value can be indexed at all. Anything
// but a scalar, including a record that does not carry the column, answers
// false, and the caller skips that row: a namespace holds schemaless
// records, so a missing column is ordinary.
func encodeValue(prefix []byte, value any) (encoded []byte, indexable bool) {
	switch typed := value.(type) {
	case string:
		return appendString(append(prefix, kindString), typed), true
	case bool:
		if typed {
			return append(prefix, kindBool, 1), true
		}

		return append(prefix, kindBool, 0), true
	case float64:
		return appendNumber(prefix, typed)
	case float32:
		return appendNumber(prefix, float64(typed))
	case int:
		return appendNumber(prefix, float64(typed))
	case int8:
		return appendNumber(prefix, float64(typed))
	case int16:
		return appendNumber(prefix, float64(typed))
	case int32:
		return appendNumber(prefix, float64(typed))
	case int64:
		return appendNumber(prefix, float64(typed))
	case uint:
		return appendNumber(prefix, float64(typed))
	case uint8:
		return appendNumber(prefix, float64(typed))
	case uint16:
		return appendNumber(prefix, float64(typed))
	case uint32:
		return appendNumber(prefix, float64(typed))
	case uint64:
		return appendNumber(prefix, float64(typed))
	}

	return nil, false
}

// appendNumber writes a float64 so that byte order equals numeric order:
// flip every bit of a negative number, flip only the sign bit of a
// non-negative one. NaN has no place in that order and is not indexable.
func appendNumber(prefix []byte, value float64) ([]byte, bool) {
	if math.IsNaN(value) {
		return nil, false
	}

	if value == 0 {
		value = 0 // a negative zero is the same key as zero
	}

	bits := math.Float64bits(value)
	if bits>>63 == 1 {
		bits = ^bits
	} else {
		bits |= 1 << 63
	}

	return binary.BigEndian.AppendUint64(append(prefix, kindNumber), bits), true
}

// appendString escapes a zero byte as 0x00 0xFF and terminates with 0x00
// 0x01, so "a" sorts before "a\x00" and before "ab".
func appendString(prefix []byte, value string) []byte {
	for index := 0; index < len(value); index++ {
		if value[index] == 0 {
			prefix = append(prefix, 0, 0xFF)
			continue
		}

		prefix = append(prefix, value[index])
	}

	return append(prefix, 0, 1)
}

// appendPosition completes a posting key.
func appendPosition(encodedValue []byte, position int64) []byte {
	return binary.BigEndian.AppendUint64(encodedValue, uint64(position))
}

// positionOf reads the position back out of a posting key.
func positionOf(key []byte) int64 {
	return int64(binary.BigEndian.Uint64(key[len(key)-positionBytes:]))
}

// upperBound answers the smallest key greater than every key that starts
// with prefix, for use as an exclusive iteration bound. A prefix of all
// 0xFF bytes has no such key; nil then means unbounded, which Pebble
// accepts.
func upperBound(prefix []byte) []byte {
	bound := append([]byte(nil), prefix...)
	for index := len(bound) - 1; index >= 0; index-- {
		if bound[index] == 0xFF {
			continue
		}

		bound[index]++
		return bound[:index+1]
	}

	return nil
}

// markerKey names the entry holding the position indexName is built
// through.
func markerKey(indexName string) []byte {
	return append([]byte("\xffmark\x00"), indexName...)
}

// markerPrefix bounds every marker key.
var markerPrefix = []byte("\xffmark\x00")

// definitionKey names the entry holding the JSON of the definition
// indexName was built with, so a re-declared name is noticed.
func definitionKey(indexName string) []byte {
	return append([]byte(nil), append(definitionPrefix, indexName...)...)
}

// definitionPrefix bounds every definition key.
var definitionPrefix = []byte("\xffdefinition\x00")

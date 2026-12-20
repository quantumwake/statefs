package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// ErrNumberOutOfRange is returned when a JSON number has no exact home in
// a Record: an integer outside the int64 range, or a number outside the
// float64 range. statefs refuses such a number. It does not round it,
// because a rounded number reads back as a different value with no error.
var ErrNumberOutOfRange = errors.New("statefs: the number is outside the int64 and float64 ranges")

// DecodeRecord decodes one JSON object into a Record and keeps every number
// exact. It is the one decoder for records that arrive as JSON (the member's
// append route, the local CLI). encoding/json's default turns every number
// into a float64, which changes an integer beyond 2^53 with no error
// (9007199254740993 becomes 9007199254740992).
//
// The numbers of the object's own fields become engine values (see
// NumberValue). A number inside a nested object or array stays a
// json.Number: the engine persists a nested value as JSON text, and a
// json.Number marshals back to the digits that were sent. Every number, at
// any depth, is checked; one outside the ranges fails the decode with
// ErrNumberOutOfRange. Any other failure is the decoder's own error.
func DecodeRecord(data []byte) (Record, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	var record Record
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}

	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("statefs: data after the JSON record")
	}

	if err := NormalizeNumbers(record); err != nil {
		return nil, err
	}

	return record, nil
}

// DecodeRecords decodes a JSON array of records with every number exact,
// by DecodeRecord's rule, through ONE decoder: a decoder per record costs an
// allocation and a buffer copy per row. On a number out of range it answers
// the index of the record that holds it, with an error that wraps
// ErrNumberOutOfRange; on any other failure, index -1.
//
// capacity is how many records the caller expects (0 when it does not
// know); the slice is made that large once instead of grown while decoding.
func DecodeRecords(data []byte, capacity int) (records []Record, index int, err error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	records = make([]Record, 0, capacity)
	if err := decoder.Decode(&records); err != nil {
		return nil, -1, err
	}

	if _, err := decoder.Token(); err != io.EOF {
		return nil, -1, errors.New("statefs: data after the JSON records")
	}

	for i, record := range records {
		if err := NormalizeNumbers(record); err != nil {
			return nil, i, err
		}
	}

	return records, -1, nil
}

// NormalizeNumbers converts, in place, each json.Number of record's own
// fields to its engine value (NumberValue), and checks each json.Number in
// a nested object or array without changing it. The error names the field.
func NormalizeNumbers(record Record) error {
	for key, value := range record {
		switch typed := value.(type) {
		case json.Number:
			number, err := NumberValue(typed)
			if err != nil {
				return fmt.Errorf("field %q: %w", key, err)
			}

			record[key] = number
		case map[string]any, []any:
			if err := checkNestedNumbers(typed); err != nil {
				return fmt.Errorf("field %q: %w", key, err)
			}
		}
	}

	return nil
}

// checkNestedNumbers walks a nested value and refuses the first number
// that NumberValue refuses.
func checkNestedNumbers(value any) error {
	switch typed := value.(type) {
	case json.Number:
		_, err := NumberValue(typed)
		return err
	case map[string]any:
		for _, element := range typed {
			if err := checkNestedNumbers(element); err != nil {
				return err
			}
		}
	case []any:
		for _, element := range typed {
			if err := checkNestedNumbers(element); err != nil {
				return err
			}
		}
	}

	return nil
}

// NumberValue answers the Record value for one JSON number:
//
//   - An integer literal (no '.', 'e' or 'E') inside the int64 range is an
//     int64, exact.
//   - An integer literal outside the int64 range that names a float64
//     without a change is that float64: its exact value (2^63 is
//     9223372036854775808), or the way a float encoder writes it. Go's
//     encoding/json and JavaScript's JSON.stringify write every whole
//     float64 below 1e21 with no exponent, in the shortest form, so the
//     float64 1e19 arrives as 10000000000000000000 and 2^64 as
//     18446744073709552000; statefs writes them back the same way.
//   - An integer literal outside the int64 range that is not exactly a
//     float64 (18446744073709551615) is refused with ErrNumberOutOfRange:
//     storing it would change it.
//   - "-0" is the float64 negative zero: only a float encoder writes it.
//   - Any other literal is the nearest float64, as encoding/json gives it.
//     A literal beyond the float64 range (1e400) is refused with
//     ErrNumberOutOfRange. A literal smaller than the smallest float64
//     reads as zero, as before.
//
// The literal's form decides, not its value: 3 is an int64 and 3.0 is a
// float64. A JSON writer that sends an integer as an integer keeps it
// exact.
func NumberValue(number json.Number) (any, error) {
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return floatValue(text)
	}

	if text == "-0" {
		return math.Copysign(0, -1), nil
	}

	integer, err := strconv.ParseInt(text, 10, 64)
	if err == nil {
		return integer, nil
	}

	if !errors.Is(err, strconv.ErrRange) {
		return nil, numberError(text, err)
	}

	float, err := strconv.ParseFloat(text, 64)
	if err != nil || !floatSpelling(float, text) {
		return nil, numberError(text, ErrNumberOutOfRange)
	}

	return float, nil
}

// floatSpelling reports whether the integer literal text names the
// float64 f without a change: it is f's exact value (9223372036854775808
// is 2^63), or it is how a float encoder writes f (the shortest 'f' form:
// 18446744073709552000 for 2^64).
func floatSpelling(f float64, text string) bool {
	if strconv.FormatFloat(f, 'f', -1, 64) == text {
		return true
	}

	literal, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return false
	}

	exact, _ := new(big.Float).SetFloat64(f).Int(nil)
	return exact.Cmp(literal) == 0
}

// floatValue is NumberValue for a literal with a fraction or an exponent.
func floatValue(text string) (any, error) {
	float, err := strconv.ParseFloat(text, 64)
	if math.IsInf(float, 0) {
		return nil, numberError(text, ErrNumberOutOfRange)
	}

	if err != nil {
		// Not a range error: the text is not a number at all. The JSON
		// decoder never hands such text over; a caller that built the
		// json.Number itself can.
		return nil, fmt.Errorf("statefs: %q is not a number: %w", shortNumber(text), err)
	}

	return float, nil
}

// ReadNumber is NumberValue for a number READ back from statefs or from a
// stored document, where a refusal would only lose data that is already
// stored: a number NumberValue refuses is the nearest float64 when it has
// one, and its text otherwise. The write path (DecodeRecord) refuses; the
// read path (the Go client, a stored profile) never does.
func ReadNumber(number json.Number) any {
	if value, err := NumberValue(number); err == nil {
		return value
	}

	if float, err := number.Float64(); err == nil {
		return float
	}

	return number.String()
}

// ReadNumbers applies ReadNumber, in place, to each json.Number of
// record's own fields. A nested number stays a json.Number.
func ReadNumbers(record Record) {
	for key, value := range record {
		if number, ok := value.(json.Number); ok {
			record[key] = ReadNumber(number)
		}
	}
}

// numberError wraps a parse failure of text as ErrNumberOutOfRange when it
// is one, and keeps the parser's own error otherwise.
func numberError(text string, err error) error {
	if errors.Is(err, strconv.ErrRange) || errors.Is(err, ErrNumberOutOfRange) {
		return fmt.Errorf("number %s: %w", shortNumber(text), ErrNumberOutOfRange)
	}

	return fmt.Errorf("statefs: %q is not a number: %w", shortNumber(text), err)
}

// shortNumber keeps an error message short when a client sends a number
// with thousands of digits.
func shortNumber(text string) string {
	const limit = 40
	if len(text) <= limit {
		return text
	}

	return text[:limit] + "..."
}

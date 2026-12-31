package ingest

import (
	"fmt"
	"net/http"

	"google.golang.org/protobuf/encoding/protowire"
)

// Decoded data can be hundreds of times larger than its encoding: an empty log
// record takes two bytes in protobuf. So the number of values matters for
// memory, not only the number of bytes, and has to be known before decoding.
const (
	maxValues = 1_000_000
	maxDepth  = 100
)

func tooComplex() error {
	return &httpError{http.StatusRequestEntityTooLarge,
		fmt.Sprintf("body has more than %d values or %d levels of nesting, send smaller batches", maxValues, maxDepth)}
}

// checkShape returns how many values a body has. It refuses a body that would
// need far more memory than it should.
func checkShape(contentType string, body []byte) (values int, err error) {
	ok := true
	if contentType == typeProtobuf {
		values = countMessages(body, 0) // the decoder limits the nesting
	} else {
		values, ok = countJSONValues(body)
	}
	if !ok || values > maxValues {
		return 0, tooComplex()
	}
	return values, nil
}

// countMessages counts what can be a message or a string, at all levels. It
// looks into strings too, where it finds little. It keeps what it counted if the
// rest is malformed, because the decoder also gets that far.
func countMessages(b []byte, depth int) int {
	n := 0
	for len(b) > 0 && n <= maxValues {
		num, kind, size := protowire.ConsumeTag(b)
		if size < 0 {
			break
		}
		b = b[size:]
		if kind != protowire.BytesType {
			if size = protowire.ConsumeFieldValue(num, kind, b); size < 0 {
				break
			}
			b = b[size:]
			continue
		}
		value, size := protowire.ConsumeBytes(b)
		if size < 0 {
			break
		}
		b = b[size:]
		n++
		if depth < maxDepth {
			n += countMessages(value, depth+1)
		} else {
			n += len(value) / 2 // the most messages that fit
		}
	}
	return n
}

// countJSONValues returns false if the nesting is too deep. It does not validate
// the body, the decoder does that.
func countJSONValues(body []byte) (values int, ok bool) {
	depth := 0
	inString := false
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case inString:
		case c == '{' || c == '[':
			depth++
			values++
		case c == '}' || c == ']':
			depth--
		case c == ',':
			values++
		}
		if values > maxValues || depth > maxDepth {
			return values, false
		}
	}
	return values, true
}

package hardwaretelemetrydelivery

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"unicode/utf8"
)

func strictObject(body []byte) bool {
	if len(body) == 0 || len(body) > MaxBytes || !utf8.Valid(body) || !validUnicodeEscapes(body) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') || !container(decoder, '{', 1) {
		return false
	}
	_, err = decoder.Token()
	return err == io.EOF
}

func validUnicodeEscapes(body []byte) bool {
	for index := 0; index < len(body); index++ {
		if body[index] != '\\' {
			continue
		}
		index++
		if index >= len(body) || body[index] != 'u' {
			continue
		}
		if index+4 >= len(body) {
			return false
		}
		value, err := strconv.ParseUint(string(body[index+1:index+5]), 16, 16)
		if err != nil || (value >= 0xdc00 && value <= 0xdfff) {
			return false
		}
		index += 4
		if value >= 0xd800 && value <= 0xdbff {
			if index+6 >= len(body) || body[index+1] != '\\' || body[index+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(body[index+3:index+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			index += 6
		}
	}
	return true
}

func container(decoder *json.Decoder, opening json.Delim, depth int) bool {
	if depth > 64 {
		return false
	}
	seen := map[string]bool{}
	for decoder.More() {
		if opening == '{' {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
		}
		value, err := decoder.Token()
		if err != nil {
			return false
		}
		if delimiter, ok := value.(json.Delim); ok {
			if (delimiter != '{' && delimiter != '[') || !container(decoder, delimiter, depth+1) {
				return false
			}
		}
	}
	closing, err := decoder.Token()
	return err == nil && ((opening == '{' && closing == json.Delim('}')) || (opening == '[' && closing == json.Delim(']')))
}

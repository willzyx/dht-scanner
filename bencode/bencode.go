// Package bencode implements the subset of bencoding the crawler needs.
//
// Decoded values are int64, string (raw bytes), []any and map[string]any.
package bencode

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
)

// maxDepth bounds nesting so hostile input cannot exhaust the stack.
const maxDepth = 64

// ErrSyntax is returned for malformed or truncated input.
var ErrSyntax = errors.New("bencode: syntax error")

// Dict is a decoded bencode dictionary.
type Dict = map[string]any

// Decode parses one value from the start of b and returns it with the number
// of bytes consumed. Bytes after the value are left untouched, which is what
// BEP 9 needs: a dictionary followed by raw piece data.
func Decode(b []byte) (any, int, error) {
	d := decoder{b: b}
	v, err := d.value(0)
	if err != nil {
		return nil, 0, err
	}
	return v, d.pos, nil
}

// DecodeDict is Decode for input that must be a dictionary.
func DecodeDict(b []byte) (Dict, int, error) {
	v, n, err := Decode(b)
	if err != nil {
		return nil, 0, err
	}
	d, ok := v.(Dict)
	if !ok {
		return nil, 0, ErrSyntax
	}
	return d, n, nil
}

type decoder struct {
	b   []byte
	pos int
}

func (d *decoder) value(depth int) (any, error) {
	if depth > maxDepth || d.pos >= len(d.b) {
		return nil, ErrSyntax
	}
	switch c := d.b[d.pos]; {
	case c == 'i':
		d.pos++
		return d.integer('e')
	case c == 'l':
		d.pos++
		list := []any{}
		for {
			if d.pos >= len(d.b) {
				return nil, ErrSyntax
			}
			if d.b[d.pos] == 'e' {
				d.pos++
				return list, nil
			}
			v, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
	case c == 'd':
		d.pos++
		dict := Dict{}
		for {
			if d.pos >= len(d.b) {
				return nil, ErrSyntax
			}
			if d.b[d.pos] == 'e' {
				d.pos++
				return dict, nil
			}
			k, err := d.str()
			if err != nil {
				return nil, err
			}
			v, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			dict[k] = v
		}
	case c >= '0' && c <= '9':
		return d.str()
	}
	return nil, ErrSyntax
}

// integer parses a decimal number ending at term and consumes the terminator.
func (d *decoder) integer(term byte) (int64, error) {
	start := d.pos
	// An int64 needs at most 20 characters, so never scan further than that.
	for d.pos < len(d.b) && d.pos-start <= 20 {
		if d.b[d.pos] == term {
			n, err := strconv.ParseInt(string(d.b[start:d.pos]), 10, 64)
			if err != nil {
				return 0, ErrSyntax
			}
			d.pos++
			return n, nil
		}
		d.pos++
	}
	return 0, ErrSyntax
}

func (d *decoder) str() (string, error) {
	if d.pos >= len(d.b) || d.b[d.pos] < '0' || d.b[d.pos] > '9' {
		return "", ErrSyntax
	}
	n, err := d.integer(':')
	if err != nil {
		return "", err
	}
	if n > int64(len(d.b)-d.pos) {
		return "", ErrSyntax
	}
	s := string(d.b[d.pos : d.pos+int(n)])
	d.pos += int(n)
	return s, nil
}

// Encode serialises v. Supported types: string, []byte, int, int64, []any and
// map[string]any. Any other type is a programming error and panics.
func Encode(v any) []byte {
	return appendValue(nil, v)
}

func appendValue(b []byte, v any) []byte {
	switch v := v.(type) {
	case string:
		b = strconv.AppendInt(b, int64(len(v)), 10)
		b = append(b, ':')
		return append(b, v...)
	case []byte:
		b = strconv.AppendInt(b, int64(len(v)), 10)
		b = append(b, ':')
		return append(b, v...)
	case int:
		return appendInt(b, int64(v))
	case int64:
		return appendInt(b, v)
	case []any:
		b = append(b, 'l')
		for _, e := range v {
			b = appendValue(b, e)
		}
		return append(b, 'e')
	case Dict:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b = append(b, 'd')
		for _, k := range keys {
			b = appendValue(b, k)
			b = appendValue(b, v[k])
		}
		return append(b, 'e')
	}
	panic(fmt.Sprintf("bencode: unsupported type %T", v))
}

func appendInt(b []byte, n int64) []byte {
	b = append(b, 'i')
	b = strconv.AppendInt(b, n, 10)
	return append(b, 'e')
}

// Str returns d[key] if it is a string.
func Str(d Dict, key string) (string, bool) {
	s, ok := d[key].(string)
	return s, ok
}

// Int returns d[key] if it is an integer.
func Int(d Dict, key string) (int64, bool) {
	n, ok := d[key].(int64)
	return n, ok
}

// Sub returns d[key] if it is a dictionary, or nil. Reading a nil Dict is safe.
func Sub(d Dict, key string) Dict {
	m, _ := d[key].(Dict)
	return m
}

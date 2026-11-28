package bencode

import (
	"reflect"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	want := Dict{
		"a":    Dict{"id": "\x00\x01binary\xff", "port": int64(6881)},
		"list": []any{"x", int64(-3), []any{}, Dict{}},
		"q":    "ping",
	}
	enc := Encode(want)
	got, n, err := Decode(enc)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(enc) {
		t.Errorf("consumed %d of %d bytes", n, len(enc))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestEncodeSortsKeys(t *testing.T) {
	got := string(Encode(Dict{"b": 1, "a": "x", "c": []byte("yz")}))
	if want := "d1:a1:x1:bi1e1:c2:yze"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDecodeLeavesTrailingBytes(t *testing.T) {
	in := []byte("d8:msg_typei1e5:piecei0eeRAWDATA")
	d, n, err := DecodeDict(in)
	if err != nil {
		t.Fatal(err)
	}
	if rest := string(in[n:]); rest != "RAWDATA" {
		t.Errorf("trailing bytes = %q, want RAWDATA", rest)
	}
	if v, _ := Int(d, "msg_type"); v != 1 {
		t.Errorf("msg_type = %d, want 1", v)
	}
}

func TestDecodeRejectsMalformed(t *testing.T) {
	inputs := []string{
		"",
		"x",
		"i12",                      // unterminated integer
		"ie",                       // empty integer
		"i99999999999999999999e",   // overflows int64
		"5:abc",                    // string shorter than its length
		"99999999999999999999:abc", // absurd length
		"l",                        // unterminated list
		"d3:key",                   // key without value
		"di1e1:ae",                 // non-string key
		strings.Repeat("l", 1000),  // nesting bomb
	}
	for _, in := range inputs {
		if _, _, err := Decode([]byte(in)); err == nil {
			t.Errorf("Decode(%q) succeeded, want error", in)
		}
	}
}

func TestDecodeDictRejectsNonDict(t *testing.T) {
	if _, _, err := DecodeDict([]byte("li1ee")); err == nil {
		t.Error("DecodeDict accepted a list")
	}
}

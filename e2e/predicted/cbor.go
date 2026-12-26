package main

import (
	"encoding/binary"
	"errors"
	"math"
)

// CloudWatch speaks CBOR (RFC 8949). decodeCBOR reads one value into what
// encoding/json would make of it. It knows what the AWS SDK writes: numbers,
// text, bytes, lists, maps, times (a tag, which is dropped), and the values
// false, true, and null.
func decodeCBOR(data []byte) (any, error) {
	d := &cbor{data: data}
	v := d.value()
	if d.bad || len(d.data) > 0 {
		return nil, errors.New("the body is not one value in CBOR")
	}
	return v, nil
}

type cbor struct {
	data []byte
	bad  bool
}

func (d *cbor) take(n uint64) []byte {
	if d.bad || n > uint64(len(d.data)) {
		d.bad = true
		return make([]byte, min(n, 8))
	}
	out := d.data[:n]
	d.data = d.data[n:]
	return out
}

// open is the length of a list, a map, or a text whose end is marked.
const open = math.MaxUint64

// head reads the kind of the next value and its number, which is a length for
// most kinds.
func (d *cbor) head() (kind, info byte, n uint64) {
	first := d.take(1)[0]
	kind, info = first>>5, first&31
	switch {
	case info < 24:
		return kind, info, uint64(info)
	case info < 28:
		var wide [8]byte
		size := 1 << (info - 24)
		copy(wide[8-size:], d.take(uint64(size)))
		return kind, info, binary.BigEndian.Uint64(wide[:])
	case info == 31:
		return kind, info, open
	}
	d.bad = true
	return kind, info, 0
}

// more reports whether a list or a map of length n goes on after i elements.
func (d *cbor) more(i, n uint64) bool {
	if d.bad {
		return false
	}
	if n != open {
		return i < n
	}
	if len(d.data) > 0 && d.data[0] == 0xff {
		d.data = d.data[1:]
		return false
	}
	return true
}

func (d *cbor) value() any {
	kind, info, n := d.head()
	switch kind {
	case 0:
		return n
	case 1:
		return -1 - int64(n)
	case 2, 3:
		if n != open {
			return string(d.take(n))
		}
		text := ""
		for i := uint64(0); d.more(i, n); i++ {
			part, _ := d.value().(string)
			text += part
		}
		return text
	case 4:
		var list []any
		for i := uint64(0); d.more(i, n); i++ {
			list = append(list, d.value())
		}
		return list
	case 5:
		object := map[string]any{}
		for i := uint64(0); d.more(i, n); i++ {
			name, ok := d.value().(string)
			d.bad = d.bad || !ok
			object[name] = d.value()
		}
		return object
	case 6:
		return d.value()
	}
	switch info {
	case 20, 21:
		return info == 21
	case 22, 23:
		return nil
	case 26:
		return float64(math.Float32frombits(uint32(n)))
	case 27:
		return math.Float64frombits(n)
	}
	d.bad = true
	return nil
}

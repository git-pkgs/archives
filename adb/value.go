package adb

import (
	"encoding/binary"
	"fmt"
)

const (
	typeInt    = 0x1
	typeInt32  = 0x2
	typeInt64  = 0x3
	typeBlob8  = 0x8
	typeBlob16 = 0x9
	typeBlob32 = 0xa
	typeArray  = 0xd
	typeObject = 0xe

	typeShift = 28
	valueMask = 1<<typeShift - 1
	slotSize  = 4
)

// Value is a node of the tree. The zero Value is null, which is also what an
// unset object field holds.
//
// Offsets and lengths are checked when a value is read. Any number of values
// can point at the same bytes, as apk-tools stores equal values once, so a
// small malformed file can describe a very large or cyclic tree. Walk it by
// schema and bound the number of values taken from untrusted input.
type Value struct {
	tree []byte
	tag  uint32
}

// IsNull reports whether v is null.
func (v Value) IsNull() bool { return v.tag == 0 }

// Uint returns an integer, or 0 for null.
func (v Value) Uint() (uint64, error) {
	switch v.tag >> typeShift {
	case typeInt:
		return uint64(v.tag & valueMask), nil
	case typeInt32:
		return v.number(4)
	case typeInt64:
		return v.number(8)
	}
	if v.IsNull() {
		return 0, nil
	}
	return 0, v.typeError("integer")
}

// Bytes returns a blob, or nil for null. The slice aliases the tree and must
// not be modified.
func (v Value) Bytes() ([]byte, error) {
	var width uint64
	switch v.tag >> typeShift {
	case typeBlob8:
		width = 1
	case typeBlob16:
		width = 2
	case typeBlob32:
		width = 4
	default:
		if v.IsNull() {
			return nil, nil
		}
		return nil, v.typeError("blob")
	}
	size, err := v.number(width)
	if err != nil {
		return nil, err
	}
	return v.at(width, size)
}

// Object returns an object, or an empty one for null.
func (v Value) Object() (Object, error) {
	slots, err := v.slots()
	return Object{tree: v.tree, slots: slots}, err
}

// Array returns an array, or an empty one for null.
func (v Value) Array() (Array, error) {
	slots, err := v.slots()
	return Array{tree: v.tree, slots: slots}, err
}

// slots returns the slots after the first, which holds the slot count. It takes
// either tag, as apk-tools writes some arrays, such as paths, tagged as objects.
func (v Value) slots() ([]byte, error) {
	if v.IsNull() {
		return nil, nil
	}
	if t := v.tag >> typeShift; t != typeObject && t != typeArray {
		return nil, v.typeError("object or array")
	}
	count, err := v.number(slotSize)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("%w: value at offset %d has no slots", ErrFormat, v.tag&valueMask)
	}
	return v.at(slotSize, (count-1)*slotSize)
}

// at returns size bytes starting skip bytes after the value's offset.
func (v Value) at(skip, size uint64) ([]byte, error) {
	// None of these sums overflow: the offset has 28 bits and size at most 34.
	start := uint64(v.tag&valueMask) + skip
	if end := start + size; end > uint64(len(v.tree)) {
		return nil, fmt.Errorf("%w: value at bytes %d to %d of a %d-byte tree", ErrFormat, start, end, len(v.tree))
	}
	return v.tree[start : start+size : start+size], nil
}

// number reads a little-endian integer of width bytes at the value's offset.
func (v Value) number(width uint64) (uint64, error) {
	b, err := v.at(0, width)
	if err != nil {
		return 0, err
	}
	var buf [8]byte
	copy(buf[:], b)
	return binary.LittleEndian.Uint64(buf[:]), nil
}

func (v Value) typeError(want string) error {
	return fmt.Errorf("%w: value of type %#x, want %s", ErrFormat, v.tag>>typeShift, want)
}

// Object is a value with a schema-defined type for each field.
type Object struct {
	tree  []byte
	slots []byte
}

// Field returns the field with an apk-tools field ID, the first of which is 1.
// It returns null for a field the object does not have.
func (o Object) Field(id int) Value { return slot(o.tree, o.slots, id-1) }

// Array is a value whose items share one type.
type Array struct {
	tree  []byte
	slots []byte
}

// Len returns the number of items.
func (a Array) Len() int { return len(a.slots) / slotSize }

// Item returns the item at index, counted from 0, or null if there is none.
func (a Array) Item(index int) Value { return slot(a.tree, a.slots, index) }

func slot(tree, slots []byte, index int) Value {
	if index < 0 || index >= len(slots)/slotSize {
		return Value{}
	}
	return Value{tree: tree, tag: binary.LittleEndian.Uint32(slots[index*slotSize:])}
}

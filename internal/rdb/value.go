package rdb

import (
	"encoding/binary"
	"math"
	"strconv"
)

// ValueType 是内置标量类型。
type ValueType int

const (
	TypeNull ValueType = iota
	TypeInt
	TypeReal
	TypeText
	TypeBool
)

// Value 是一个标量值，结构体内所有字段均可比较，可安全用于 map。
type Value struct {
	Type ValueType
	I    int64
	F    float64
	S    string
	B    bool
}

func NullValue() Value          { return Value{Type: TypeNull} }
func IntValue(i int64) Value    { return Value{Type: TypeInt, I: i} }
func RealValue(f float64) Value { return Value{Type: TypeReal, F: f} }
func TextValue(s string) Value  { return Value{Type: TypeText, S: s} }
func BoolValue(b bool) Value    { return Value{Type: TypeBool, B: b} }
func (v Value) IsNull() bool    { return v.Type == TypeNull }
func (v Value) IsNumeric() bool { return v.Type == TypeInt || v.Type == TypeReal }
func (v Value) AsFloat() float64 {
	if v.Type == TypeInt {
		return float64(v.I)
	}
	return v.F
}

// Equals 是严格相等，用于唯一索引：NULL 与 NULL 不相等（每个 NULL 互不相同）。
func (v Value) Equals(o Value) bool {
	if v.Type != o.Type {
		// 整型与实型按数值比较
		if v.IsNumeric() && o.IsNumeric() {
			return v.AsFloat() == o.AsFloat()
		}
		return false
	}
	switch v.Type {
	case TypeNull:
		return false
	case TypeInt:
		return v.I == o.I
	case TypeReal:
		return v.F == o.F
	case TypeText:
		return v.S == o.S
	case TypeBool:
		return v.B == o.B
	}
	return false
}

// Compare 返回 -1/0/1；ok=false 表示类型不可比或任一为 NULL。
func (v Value) Compare(o Value) (int, bool) {
	if v.IsNull() || o.IsNull() {
		return 0, false
	}
	if v.IsNumeric() && o.IsNumeric() {
		a, b := v.AsFloat(), o.AsFloat()
		switch {
		case a < b:
			return -1, true
		case a > b:
			return 1, true
		default:
			return 0, true
		}
	}
	if v.Type != o.Type {
		return 0, false
	}
	switch v.Type {
	case TypeText:
		switch {
		case v.S < o.S:
			return -1, true
		case v.S > o.S:
			return 1, true
		default:
			return 0, true
		}
	case TypeBool:
		switch {
		case v.B == o.B:
			return 0, true
		case !v.B:
			return -1, true
		default:
			return 1, true
		}
	}
	return 0, false
}

func (v Value) String() string {
	switch v.Type {
	case TypeNull:
		return "NULL"
	case TypeInt:
		return strconv.FormatInt(v.I, 10)
	case TypeReal:
		return strconv.FormatFloat(v.F, 'g', -1, 64)
	case TypeText:
		return "'" + v.S + "'"
	case TypeBool:
		if v.B {
			return "TRUE"
		}
		return "FALSE"
	}
	return "?"
}

// MarshalJSON 让 Value 直接以原生 JSON 标量输出。
func (v Value) MarshalJSON() ([]byte, error) {
	switch v.Type {
	case TypeNull:
		return []byte("null"), nil
	case TypeInt:
		return []byte(strconv.FormatInt(v.I, 10)), nil
	case TypeReal:
		return []byte(strconv.FormatFloat(v.F, 'g', -1, 64)), nil
	case TypeText:
		return strconv.AppendQuote(nil, v.S), nil
	case TypeBool:
		if v.B {
			return []byte("true"), nil
		}
		return []byte("false"), nil
	}
	return []byte("null"), nil
}

// encodeIndexKey 把索引列值编码成可做 map key 的字符串。
// 每个值带类型标签，文本带长度前缀，NULL 各自编码为不同键（唯一索引允许多个 NULL）。
func encodeIndexKey(vals []Value) string {
	b := make([]byte, 0, len(vals)*16)
	for _, v := range vals {
		switch v.Type {
		case TypeNull:
			b = append(b, 0)
		case TypeInt:
			b = append(b, 1)
			var tmp [8]byte
			binary.BigEndian.PutUint64(tmp[:], uint64(v.I))
			b = append(b, tmp[:]...)
		case TypeReal:
			b = append(b, 2)
			var tmp [8]byte
			binary.BigEndian.PutUint64(tmp[:], math.Float64bits(v.F))
			b = append(b, tmp[:]...)
		case TypeBool:
			b = append(b, 3)
			if v.B {
				b = append(b, 1)
			} else {
				b = append(b, 0)
			}
		case TypeText:
			b = append(b, 4)
			var tmp [8]byte
			binary.BigEndian.PutUint64(tmp[:], uint64(len(v.S)))
			b = append(b, tmp[:]...)
			b = append(b, v.S...)
		}
	}
	return string(b)
}

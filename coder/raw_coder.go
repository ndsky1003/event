package coder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	rawLengthSize = 4
	rawNilLength  = math.MaxUint32
)

// raw_coder 为每个 []byte 加上 4 字节大端长度前缀，保留参数边界。
// 全 1 的长度表示 nil，长度 0 表示空切片。
type raw_coder struct{}

func new_raw_coder() *raw_coder { return &raw_coder{} }

func (c *raw_coder) Encode(b []byte, v any) ([]byte, error) {
	raw, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("raw_coder encode need []byte, got %T", v)
	}
	if raw == nil {
		return binary.BigEndian.AppendUint32(b, rawNilLength), nil
	}
	if uint64(len(raw)) >= rawNilLength {
		return nil, errors.New("raw_coder value exceeds length limit")
	}
	b = binary.BigEndian.AppendUint32(b, uint32(len(raw)))
	return append(b, raw...), nil
}

func (c *raw_coder) Decode(b []byte, v any) ([]byte, error) {
	dst, ok := v.(*[]byte)
	if !ok || dst == nil {
		return nil, fmt.Errorf("raw_coder decode need non-nil *[]byte, got %T", v)
	}
	if len(b) < rawLengthSize {
		return nil, io.ErrUnexpectedEOF
	}
	size := binary.BigEndian.Uint32(b[:rawLengthSize])
	b = b[rawLengthSize:]
	if size == rawNilLength {
		*dst = nil
		return b, nil
	}
	if uint64(size) > uint64(len(b)) {
		return nil, io.ErrUnexpectedEOF
	}
	*dst = b[:size:size]
	return b[size:], nil
}

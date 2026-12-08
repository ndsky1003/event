package coder

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
)

const jsonLengthSize = 4

// json_coder 编解码事件参数。每个值由 4 字节大端长度和 JSON 数据组成，
// 长度以字节计，只包含 JSON 数据。
type json_coder struct{}

func new_json_coder() *json_coder { return &json_coder{} }

// Encode 将 v 的长度前缀和 JSON 数据追加到 b。
func (c *json_coder) Encode(b []byte, v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) > math.MaxUint32 {
		return nil, errors.New("JSON value exceeds uint32 length limit")
	}
	b = binary.BigEndian.AppendUint32(b, uint32(len(data)))
	return append(b, data...), nil
}

// Decode 从 b 解析一个带长度前缀的 JSON 值到 v，返回剩余字节。
func (c *json_coder) Decode(b []byte, v any) ([]byte, error) {
	if len(b) < jsonLengthSize {
		return nil, io.ErrUnexpectedEOF
	}
	size := binary.BigEndian.Uint32(b[:jsonLengthSize])
	b = b[jsonLengthSize:]
	if uint64(size) > uint64(len(b)) {
		return nil, io.ErrUnexpectedEOF
	}
	if err := json.Unmarshal(b[:size], v); err != nil {
		return nil, err
	}
	return b[size:], nil
}

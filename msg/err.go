//go:generate msgp -tests=false -unexported
//msgp:decode ignore Error
//msgp:unmarshal ignore Error
//msgp:encode ignore errorWire
//msgp:marshal ignore errorWire
//msgp:size ignore errorWire

package msg

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/source"
	"github.com/tinylib/msgp/msgp"
)

// Error 携带可序列化的错误码、错误信息和可选的业务上下文。
type Error struct {
	Source source.T  `msgpack:"s"`          // 错误来源
	Code   errcode.T `msgpack:"c"`          // 错误码 (用于程序逻辑判断，如 1001=UserNotFound)
	Msg    string    `msgpack:"m"`          // 错误信息 (用于日志和人类阅读)
	Data   []byte    `msgpack:"d,allownil"` // (可选) 附加数据，例如具体的校验失败字段
	causes []error   `msgpack:"-"`          // 仅在本地保留原始错误。
}

// IsStandard 表示原始错误是普通 Go 错误。
func (e *Error) IsStandard() bool {
	switch e.Code {
	case errcode.StandardError, errcode.BusinessStandardError:
		return true
	}
	return false
}

// WithSource 在副本上标记错误来源，不修改共享错误。
func (e Error) WithSource(origin source.T) *Error {
	e.Source = origin
	return &e
}

// Error 只返回消息，避免 %w 包装时把状态码写入消息。
func (e *Error) Error() string {
	return e.Msg
}

// Unwrap 返回供 errors.Is 和 errors.As 遍历的本地错误。调用方请勿修改返回的切片。
func (e *Error) Unwrap() []error { return e.causes }

// Detail 返回包含状态码的完整错误描述。
func (e *Error) Detail() string {
	return fmt.Sprintf("code=%d msg=%s", e.Code, e.Msg)
}

// LogValue 在日志中显示已知来源，保持 Error 和 Detail 的文本格式稳定。
func (e *Error) LogValue() slog.Value {
	if e.Source != source.Unknown {
		return slog.StringValue("source=" + e.Source.String() + " " + e.Detail())
	}
	return slog.StringValue(e.Detail())
}

func Err(code errcode.T, msg string) *Error {
	return &Error{Code: code, Msg: msg}
}

// Errf 支持 fmt.Errorf 的 %w，错误文本随消息传输，错误链只在本地有效。
func Errf(code errcode.T, format string, args ...any) *Error {
	formatted := fmt.Errorf(format, args...)
	e := Err(code, formatted.Error())
	if multi, ok := formatted.(interface{ Unwrap() []error }); ok {
		return e.WithCause(multi.Unwrap()...)
	}
	return e.WithCause(errors.Unwrap(formatted))
}

// Wrap 为原始错误附加状态码。传入 nil 时返回 nil。
func Wrap(code errcode.T, cause error) error {
	if cause == nil {
		return nil
	}
	return Err(code, cause.Error()).WithCause(cause)
}

// Wrapf 在原始错误文本前添加上下文。传入 nil 时返回 nil。
func Wrapf(code errcode.T, cause error, format string, args ...any) error {
	if cause == nil {
		return nil
	}
	return Err(code, fmt.Sprintf(format, args...)+": "+cause.Error()).WithCause(cause)
}

// 复用 Error 解码时，清除旧字段和本地错误链。
type errorWire Error

func (e *Error) UnmarshalMsg(b []byte) ([]byte, error) {
	*e = Error{}
	return (*errorWire)(e).UnmarshalMsg(b)
}

func (e *Error) DecodeMsg(r *msgp.Reader) error {
	*e = Error{}
	return (*errorWire)(e).DecodeMsg(r)
}

// WithCause 在副本上替换本地错误链，忽略 nil，不修改原错误或调用方的切片。
func (e Error) WithCause(causes ...error) *Error {
	e.causes = nil
	for _, cause := range causes {
		if cause == nil {
			continue
		}
		if e.causes == nil {
			e.causes = make([]error, 0, len(causes))
		}
		e.causes = append(e.causes, cause)
	}
	return &e
}

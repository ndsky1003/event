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

	"github.com/tinylib/msgp/msgp"
)

// T 是错误码。0 表示未设置，不能作为有效错误码传输。
type T = uint16

// 400–499：发起请求的客户端。
const (
	ClientStandardError    T = 400 + iota // 客户端普通 Go 错误，保留原文
	ClientInternal                        // 客户端内部错误
	ClientUnauthorized                    // 握手时密钥校验失败
	ClientInvalidArgs                     // 事件名、参数数量或类型无效
	ClientReturnInvalid                   // 注册回调时返回值签名不符合约定
	ClientDeadlineExceeded                // 客户端等待响应超时
	ClientNotConnected                    // 尚未建立连接或正在重连
	ClientConnReset                       // 请求所属会话已失效或被替换
	ClientClosed                          // 客户端已关闭
	ClientEncodeError                     // 请求编码失败
	ClientDecodeError                     // 响应解码失败
)

// 500–599：服务端路由、投递和响应聚合。
const (
	ServerStandardError      T = 500 + iota // 服务端普通 Go 错误，保留原文
	ServerInternal                          // 服务端内部错误
	ServerServiceUnavailable                // 服务端正在关闭，无法投递请求
	ServerDeadlineExceeded                  // 服务端等待监听者响应超时
	ServerServiceNotFound                   // 指定的目标连接不存在
	ServerDispatchFailed                    // 向目标监听者投递失败
	ServerResponseTooLarge                  // 服务端响应超过帧大小上限
	ServerAggregateError                    // 多个监听端失败，包含自定义错误
)

// 600–699：远端客户端接收事件、执行回调或返回响应时发生的框架错误。
const (
	RemoteClientStandardError    T = 600 + iota // 监听端框架的普通 Go 错误，保留原文
	RemoteClientInternal                        // 监听端内部错误
	RemoteClientDecodeError                     // 事件参数解码失败
	RemoteClientHandlerPanic                    // 回调发生 panic
	RemoteClientDisconnected                    // 监听端在响应前断开连接
	RemoteClientAggregateError                  // 同一监听端多个回调失败，包含自定义错误
	RemoteClientTimeout                         // 监听端等待回调超时
	RemoteClientResponseTooLarge                // 监听端响应超过帧大小上限
)

// BusinessStandardError 表示业务回调返回的普通 Go 错误。自定义业务码从 1001 起。
const BusinessStandardError T = 1000

// Error 携带可序列化的错误码、错误信息和可选的业务上下文。
type Error struct {
	Code    T       `msgpack:"c"`          // 错误码 (用于程序逻辑判断，如 1001=UserNotFound)
	Msg     string  `msgpack:"m"`          // 错误信息 (用于日志和人类阅读)
	Data    []byte  `msgpack:"d,allownil"` // (可选) 附加数据，例如具体的校验失败字段
	TraceID string  `msgpack:"t"`          // (可选) 分布式追踪 ID
	causes  []error `msgpack:"-"`          // 仅在本地保留原始错误。
}

// IsStandard 表示原始错误是普通 Go 错误。
func (e *Error) IsStandard() bool {
	switch e.Code {
	case ClientStandardError, ServerStandardError, RemoteClientStandardError, BusinessStandardError:
		return true
	}
	return false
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

// LogValue 让 slog 直接记录 *Error 时保留状态码。
func (e *Error) LogValue() slog.Value {
	return slog.StringValue(e.Detail())
}

func Err(code T, msg string) *Error {
	return &Error{Code: code, Msg: msg}
}

// Errf 支持 fmt.Errorf 的 %w，错误文本随消息传输，错误链只在本地有效。
func Errf(code T, format string, args ...any) *Error {
	formatted := fmt.Errorf(format, args...)
	e := Err(code, formatted.Error())
	if multi, ok := formatted.(interface{ Unwrap() []error }); ok {
		return e.WithCause(multi.Unwrap()...)
	}
	return e.WithCause(errors.Unwrap(formatted))
}

// Wrap 为原始错误附加状态码。传入 nil 时返回 nil。
func Wrap(code T, cause error) error {
	if cause == nil {
		return nil
	}
	return Err(code, cause.Error()).WithCause(cause)
}

// Wrapf 在原始错误文本前添加上下文。传入 nil 时返回 nil。
func Wrapf(code T, cause error, format string, args ...any) error {
	if cause == nil {
		return nil
	}
	return Err(code, fmt.Sprintf(format, args...)+": "+cause.Error()).WithCause(cause)
}

// 复用 Error 解码时，先清除上一次调用的本地错误链。
type errorWire Error

func (e *Error) UnmarshalMsg(b []byte) ([]byte, error) {
	e.causes = nil
	return (*errorWire)(e).UnmarshalMsg(b)
}

func (e *Error) DecodeMsg(r *msgp.Reader) error {
	e.causes = nil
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

package event

import (
	"errors"
	"reflect"
	"strings"

	"github.com/ndsky1003/event/v2/msg"
)

// 以下哨兵错误由所有调用共享，请勿修改其字段。
var (
	ErrConnClosed      = Err(ClientClosed, "ErrConnClosed")              // 客户端主动关闭，或底层 Conn 已关闭。
	ErrClientNoConnect = Err(ClientNotConnected, "client not connected") // 尚未建立连接，或断线后尚未重连。
	ErrClientConnReset = Err(ClientConnReset, "client connection reset") // 会话已失效或被替换，包括 SetConn 清理旧会话的未完成请求。
	ErrClient          = Err(ClientInternal, "ErrClient")
	ErrServer          = Err(ServerInternal, "ErrServer")
	ErrRemoteClient    = Err(RemoteClientInternal, "ErrRemoteClient")
)

var sliceType = reflect.TypeFor[[]string]()
var errType = reflect.TypeFor[error]()

// 错误码和错误结构统一由 msg 包定义，保留 event 包的调用方式。
type T = msg.T
type Error = msg.Error

const (
	ClientInternal         = msg.ClientInternal
	ClientStandardError    = msg.ClientStandardError
	ClientUnauthorized     = msg.ClientUnauthorized
	ClientInvalidArgs      = msg.ClientInvalidArgs
	ClientReturnInvalid    = msg.ClientReturnInvalid
	ClientDeadlineExceeded = msg.ClientDeadlineExceeded
	ClientNotConnected     = msg.ClientNotConnected
	ClientConnReset        = msg.ClientConnReset
	ClientClosed           = msg.ClientClosed
	ClientEncodeError      = msg.ClientEncodeError
	ClientDecodeError      = msg.ClientDecodeError

	ServerInternal           = msg.ServerInternal
	ServerStandardError      = msg.ServerStandardError
	ServerServiceUnavailable = msg.ServerServiceUnavailable
	ServerDeadlineExceeded   = msg.ServerDeadlineExceeded
	ServerServiceNotFound    = msg.ServerServiceNotFound
	ServerDispatchFailed     = msg.ServerDispatchFailed
	ServerResponseTooLarge   = msg.ServerResponseTooLarge
	ServerAggregateError     = msg.ServerAggregateError

	RemoteClientStandardError    = msg.RemoteClientStandardError
	RemoteClientInternal         = msg.RemoteClientInternal
	RemoteClientDecodeError      = msg.RemoteClientDecodeError
	RemoteClientHandlerPanic     = msg.RemoteClientHandlerPanic
	RemoteClientDisconnected     = msg.RemoteClientDisconnected
	RemoteClientAggregateError   = msg.RemoteClientAggregateError
	RemoteClientTimeout          = msg.RemoteClientTimeout
	RemoteClientResponseTooLarge = msg.RemoteClientResponseTooLarge

	BusinessStandardError = msg.BusinessStandardError
)

func Err(code T, message string) *Error {
	return msg.Err(code, message)
}

func Errf(code T, format string, args ...any) *Error {
	return msg.Errf(code, format, args...)
}

// Wrap 为原始错误附加状态码，保留本地错误链。传入 nil 时返回 nil。
func Wrap(code T, cause error) error {
	return msg.Wrap(code, cause)
}

// Wrapf 在原始错误文本前添加格式化的上下文。传入 nil 时返回 nil。
func Wrapf(code T, cause error, format string, args ...any) error {
	return msg.Wrapf(code, cause, format, args...)
}

// failure 保留分类哨兵和底层原因，避免在错误文本中重复拼接状态码。
func failure(code T, text string, causes ...error) *Error {
	return Err(code, text).WithCause(causes...)
}

func clientFailure(code T, text string, cause error) *Error {
	if cause != nil {
		text += ": " + cause.Error()
	}
	return failure(code, text, ErrClient, cause)
}

func serverFailure(code T, text string, cause error) *Error {
	if cause != nil {
		text += ": " + cause.Error()
	}
	return failure(code, text, ErrServer, cause)
}

// ToError 按业务回调的错误规则将 err 转为 *Error。传入 nil 时返回 nil。
// 普通错误和零码错误使用 BusinessStandardError，类型化 nil 指针使用 RemoteClientInternal。
// 显式错误码优先，多个独立错误分支按回调规则聚合。
func ToError(err error) *Error {
	if err == nil {
		return nil
	}
	for current := err; current != nil; {
		if v := reflect.ValueOf(current); v.Kind() == reflect.Pointer && v.IsNil() {
			// 例如回调将 (*Error)(nil) 作为 error 返回，接口保留了 *Error 类型，
			// 因此 err != nil，但读取底层指针的 Code 字段会 panic。
			return Errf(RemoteClientInternal, "回调返回了类型化 nil 错误: %T", current)
		}
		switch e := current.(type) {
		case *Error:
			if e.Code == 0 {
				return Err(BusinessStandardError, err.Error())
			}
			result := *e
			result.Msg = err.Error()
			return &result
		case interface{ Unwrap() []error }:
			return convertJoinedError(err, e.Unwrap())
		case interface{ Unwrap() error }:
			current = e.Unwrap()
		default:
			return Err(BusinessStandardError, err.Error())
		}
	}
	return Err(BusinessStandardError, err.Error())
}

func convertJoinedError(err error, children []error) *Error {
	parts := make([]*Error, 0, len(children))
	for _, child := range children {
		if child != nil {
			parts = append(parts, ToError(child))
		}
	}
	if len(parts) == 0 {
		return Err(BusinessStandardError, err.Error())
	}

	result := aggregateErrors(parts, BusinessStandardError, RemoteClientAggregateError)
	text, joined := err.Error(), errors.Join(children...).Error()
	// 保留外层包装。多个 %w 改变了排版时，将业务明细另起一行。
	if result.Msg == joined {
		result.Msg = text
	} else if i := strings.LastIndex(text, joined); i >= 0 {
		result.Msg = text[:i] + result.Msg + text[i+len(joined):]
	} else {
		result.Msg = text + "\n" + result.Msg
	}
	return result
}

// 单个错误完整保留。多个错误合并文本，避免把其中一个业务码当作整个调用的结果。
func aggregateErrors(errs []*Error, standard, aggregate T) *Error {
	if len(errs) == 1 {
		return errs[0]
	}
	code := standard
	all := make([]string, len(errs))
	for i, e := range errs {
		if e.IsStandard() {
			all[i] = e.Msg
		} else {
			code = aggregate
			all[i] = e.Detail()
		}
	}
	return Err(code, strings.Join(all, "\n"))
}

func connectionError(reason *Error) *Error {
	return reason.WithCause(reason, ErrClient)
}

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
	ErrRemoteClient    = Err(RemoteInternal, "ErrRemoteClient")
)

var sliceType = reflect.TypeFor[[]string]()
var errType = reflect.TypeFor[error]()

// 错误码和错误结构统一由 msg 包定义，保留 event 包的调用方式。
type T = msg.T
type Error = msg.Error

const (
	Success = msg.Success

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

	RemoteStandardError  = msg.RemoteStandardError
	RemoteInternal       = msg.RemoteInternal
	RemoteDecodeError    = msg.RemoteDecodeError
	RemoteHandlerPanic   = msg.RemoteHandlerPanic
	RemoteDisconnected   = msg.RemoteDisconnected
	RemoteAggregateError = msg.RemoteAggregateError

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
	return Err(code, text).WithCause(errors.Join(causes...))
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

// 先沿单条错误链查找显式业务码或分支，避免 errors.As 将第一个分支的状态码用于整个调用。
func callbackError(err error) *Error {
	for current := err; current != nil; current = errors.Unwrap(current) {
		// error 接口可能持有 nil 指针，调用 Error 或 Unwrap 前先检查。
		if v := reflect.ValueOf(current); v.Kind() == reflect.Pointer && v.IsNil() {
			return Errf(RemoteInternal, "回调返回了类型化 nil 错误: %T", current)
		}
		switch e := current.(type) {
		case *Error:
			if e.Code == Success {
				return Err(BusinessStandardError, err.Error())
			}
			result := *e
			result.Msg = err.Error()
			return &result
		case interface{ Unwrap() []error }:
			children := e.Unwrap()
			parts := make([]*Error, 0, len(children))
			for _, child := range children {
				if child != nil {
					parts = append(parts, callbackError(child))
				}
			}
			if len(parts) == 0 {
				return Err(BusinessStandardError, err.Error())
			}
			result := aggregateErrors(parts, BusinessStandardError, RemoteAggregateError)
			// 保留 %w 的前后文，只替换完整的 Join 文本，不逐项匹配业务消息。
			text, joined := err.Error(), errors.Join(children...).Error()
			if text == joined {
				return result
			}
			if result.Msg == joined {
				result.Msg = text
				return result
			}
			// 多个 %w 或自定义包装可能重新排版各分支，此时单独列出明细。
			if i := strings.LastIndex(text, joined); i >= 0 {
				result.Msg = text[:i] + result.Msg + text[i+len(joined):]
			} else {
				result.Msg = text + "\n" + result.Msg
			}
			return result
		}
	}
	return Err(BusinessStandardError, err.Error())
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
	return reason.WithCause(errors.Join(reason, ErrClient))
}

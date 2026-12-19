package event

import (
	"errors"
	"reflect"
	"strings"

	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/source"
)

// 以下哨兵错误由所有调用共享，请勿修改其字段。
var (
	ErrConnClosed      = Err(errcode.Closed, "ErrConnClosed")                                        // 底层连接已关闭，来源由上层确定。
	ErrClientNoConnect = Err(errcode.NotConnected, "client not connected").WithSource(source.Client) // 尚未建立连接，或断线后尚未重连。
	ErrClientConnReset = Err(errcode.ConnReset, "client connection reset").WithSource(source.Client) // 会话已失效或被替换，包括 SetConn 清理旧会话的未完成请求。
	ErrClient          = Err(errcode.InternalError, "ErrClient").WithSource(source.Client)
	ErrServer          = Err(errcode.InternalError, "ErrServer").WithSource(source.Server)
	ErrRemoteClient    = Err(errcode.InternalError, "ErrRemoteClient").WithSource(source.RemoteClient)
)

var sliceType = reflect.TypeFor[[]string]()
var errType = reflect.TypeFor[error]()

func Err(code errcode.T, message string) *msg.Error {
	return msg.Err(code, message)
}

func Errf(code errcode.T, format string, args ...any) *msg.Error {
	return msg.Errf(code, format, args...)
}

// Wrap 为原始错误附加状态码，保留本地错误链。传入 nil 时返回 nil。
func Wrap(code errcode.T, cause error) error {
	return msg.Wrap(code, cause)
}

// Wrapf 在原始错误文本前添加格式化的上下文。传入 nil 时返回 nil。
func Wrapf(code errcode.T, cause error, format string, args ...any) error {
	return msg.Wrapf(code, cause, format, args...)
}

// failure 保留分类哨兵和底层原因，避免在错误文本中重复拼接状态码。
func failure(src source.T, code errcode.T, text string, causes ...error) *msg.Error {
	return Err(code, text).WithSource(src).WithCause(causes...)
}

func clientFailure(code errcode.T, text string, cause error) *msg.Error {
	if cause != nil {
		text += ": " + cause.Error()
	}
	return failure(source.Client, code, text, ErrClient, cause)
}

func serverFailure(code errcode.T, text string, cause error) *msg.Error {
	if cause != nil {
		text += ": " + cause.Error()
	}
	return failure(source.Server, code, text, ErrServer, cause)
}

// safeError 只捕获 Error() 自身的 panic，允许调用方保留已转换的错误详情。
func safeError(err error) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	return err.Error(), true
}

func businessError(err error) *msg.Error {
	text, ok := safeError(err)
	if !ok {
		return Errf(errcode.InternalError, "回调错误的 Error() 方法发生 panic: %T", err)
	}
	return Err(errcode.BusinessStandardError, text)
}

// ToError 按业务回调的错误规则将 err 转为 *msg.Error。传入 nil 时返回 nil。
// 普通错误使用 errcode.BusinessStandardError，类型化 nil 指针使用 errcode.InternalError。
// 显式错误码优先，多个独立错误分支按回调规则聚合。
func ToError(err error) *msg.Error {
	if err == nil {
		return nil
	}
	for current := err; current != nil; {
		if v := reflect.ValueOf(current); v.Kind() == reflect.Pointer && v.IsNil() {
			// 例如回调将 (*msg.Error)(nil) 作为 error 返回，接口保留了 *msg.Error 类型，
			// 因此 err != nil，但读取底层指针的 Code 字段会 panic。
			return Errf(errcode.InternalError, "回调返回了类型化 nil 错误: %T", current)
		}
		switch e := current.(type) {
		case *msg.Error:
			result := *e
			if text, ok := safeError(err); ok {
				result.Msg = text
			}
			return &result
		case interface{ Unwrap() []error }:
			return convertJoinedError(err, e.Unwrap())
		case interface{ Unwrap() error }:
			current = e.Unwrap()
		default:
			return businessError(err)
		}
	}
	return businessError(err)
}

func convertJoinedError(err error, children []error) *msg.Error {
	parts := make([]*msg.Error, 0, len(children))
	for _, child := range children {
		if child != nil {
			parts = append(parts, ToError(child))
		}
	}
	if len(parts) == 0 {
		return businessError(err)
	}

	result := aggregateErrors(parts, errcode.BusinessStandardError, source.Unknown)
	text, ok := safeError(err)
	if !ok {
		return result
	}
	joined, ok := safeError(errors.Join(children...))
	if !ok {
		return result
	}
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
func aggregateErrors(errs []*msg.Error, standard errcode.T, src source.T) *msg.Error {
	if len(errs) == 1 {
		return errs[0]
	}
	code := standard
	all := make([]string, len(errs))
	for i, e := range errs {
		if e.IsStandard() {
			all[i] = e.Msg
		} else {
			code = errcode.AggregateError
			all[i] = e.Detail()
		}
	}
	return Err(code, strings.Join(all, "\n")).WithSource(src)
}

func connectionError(reason *msg.Error) *msg.Error {
	return reason.WithSource(source.Client).WithCause(reason, ErrClient)
}

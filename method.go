package event

import (
	"context"
	"reflect"
	"time"

	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/topic"
)

type method struct {
	function  reflect.Value
	argsType  []*argType
	argsCount int
}

// topicEntry 保存跨连接保留的本地订阅及回调列表。
type topicEntry struct {
	tp      *topic.Topic
	methods []*method
}

type argType struct {
	at    reflect.Type // 值类型 T，或单层指针 *T 的元素类型
	isPtr bool
}

// call 只恢复当前回调的 panic，让后续回调继续执行。
func (m *method) call(args []reflect.Value) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = Errf(errcode.HandlerPanic, "回调 panic:%v", r)
		}
	}()
	err, _ = m.function.Call(args)[0].Interface().(error)
	return err
}

// callUntil 使用当前消息的共同截止时间。超时只停止等待，无法强制结束业务代码。
func (m *method) callUntil(ctx context.Context, args []reflect.Value) (err error, stop bool) {
	deadline, timed := ctx.Deadline()
	if !timed {
		return m.call(args), false
	}
	if !time.Now().Before(deadline) {
		return Err(errcode.DeadlineExceeded, "回调执行超时"), true
	}
	// 缓冲允许迟到的回调自行退出。Goexit 只会关闭通道，不会发送结果。
	done := make(chan error, 1)
	go func() {
		defer close(done)
		if time.Now().Before(deadline) {
			done <- m.call(args)
		}
	}()
	select {
	case result, ok := <-done:
		if time.Now().Before(deadline) {
			if !ok {
				return Err(errcode.InternalError, "回调异常退出"), true
			}
			return result, false
		}
	case <-ctx.Done():
	}
	return Err(errcode.DeadlineExceeded, "回调执行超时"), true
}

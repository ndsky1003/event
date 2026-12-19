package event

import (
	"reflect"

	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/topic"
)

// Send 广播通知，成功仅表示已进入本地发送队列。队列满时等待，不等待远端响应。
func (this *Client) Send(en eventname.T, args ...any) error {
	return this.send(en, SendOption{}, args...)
}

func (this *Client) Emit(en eventname.T, args ...any) error {
	call := <-this.EmitAsync(en, args...).Done
	return call.Err
}

func (this *Client) EmitAsync(en eventname.T, args ...any) (call *Call) {
	return this.emitAsync(msgtype.Req, en, SendOption{}, args...)
}

// EmitSomeOne 随机选一个监听者投递（其余监听者不执行回调），等它返回。
// 与 Emit（广播给全部）不同，适用于"一件事只该被一个节点处理"的竞争消费者场景。
func (this *Client) EmitSomeOne(en eventname.T, args ...any) error {
	call := <-this.EmitSomeOneAsnyc(en, args...).Done
	return call.Err
}

func (this *Client) EmitSomeOneAsnyc(en eventname.T, args ...any) *Call {
	return this.emitAsync(msgtype.ReqRandOne, en, SendOption{}, args...)
}

// EmitFastest 广播给所有监听者，谁先回包就用谁的结果。
// 注意：所有监听者都会执行回调，只是结果只取最快的一个。因此只适用于
// 无副作用 / 幂等的场景（多副本读、冗余计算），有副作用的 topic 会重复执行。
func (this *Client) EmitFastest(en eventname.T, args ...any) error {
	call := <-this.EmitFastestAsync(en, args...).Done
	return call.Err
}

func (this *Client) EmitFastestAsync(en eventname.T, args ...any) *Call {
	return this.emitAsync(msgtype.ReqFastest, en, SendOption{}, args...)
}

// EmitBatch 批量发布：并发发送同一事件的多个参数组合，等所有监听者都响应后返回。
// 语义等同"并发调 N 次 EmitAsync 再等全部"，区别是这些消息会一起进发送队列，
// writePump 能攒批（writev 次数少、QPS 高）。返回与 argsList 一一对应的错误。
func (this *Client) EmitBatch(en eventname.T, argsList ...[]any) []error {
	if len(argsList) == 0 {
		return nil
	}
	calls := make([]*Call, 0, len(argsList))
	for _, args := range argsList {
		calls = append(calls, this.EmitAsync(en, args...))
	}
	errs := make([]error, len(calls))
	for i, call := range calls {
		<-call.Done
		errs[i] = call.Err
	}
	return errs
}

// Builder 默认广播给全部监听者并等待所有响应。
func (this *Client) Builder() *builder {
	return &builder{client: this, t: msgtype.Req}
}

// On 在本地添加回调，由后台任务向服务端注册 topic。
// 回调必须使用固定参数列表。
// 正则 topic 的回调首参必须是 []string，用于接收正则匹配结果。
func (this *Client) On(t eventname.T, Func any) error {
	if t == "" {
		return clientFailure(errcode.InvalidArgs, "eventname must not empty", nil)
	}
	rv := reflect.ValueOf(Func)
	if !rv.IsValid() {
		return clientFailure(errcode.InvalidArgs, "regist func is nil", nil)
	}
	if rv.Kind() != reflect.Func {
		return clientFailure(errcode.InvalidArgs, "on a not func", nil)
	}
	if rv.IsNil() {
		return clientFailure(errcode.InvalidArgs, "regist func is nil", nil)
	}
	rt := rv.Type()
	if rt.NumOut() != 1 {
		return clientFailure(errcode.ReturnInvalid, "on regist func must has 1 return value", nil)
	}
	if rt.Out(0) != errType {
		return clientFailure(errcode.ReturnInvalid, "on regist func must has 1 return value of error", nil)
	}
	if rt.IsVariadic() {
		return clientFailure(errcode.InvalidArgs, "variadic callbacks are not supported", nil)
	}
	inCount := rt.NumIn()
	length := inCount
	newtp, err := topic.New(t)
	if err != nil {
		return clientFailure(errcode.InvalidArgs, "invalid topic", err)
	}
	var inStart int
	if newtp.IsReg {
		if inCount < 1 {
			return clientFailure(errcode.InvalidArgs, "regist reg Func, first param must exist", nil)
		}
		if rt.In(0) != sliceType {
			return clientFailure(errcode.InvalidArgs, "regist reg Func, first param must []string type", nil)
		}
		inStart = 1
		inCount = inCount - 1
	}

	argsType := make([]*argType, 0, inCount)
	for i := inStart; i < length; i++ {
		at := rt.In(i)
		isPtr := at.Kind() == reflect.Pointer
		if isPtr {
			at = at.Elem()
			if at.Kind() == reflect.Pointer {
				return clientFailure(errcode.InvalidArgs, "callback arguments support only one pointer level", nil)
			}
		}
		argsType = append(argsType, &argType{at: at, isPtr: isPtr})
	}
	mType := &method{
		function:  rv,
		argsType:  argsType,
		argsCount: inCount,
	}
	this.rwl.Lock()
	for _, entry := range this.topics {
		if entry.tp.Equal(t) {
			entry.methods = append(entry.methods, mType)
			this.rwl.Unlock()
			return nil
		}
	}
	this.topics = append(this.topics, &topicEntry{tp: newtp, methods: []*method{mType}})
	// 与 SetConn 的订阅快照互斥。离线新增的订阅由下次建连负责。
	s := this.session.Load()
	this.rwl.Unlock()
	if s != nil {
		go this.on(s, t)
	}
	return nil
}

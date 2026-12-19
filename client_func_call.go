package event

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"runtime"
	"time"

	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/flags"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
)

// callbackInfo 记录当前回调的位置。仅在开启调试时解析函数名和源码位置。
type callbackInfo struct {
	topic   eventname.T
	method  *method
	index   int
	stage   string
	started time.Time
}

func (info callbackInfo) wrap(c *Client, req *msg.Msg, detail *msg.Error) *msg.Error {
	// 来源以当前请求为准，回调透传的嵌套调用错误也属于监听端。
	detail.Source = source.RemoteClient
	if !req.Flag.Has(flags.Debug) {
		return detail
	}
	name := ""
	if c.opt != nil && c.opt.name != nil {
		name = *c.opt.name
	}
	handler := "unknown"
	if info.method != nil {
		pc := info.method.function.Pointer()
		if fn := runtime.FuncForPC(pc); fn != nil {
			file, line := fn.FileLine(pc)
			handler = fmt.Sprintf("%s(%s:%d)", fn.Name(), filepath.Base(file), line)
		}
	}
	detail.Msg = fmt.Sprintf("[client:%s,topic:%s,event:%s,type:%s,serverSeq:%d,flag:%#x,"+
		"coder:%s(%d),args:%d,bytes:%d,timeout:%s,elapsed:%s,"+
		"stage:%s,callback:%d,handler:%s,err:%s]",
		name, info.topic, req.EventName, req.T, req.Seq, req.Flag, req.Coder, req.Coder,
		req.BodyCount, len(req.Data), time.Duration(req.TimeOut), time.Since(info.started),
		info.stage, info.index, handler, detail.Msg)
	return detail
}

func (this *Client) func_call(conn *Conn, req *msg.Msg) {
	et := req.EventName
	// 同一条消息的所有回调共享一个截止时间。未指定超时时直接同步调用。
	ctx := context.Background()
	if req.TimeOut > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeOut))
		defer cancel()
	}
	var errs []*msg.Error
	info := callbackInfo{stage: "match"}
	if req.Flag.Has(flags.Debug) {
		info.started = time.Now()
	}
	// runtime.Goexit 会执行 defer，但 recover 返回 nil，需单独记录回调流程是否完成。
	completed := false
	defer func() {
		if r := recover(); r != nil {
			errs = append(errs, info.wrap(this, req, Errf(errcode.HandlerPanic, "回调 panic:%v", r)))
		} else if !completed {
			errs = append(errs, info.wrap(this, req, Err(errcode.InternalError, "回调异常退出")))
		}

		var detail *msg.Error
		if len(errs) > 0 {
			detail = aggregateErrors(errs, errcode.StandardError, source.RemoteClient)
		}
		// 通知只在监听端记录一次聚合错误，不写响应。
		if req.T == msgtype.Send {
			if detail != nil {
				slog.Error("send callback failed", "event", et, "err", detail)
			}
			return
		}
		res := &msg.Msg{T: msgtype.Res, Seq: req.Seq}
		if detail != nil {
			for _, e := range errs {
				if e.Code == errcode.HandlerPanic {
					slog.Error("callback panic", "event", et, "err", e)
				}
			}
			setResponseError(res, detail, source.RemoteClient)
		}
		if err := writeClientMessage(conn, res); err != nil {
			slog.Error("func_call write res", "err", err)
		}
	}()
	this.rwl.RLock()
	var topics []topicEntry
	for _, e := range this.topics {
		if e.tp.Match(et) {
			topics = append(topics, *e)
		}
	}
	this.rwl.RUnlock()

callbacks:
	for _, e := range topics {
		info.topic = e.tp.GetEventName()
		for i, method := range e.methods {
			info.method, info.index, info.stage = method, i+1, "decode"
			args, err := this.parse(req.Coder, req.Data, int(req.BodyCount), method)
			if err != nil {
				errs = append(errs, info.wrap(this, req, ToError(err)))
				continue
			}
			if e.tp.IsReg {
				args = append([]reflect.Value{reflect.ValueOf(e.tp.FindStringSubmatch(et))}, args...)
			}
			info.stage = "invoke"
			err, stop := method.callUntil(ctx, args)
			if err != nil {
				errs = append(errs, info.wrap(this, req, ToError(err)))
			}
			if stop {
				break callbacks
			}
		}
	}
	completed = true
}

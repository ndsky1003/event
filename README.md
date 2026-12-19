# event

基于观察者模式的事件总线库：通过 TCP 在多个进程间做事件订阅/发布，典型场景是「多服务器配置文件检查」。请求和响应共用 `msg.Msg`，统一走 `coder.Msgp`，事件参数由 `msg.Msg.Coder` 声明（默认 `coder.Msgp`，即 msgpack）。

## 安装

```bash
go get github.com/ndsky1003/event/v2
```

> 注意：模块路径带 `/v2`，import 时必须带上。

```go
import "github.com/ndsky1003/event/v2"
```

## 快速开始

### 1. 启动服务端

```go
event.NewServer().Listen(":8080")
```

### 2. 监听者

```go
client := event.Dial(":8080", event.ClientOptions().SetName("client-1"))

// 普通模式：回调入参与 Emit 传参一一对应，且返回一个 error
client.On("db_op", func(a int, b string) error {
    // do something
    return nil
})

// 正则模式：topic 前后带 /，回调第一个参数固定为 []string（正则子匹配结果）
client.On("/db_[a-z]+/", func(match []string, a int, b string) error {
    // do something
    return nil
})

select {}
```

### 3. 发布者

```go
client := event.Dial(":8080")

if err := client.Emit("db_op", 1, "hello", &Person{Name: "飞毛腿1号", Age: 10}); err != nil {
    // handle error
}
```

### 4. 同机加速：Unix socket

发布者和监听者在同一台机器时，用 Unix domain socket 绕过 TCP 网络栈，单次 `Emit` 往返从 TCP 的 ~46µs 降到 ~26µs（快约 1.8 倍，单连接同步 QPS 从 ~22K 提到 ~39K）：

```go
srv := event.NewServer()
go srv.Listen("unix:///tmp/event.sock")

client := event.Dial("unix:///tmp/event.sock")
```

`unix://` 前缀走 UDS，其余（`:8080` 等）走 TCP；`Shutdown` 会自动删除 socket 文件。

`Listens` 可以一次混着监听多个地址——TCP 给跨机器、UDS 给同机：

```go
go srv.Listens(":8080", "unix:///tmp/event.sock")

remote := event.Dial("192.168.1.10:8080")    // 跨机器走 TCP
local := event.Dial("unix:///tmp/event.sock") // 同机走 UDS
```

## API

### 服务端

- `event.NewServer(opts ...*ServerOption)` — 创建服务端（`server` 类型未导出）。
- `Listen(url string)` — 监听单个地址，如 `":8080"`。**阻塞**，直到 `Shutdown`。
- `Listens(addrs []string)` — 监听多个地址（最后一个地址阻塞，其余各起一个 goroutine）。
- `Shutdown() error` — 关闭服务端：停止监听 → 断开所有客户端连接 → 停掉时间轮，并等已接进来的连接处理干净。**幂等**；会让阻塞在 `Listen`/`Listens` 里的调用返回。不调它的话 accept 循环与时间轮 goroutine 没有退出的一天。
- `IsShutdown() bool` — 是否已关闭。

服务端选项 `event.ServerOptions()`：

| 方法 | 说明 | 默认 |
| --- | --- | --- |
| `SetTimeout(time.Duration)` | 请求未指定正超时时，服务端等待监听者响应的默认时长 | `10s` |
| `SetHeartInterval(time.Duration)` | 心跳间隔（传输层看门狗周期） | `20s` |
| `SetSecret(string)` | 连接握手密钥，客户端需一致 | 空 |

### 关闭服务端

`Listen` / `Listens` 是阻塞的，`Shutdown` 要从另一个 goroutine 调，用它来返回：

```go
srv := event.NewServer()
go srv.Listen(":8080")

// ... 收到退出信号时
if err := srv.Shutdown(); err != nil {
    // handle error
}
```

`Shutdown` 关掉监听、断开所有客户端连接、停掉时间轮，并等已接进来的连接处理干净（幂等）。客户端会感知到断连，本地未完成的 `Call` 被结算成错误；客户端自己也要调 `Close()` 才会停止重连。

### 客户端

- `event.Dial(url string, opts ...*ClientOption) *Client` — 创建客户端，内置自动重连（拨号/握手失败时指数退避）与心跳。`Dial` 是异步的，返回时连接可能还没建立。
- `On(t eventname.T, Func any) error` — 向本地添加回调，由后台任务向服务端注册。离线时添加的订阅会在连上后注册。
- `Send(en eventname.T, args ...any) error` — 广播通知，仅返回本地校验、编码和入队结果。
- `Emit(en eventname.T, args ...any) error` — 发布，等所有监听者返回。
- `EmitAsync(en eventname.T, args ...any) *Call` — 异步发布。
- `EmitSomeOne(en eventname.T, args ...any) error` — 发布，随机选一个监听者投递（其余监听者不执行），等它返回。
- `EmitSomeOneAsnyc(en eventname.T, args ...any) *Call` — 异步版。
- `EmitFastest(en eventname.T, args ...any) error` — 发布，广播给所有监听者，谁先返回用谁（所有监听者都会执行，仅适合无副作用/幂等场景）。
- `EmitFastestAsync(en eventname.T, args ...any) *Call` — 异步版。
- `EmitBatch(en eventname.T, argsList ...[]any) []error` — 批量发布：并发发送同一事件的多个参数组合，等全部响应后返回。相比逐个同步 `Emit` 快约一个数量级（batch 上限受发送队列容量 512 约束）。
- `Builder() *builder` — 链式设置投递方式、事件名、发送选项和参数。
- `Close() error` — 彻底关闭：断开当前连接并停止重连，幂等。不用 `Close` 的话，客户端的重连 goroutine 与连接会一直存在。

客户端选项 `event.ClientOptions()`：

| 方法 | 说明 | 默认 |
| --- | --- | --- |
| `SetName(string)` | 客户端名称 | 空 |
| `SetSecret(string)` | 握手密钥 | 空 |
| `SetCheckInterval(time.Duration)` | 断线重连间隔（指数退避的起点） | `2s` |
| `SetHeartInterval(time.Duration)` | 心跳间隔 | `10s` |
| `SetTimeout(time.Duration)` | 客户端和服务端共用的请求超时，可用 `SendOptions().SetTimeout` 单次覆盖 | 关闭 |
| `SetIsWrapError(bool)` | 是否包装错误来源（本次发送的默认值，可被 `Builder`/`SendOption` 覆盖） | `true` |
| `SetCoderType(coder.T)` | 事件参数编码方式（`Raw`/`JSON`/`Msgp`） | `Msgp` |

### 异步调用

```go
call := client.EmitAsync("db_op", 1, "hello")
<-call.Done // 等待完成
if err := call.Err; err != nil {
    // handle error
}
```

超时优先级为单次发送选项、客户端默认值、服务端默认值。正值随 `Msg.TimeOut` 以 `int64` 纳秒传输。客户端从入队后计时，服务端从开始等待监听者时计时。单次设置非正值会关闭客户端计时，服务端回退到自己的默认值。

本地先超时会返回 `ClientDeadlineExceeded`，可用 `errors.Is(err, context.DeadlineExceeded)` 判断。服务端超时响应先到则返回 `ServerDeadlineExceeded`。已开始的回调仍可能继续执行。

批量发布（并发发多条、等全部，比逐个同步 `Emit` 快一个数量级）：

```go
errs := client.EmitBatch("db_op",
    []any{1, "a"},
    []any{2, "b"},
    []any{3, "c"},
)
for i, err := range errs {
    if err != nil {
        // handle error
    }
}
```

### 发布模式

需要执行结果时使用 Emit 系列。只需通知时使用 Send。

```go
// ① Emit：广播给所有监听者，等全部回包，任一报错则聚合返回。
err := client.Emit("job", data)

// ② EmitSomeOne：随机选一个监听者投递，其余监听者不执行回调。
//    适合「一件事只该被一个节点处理」的竞争消费者 / 防重复场景。
err = client.EmitSomeOne("job", data)

// ③ EmitFastest：广播给所有监听者，谁先回包用谁的结果。
//    注意：所有监听者都会执行回调（只取最快的一个），
//    因此只适合无副作用 / 幂等场景（多副本读、冗余计算）。
err = client.EmitFastest("job", data)

// ④ Send 广播通知，不等待响应。
err = client.Send("config.reload", version)
```

| API | 消息类型 | 投递 | 返回时机 |
| --- | --- | --- | --- |
| `Send` | `Send` | 广播全部 | 本地发送队列入队 |
| `Emit` | `Req` | 广播全部 | 所有监听者回包 |
| `EmitSomeOne` | `ReqRandOne` | 随机一个 | 被选中的那个回包 |
| `EmitFastest` | `ReqFastest` | 广播全部 | 最快的那个回包 |

`Send` 返回 nil 仅表示已入队，队列满时会等待空位。无监听者、远端投递失败和回调错误都不会反馈给发送方。通知不登记 pending，也不启动响应超时计时。监听端将同一条通知的解码和回调错误汇总为一条错误日志。`SetIsWrapError` 控制日志中的回调上下文。使用前请确保服务端和监听端均支持 `msgtype.Send`。

### Builder 链式发送

`Builder()` 默认广播并等待所有监听者响应，等同于 `BuildReq()`。可用 `BuildReqRandOne()` 随机投递给一个监听者，或用 `BuildReqFastest()` 广播并取最快响应。

```go
// 异步：拿到 *Call 自己等 Done
call := client.Builder().
    BuildEventName("db_op").
    BuildArgs(1, "hello").
    EmitAsync()
<-call.Done
if err := call.Err; err != nil {
    // handle error
}

// 同步：Emit() 内部已经等 Done
err := client.Builder().
    BuildEventName("db_op").
    BuildArgs(1, "hello").
    Emit()

// 指定消息类型，等价于 EmitSomeOne / EmitFastest
err = client.Builder().
    BuildReqRandOne(). // 随机选一个
    BuildEventName("db_op").
    BuildArgs(1, "hello").
    Emit()

err = client.Builder().
    BuildReqFastest(). // 广播取最快
    BuildEventName("db_op").
    BuildArgs(1, "hello").
    Emit()

// Send 始终广播通知，BuildReq 系列只影响 Emit 和 EmitAsync。
err = client.Builder().BuildEventName("config.reload").BuildArgs(version).Send()

// 单次覆盖发送选项：本次不包装错误（覆盖 ClientOptions 的默认值）
err = client.Builder().
    BuildEventName("db_op").
    BuildSendOption(event.SendOptions().SetIsWrapError(false)).
    BuildArgs(1, "hello").
    Emit()
```

## 吞吐从哪来

`Emit` 是**同步**的：发一条、等所有监听者回包、再发下一条。这种 stop-and-wait 模式下吞吐只由一件事决定：

```
QPS = 在途并发数 / 单条往返延迟
```

想提吞吐只有两条路：**加并发**，或**把往返摊薄（流水线）**。调传输层参数基本没用。

分进程实测（本机 loopback，服务端独立进程，单次实测；机器背景负载会让数字波动，建议交替跑取中位数）：

| 监听者 | 发布者 | `Emit` 同步 | `EmitAsync` 窗口 16 |
| --- | --- | --- | --- |
| 1 | 16 | 81,570 | 241,129 |
| 4 | 16 | 52,973 | 113,187 |
| 8 | 16 | 33,853 | 60,038 |
| 4 | 4 | 26,760 | — |
| 4 | 32 | 65,894 | — |
| 4 | 64 | 78,427 | — |

几个能直接拿去用的结论（「每条约」是单进程 loopback 实测，「总 QPS」是上面分进程多发布者并发的数）：

- **流水线比同步快 2~3 倍**。同样 16 条连接、4 个监听者：同步 53K，`EmitAsync` 每发布者窗口 16 在途 113K。原因不是"少等了"，而是连接上有了积压，`net.Buffers` 才真正攒到包：同步模式平均 **1.18 帧/writev**，流水线模式 **5.86 帧/writev**，writev 次数少 5 倍。
- **`EmitAsync` 窗口本身越大越好，但「总在途」别超 512**。窗口是「每个发布者的在途数」，总在途 = 发布者数 × 窗口；`msgChan`（监听者收包队列）容量 512，总在途超了就背压断连。之前「窗口 256 × 16 发布者」= 4096 在途打爆队列只跑到 75K，换成「窗口 16」= 256 在途稳定跑到 113K。单发布者或发布者少时窗口可以放心开大（攒批更多，batch 5.86 帧）。
- **攒批在同步模式下无货可攒**。每条连接同时只有一条消息在途，`writePump` 非阻塞排空 `sendChan` 时通道是空的，`net.Buffers` 只能一帧一发。它不是没用，是需要积压才有用。
- **扇出是主要成本**。监听者 1→4→8，吞吐 81K→53K→34K。一次 `Emit` 有 4 个监听者就是 10 帧（1 进 + 4 散 + 4 回 + 1 回），每帧一次 writev 一次 read。
- **单条往返延迟**：无监听者（纯 client→server→client，2 跳）约 **31µs**；每加一个监听者 +8~11µs，4 监听者（4 跳）约 **46µs**。
- **传输层已经贴着 syscall 地板**。CPU profile 里 86% 是 `writev` + `read`，编码/锁/分发加起来不到 3%。裸 loopback 每帧一次 writev 的地板是 422K 帧/s，同步模式实测跑到 310K 帧/s（73%）——所以再抠编码、抠拷贝都不会提吞吐，要提就得减少帧数或制造积压。
- **同机换 UDS 再快约 1.8 倍**：单连接 4 跳往返 46µs → 26µs（`unix://`），单连接同步 QPS 从 ~22K 提到 ~39K。分进程（服务端独立进程）差距会更大。
- **`EmitBatch` 让单连接吞吐再上一个数量级**：逐个同步 `Emit` 约 50µs/条，`EmitBatch` 并发发一批再等全部约 3µs/条（约快 16 倍）——本质是并发 + 攒批叠加。batch 上限受发送队列容量（512）约束，超了会触发背压断连。

## 事件匹配

- 普通 topic：精确匹配，如 `"db_op"`。
- 正则 topic：用 `/.../` 包裹正则，如 `/db_[a-z]+/`。单个 `/` 会返回格式错误。回调第一个参数固定为 `[]string`（即 `regexp.FindStringSubmatch` 的结果）。

事件名类型是 `eventname.T`（`type T string`），字符串字面量可直接传入，`string` 变量需显式转换。

## 监听回调约定

`On` 会检查回调签名，签名无效时返回错误。

- 必须是非 nil 的固定参数函数。
- 必须有且仅有一个 `error` 返回值。
- 普通 topic：入参类型与 `Emit` 传参一一对应。
- 正则 topic：第一个入参必须是 `[]string`，其后参数与 `Emit` 传参对应。

回调参数个数可与 `Emit` 传参个数不同：多了补零值，少了被忽略。类型不匹配会导致 msgpack 解码报错。

同一条消息的匹配回调顺序执行。单个回调返回错误或发生 panic 时，后续回调仍会执行。框架将 panic 记为 `RemoteClientHandlerPanic`。调用 `runtime.Goexit()` 会结束本次回调序列，记为 `RemoteClientInternal`。

当 `Msg.TimeOut > 0` 时，监听端从开始处理消息起计时，所有回调共享一个截止时间。预算耗尽后记录 `RemoteClientTimeout`，跳过尚未启动的回调。已启动的业务代码可能继续运行。发布端或服务端可能先超时。未指定正超时时（包括 `Send`），监听端不额外启动回调 goroutine，阻塞的回调会延后后续回调。

## 错误处理

`event.ToError(err)` 按回调规则将 Go 错误转为 `*event.Error`。传入 nil 返回 nil，普通错误使用 `BusinessStandardError`，类型化 nil 指针使用 `RemoteClientInternal`。单个自定义错误保留原码和包装上下文，多个独立错误按下文规则聚合。

调用成功时 `err == nil`。失败时用 `errors.As` 获取 `*event.Error`，用 `errors.Is` 判断本地错误链中的哨兵错误。错误码 0 表示未设置，回调返回的零码错误按 `BusinessStandardError` 回传。业务方从 1001 起定义自己的错误码。

`detail.WithCause(errs...)` 返回替换了本地错误链的副本，忽略 nil。直接调用 `detail.Unwrap()` 可读取各分支。标准库的 `errors.Unwrap(detail)` 只支持单错误接口，对 `*event.Error` 始终返回 nil。

`Error()` 只返回消息。需要同时显示状态码时，调用 `Detail()`。例如，`fmt.Errorf("outer: %w", event.Err(1001, "missing"))` 经回调返回后，关闭来源包装时，发布端读取的消息为 `outer: missing`，完整描述为 `code=1001 msg=outer: missing`。直接把 `*event.Error` 作为属性传给 `slog` 也会记录完整描述。

```go
const VersionConflict event.T = event.BusinessStandardError + 1

// 监听端回调可返回 event.Err(VersionConflict, "版本冲突")。
err := client.Emit("db_op", 1, "hello")
var detail *event.Error
if errors.As(err, &detail) && detail.Code == VersionConflict {
    log.Printf("版本冲突，trace=%s", detail.TraceID)
}
if errors.Is(err, event.ErrClientNoConnect) {
    log.Print("客户端尚未连接")
}
```

- 单个回调失败时，发布端能读取错误码、消息、附加数据和追踪 ID。业务回调返回的普通 Go 错误使用 `BusinessStandardError`（1000），经 `%w` 包装的自定义错误仍保留原码。本地错误链不会跨网络传递。
- 单个回调返回 `errors.Join` 时，只有一个分支就保留该错误的码和附加信息。多个分支全部为普通错误时使用 `BusinessStandardError`，含自定义错误时使用 `RemoteClientAggregateError`，并在文本中列出各自的业务码。外层用 `event.Errf` 显式指定的错误码优先。
- 多个回调或监听者返回普通错误时，监听端和服务端分别合并为 `RemoteClientStandardError` 和 `ServerStandardError`。若包含自定义错误，则分别使用 `RemoteClientAggregateError` 和 `ServerAggregateError`。合并后仅保留各项错误文本。监听端响应超过帧上限时返回 `RemoteClientResponseTooLarge`，服务端聚合后超限时返回 `ServerResponseTooLarge`。
- 发布者可用 `ClientOptions().SetIsWrapError(false)` 关闭来源包装，或用 `SendOptions().SetIsWrapError(false)` 覆盖单次发送。关闭包装仍保留状态码。默认包装时可用 `errors.Is(err, event.ErrServer)` 判断服务端回传的错误。
- 开启包装后，回调错误附带两端连接 ID、发布和转发序号、订阅与事件名、请求类型、标志、参数编码及大小、超时与监听端累计耗时、出错阶段、回调序号、函数名和源码位置。有 `TraceID` 时也会记录。源码位置指向函数定义，回调序号从 1 开始按订阅分别计数。框架不会主动拼入参数值。
- 注册确认和事件响应的 `T` 为 `msgtype.Res`，序号对应原请求。成功时 `BodyCount=0`、`Data=nil`。失败时 `BodyCount=1`，`Data` 是完整的 Msgp 编码的 `msg.Error`，与请求参数的编码方式无关。
- 收到 `Call.Done` 后可读取 `Call.Res` 和 `Call.Err`。本地校验失败、超时或断线等未收到响应的情况，`Call.Res` 为 nil。

## 注意事项

- **断线自动重连**：客户端 `Dial` 后会自动重连；拨号/握手失败时按 `SetCheckInterval` 指数退避（默认 2s 起步、翻倍到 32s 封顶），连接成功建立过则退避归零。
- **订阅生效时间**：`On` 返回表示本地回调已登记。服务端完成注册后才会向该订阅者投递事件。在这之前，即使用同一个客户端立即发布，也可能错过事件。
- 事件参数默认经 msgpack 反射编码，具体类型（结构体/切片/基本类型等）开箱即用，无需注册。但**接口（`interface{}`）参数会丢失具体类型**（如整数 `42` 可能解成 `int8`），请使用具体类型参数。
- 可选 msgp 快路径：对参数类型跑 `msgp` 生成 `*_gen.go` 后，**值类型参数**（`func(o Outer) error`）自动走 msgp（无反射，更快）；**指针类型参数**（`func(o *Outer) error`）仍走 msgpack（为支持 `nil`）。两者 struct 默认都编码成 map 格式，互通。
- 整数解码**不校验溢出**：`Emit` 传的整数与回调入参位宽不一致会静默截断（如 `int64(300)` 解成 `int8` 得 `44`，不报错），请保证 `Emit` 传参与回调签名类型严格一致。
- `Emit` 传 `nil` 指针会正确还原为 `nil`。
- 单个事件的参数个数受 `msg.Msg.BodyCount`（`int8`）限制，最多 127 个；超过会直接返回 `too many args` 错误，不会静默丢参数。
- **投递语义是 at-most-once**：没有匹配的监听者时，`Emit` 也会返回 `nil`。监听者收下请求后断线，发布者会拿到 `connection lost before response` 错误，事件是否已被处理无法确定，库不会自动重投。
- 监听者断线时，它欠着的请求会被**立即**结算（错误里带 `connection lost before response`），不会让发布者干等 `SetTimeout`。

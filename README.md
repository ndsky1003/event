# event

基于观察者模式的事件总线库：通过 TCP 在多个进程间做事件订阅/发布，典型场景是「多服务器配置文件检查」。消息框架（`Msg`）统一走 `coder.Msgp`，事件参数由 `Msg.Coder` 声明（默认 `coder.Msgp`，即 msgpack）。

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
| `SetTimeout(time.Duration)` | 等待所有监听者响应的超时 | `10s` |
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
- `On(t eventname.T, Func any) error` — 注册监听。连接未就绪时会同步阻塞到注册成功（保证 `On` 之后紧跟的 `Emit` 不丢）；`Close` 会打断这个阻塞。
- `Emit(en eventname.T, args ...any) error` — 发布，等所有监听者返回。
- `EmitAsync(en eventname.T, args ...any) *Call` — 异步发布。
- `EmitSomeOne(en eventname.T, args ...any) error` — 发布，随机选一个监听者投递（其余监听者不执行），等它返回。
- `EmitSomeOneAsnyc(en eventname.T, args ...any) *Call` — 异步版。
- `EmitFastest(en eventname.T, args ...any) error` — 发布，广播给所有监听者，谁先返回用谁（所有监听者都会执行，仅适合无副作用/幂等场景）。
- `EmitFastestAsync(en eventname.T, args ...any) *Call` — 异步版。
- `EmitBatch(en eventname.T, argsList ...[]any) []error` — 批量发布：并发发送同一事件的多个参数组合，等全部响应后返回。相比逐个同步 `Emit` 快约一个数量级（batch 上限受发送队列容量 512 约束）。
- `Builder() *builder` — 链式构建一次发送（可自定义消息类型/事件名/发送选项/参数），高级用法。
- `Close() error` — 彻底关闭：断开当前连接并停止重连，幂等。不用 `Close` 的话，客户端的重连 goroutine 与连接会一直存在。

客户端选项 `event.ClientOptions()`：

| 方法 | 说明 | 默认 |
| --- | --- | --- |
| `SetName(string)` | 客户端名称 | 空 |
| `SetSecret(string)` | 握手密钥 | 空 |
| `SetCheckInterval(time.Duration)` | 断线重连间隔（指数退避的起点） | `2s` |
| `SetHeartInterval(time.Duration)` | 心跳间隔 | `10s` |
| `SetTimeout(time.Duration)` | 请求入队后等待回包的超时，可用 `SendOptions().SetTimeout` 单次覆盖 | 关闭 |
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

`SetTimeout` 取正值时启用客户端超时，可用 `errors.Is(err, context.DeadlineExceeded)` 判断。超时只结束本地等待，远端已收到的事件仍可能继续执行。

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

### 三种发布模式

同一个 topic 支持三种投递方式：

```go
// 三选一：

// ① Emit：广播给所有监听者，等全部回包，任一报错则聚合返回。
err := client.Emit("job", data)

// ② EmitSomeOne：随机选一个监听者投递，其余监听者不执行回调。
//    适合「一件事只该被一个节点处理」的竞争消费者 / 防重复场景。
err = client.EmitSomeOne("job", data)

// ③ EmitFastest：广播给所有监听者，谁先回包用谁的结果。
//    注意：所有监听者都会执行回调（只取最快的一个），
//    因此只适合无副作用 / 幂等场景（多副本读、冗余计算）。
err = client.EmitFastest("job", data)
```

| API | 消息类型 | 投递 | 返回时机 |
| --- | --- | --- | --- |
| `Emit` | `Req` | 广播全部 | 所有监听者回包 |
| `EmitSomeOne` | `ReqRandOne` | 随机一个 | 被选中的那个回包 |
| `EmitFastest` | `ReqFastest` | 广播全部 | 最快的那个回包 |

### Builder 链式发送

`Builder()` 支持链式构建一次发送，可自定义消息类型、事件名、发送选项和参数：

```go
// 异步：拿到 *Call 自己等 Done
call := client.Builder().
    BuildEventName("db_op").
    BuildArgs(1, "hello").
    Send()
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
- 正则 topic：用 `/.../` 包裹正则，如 `/db_[a-z]+/`。回调第一个参数固定为 `[]string`（即 `regexp.FindStringSubmatch` 的结果）。

事件名类型是 `eventname.T`（`type T string`），字符串字面量可直接传入，`string` 变量需显式转换。

## 监听回调约定

`On` 注册的回调若不满足以下条件会直接 `panic`（这是设计行为）：

- 必须是一个 func。
- 必须有且仅有一个 `error` 返回值。
- 普通 topic：入参类型与 `Emit` 传参一一对应。
- 正则 topic：第一个入参必须是 `[]string`，其后参数与 `Emit` 传参对应。

回调参数个数可与 `Emit` 传参个数不同：多了补零值，少了被忽略。类型不匹配会导致 msgpack 解码报错。

## 错误处理

- 错误默认被包装以标明来源，可用 `errors.Is` 配合哨兵错误判断，如 `ErrClient`、`ErrServer`、`ErrClientEncode`、`ErrClientDecode`、`ErrConnClosed`（定义在 `err.go`）。
- 是否包装由**发布者**在发送时决定：`ClientOptions().SetIsWrapError(bool)` 设默认值，`Builder`/`SendOption` 的 `SetIsWrapError(bool)` 覆盖单次发送。这个开关写进 `msg.Flag` 的 bit0 随消息贯穿整条链路，统一控制远端监听者、服务端与发布者自身对错误的包装。

```go
// 默认包装（wrap=true）：错误里带完整来源链路
err := client.Emit("db_op", 1, "hello")
// err 形如：
//   ErrServer, Name:[sub], Err:[client:sub, topic:db_op, event:db_op, err:xxx]

// 用 errors.Is 定位错误大类
if errors.Is(err, event.ErrServer) {
    // 服务端侧错误
}

// 关闭包装（wrap=false）：拿到原始错误文本，链路信息被剥掉
err = client.Builder().
    BuildEventName("db_op").
    BuildSendOption(event.SendOptions().SetIsWrapError(false)).
    BuildArgs(1, "hello").
    Emit()
```

## 注意事项

- **断线自动重连**：客户端 `Dial` 后会自动重连；拨号/握手失败时按 `SetCheckInterval` 指数退避（默认 2s 起步、翻倍到 32s 封顶），连接成功建立过则退避归零。
- **`On` 会阻塞到注册成功**：连接没起来时 `On` 同步阻塞（隔 2s 重试），保证 `On` 返回后紧跟的 `Emit` 不丢；`Close` 会打断阻塞让 `On` 返回。
- 事件参数默认经 msgpack 反射编码，具体类型（结构体/切片/基本类型等）开箱即用，无需注册。但**接口（`interface{}`）参数会丢失具体类型**（如整数 `42` 可能解成 `int8`），请使用具体类型参数。
- 可选 msgp 快路径：对参数类型跑 `msgp` 生成 `*_gen.go` 后，**值类型参数**（`func(o Outer) error`）自动走 msgp（无反射，更快）；**指针类型参数**（`func(o *Outer) error`）仍走 msgpack（为支持 `nil`）。两者 struct 默认都编码成 map 格式，互通。
- 整数解码**不校验溢出**：`Emit` 传的整数与回调入参位宽不一致会静默截断（如 `int64(300)` 解成 `int8` 得 `44`，不报错），请保证 `Emit` 传参与回调签名类型严格一致。
- `Emit` 传 `nil` 指针会正确还原为 `nil`。
- 单个事件的参数个数受 `Msg.BodyCount`（`int8`）限制，最多 127 个；超过会直接返回 `too many args` 错误，不会静默丢参数。
- **顺序**：同一条连接上的消息按到达顺序处理，所以 `On` 之后立刻 `Emit` 不会丢事件。但**跨连接之间没有顺序保证**——发布者与监听者是两条连接时，先发的 `On` 注册帧与后发的 `Emit` 之间仍有一个网络往返的窗口，稳妥做法是等注册完成（`On` 在连接已就绪时是同步的）或重试。
- **投递语义是 at-most-once**：`Emit` 返回 `nil` 只代表所有监听者都回了包。监听者收下请求后断线，发布者会拿到 `connection lost before response` 错误，但事件是否已被处理无法确定，库不会自动重投。
- 监听者断线时，它欠着的请求会被**立即**结算（错误里带 `connection lost before response`），不会让发布者干等 `SetTimeout`。

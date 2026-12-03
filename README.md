# 通勤班车预订服务 (Shuttle Reservation Service)

按路段（segment）独立计容量的班车预订 Go 服务。一条路线由若干站点组成，
相邻站点之间的每个路段都有独立容量；订单可以跨多个相邻路段，也可以由在
不同站点上车的多个部件（part）组成，但**整单原子占位**——全部成功或全部不占位。

## 目录结构

```
types.go                     领域类型、错误（含 CapacityError 的最早不足路段与同版本余额）
trip.go                      单车次：逐路段台账、FIFO 候补队列、局部访问计数、快照
service.go                   并发安全服务：开班/预订/取消/查询/行进/截短/换车/改签
httpapi/server.go            JSON HTTP API（车次与订单端点）
httpapi/routes_extra.go      双班车端点：整组改签 / 车辆互换
cmd/shuttled/main.go         服务入口
reference_test.go            朴素参考模型：每次操作全路线重算 O(路线×订单)
scenario_test.go             场景与并发测试
differential_test.go         整线差分模糊测试 + 局部修改访问规模用例
httpapi/http_test.go         端到端 HTTP 测试（直接驱动 task/sample.json 场景）
```

## 核心设计

### 1. 逐路段台账，局部修改不重扫整条路线

每个车次持有 `ledger[segment] -> map[orderID]seats` 与逐路段容量数组。
一次预订/取消只访问其部件实际跨越的单元，`Result.SegmentAccesses` 如实报告
本次调用触达的路段单元数。

规模证据（`TestLocalizedAccessScale`，2000 个路段）：

| 操作 | 访问的路段单元 | 朴素全路线重算 |
|---|---|---|
| 单段剩余容量查询 | **1** | 2000 |
| 单段预订 | **3**（需求聚合+读占用+写台账） | 2000 |
| 长订单中取消 1 名乘客的 2 个路段 | **7** | 2000 |
| 截短尾部 500 段 | **1000**（仅尾部，前缀零访问） | 2000 |
| 20 次局部预订合计 | **60** | 10000 |

### 2. 半开区间 `[from, to)`：同站下车与上车互不冲突

在站点 S 下车的订单占用到 S 为止，在 S 上车的订单从下一路段开始占用，
两者不共享任何路段。

### 3. 原子整单与明确的失败报告

多部件订单先聚合每段需求，从最低路段下标开始校验，返回 `CapacityError`：
- `SegmentIndex/FromStop/ToStop`：**最早**容量不足的路段
- `Remaining`：该版本上的同版本余额
- `Version`：观察到余额时的车次版本
失败时不写入任何占位。

### 4. 发车后已驶过区段不可变

`Advance` 推进结算边界 `advanced`。任何触及 `index < advanced` 路段的修改
返回 `ErrSettled`。取消订单时自动裁剪到边界，已结清的路段占用保留在订单中。

### 5. 确定性候补（waitlist）

FIFO 队列；每次释放容量的操作后按队列顺序处理，每个候补订单只有在其
**全部**部件同时满足容量时才整体确认，否则原位保留；上车站已过或路线
截短导致行程失效的条目确定性过期（取消）。跨两段的候补不会被部分确认。

### 6. 双班车车辆互换与整组改签

- `SwapVehicles`：同路线两车次互换容量向量与车辆标识，**已上车团体留在
  原车**（台账不动），若任一目标车辆装不下当前在车占用则整体拒绝。
- `TransferGroup`：在转接站 `atStop`（必须正好是来源车次的结算边界）把整组
  移到另一车次。先校验目标车次每个新区段的合并容量，再提交；任何一组失败
  则全部回滚。来源车次上转接站之前的已结清区段作为不可变部件保留，原订单
  标记 `rebooked` 并记录新订单链接。

### 7. 乐观并发

服务以互斥锁串行化所有操作；`ExpectedVersion` 提供乐观版本控制，版本不匹配
返回 `ErrConflict`。每次成功变更递增车次版本。

## HTTP API

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/trips` | 开班（stops + 逐路段 capacity 数组） |
| GET  | `/trips` | 全部车次快照 |
| GET  | `/trips/{id}` | 单车次快照（逐段 capacity/used/remaining） |
| POST | `/trips/{id}/book` | 团体预订，body `{id, requests:[{from,to,people}], waitlist, expectedVersion}` |
| POST | `/trips/{id}/cancel/{orderId}` | 整单取消（自动保留已结清区段） |
| POST | `/trips/{id}/passengers/{orderId}` | 部分取消指定乘客与区间 |
| GET  | `/trips/{id}/remaining/{segment}` | 查询某段剩余容量（访问 1 个单元） |
| POST | `/trips/{id}/advance` | `{segments:n}` 行进，结算 n 个路段 |
| POST | `/trips/{id}/truncate` | `{segCount:k}` 分段截短并触发候补处理 |
| POST | `/trips/{id}/capacity` | 修改车辆容量（不可低于当前占用） |
| POST | `/transfers` | 整组改签 `{fromTrip,toTrip,group,atStop}` |
| POST | `/swaps` | 车辆互换 `{tripA,tripB}` |

容量不足统一返回 `409` 与结构化错误体（最早不足路段、同版本余额、版本号）；
已结算区段修改返回 `409 settled`；版本冲突返回 `412`；参数错误 `400`；
不存在 `404`。

## 运行

```bash
go test ./... -count=1      # 21 个测试：场景/并发/差分模糊/规模/HTTP
go run ./cmd/shuttled -addr :8080
```

## 验证方法

- **逐路段模拟对照**：参考模型与服务执行完全相同的随机操作序列
  （40 个种子 × 250 步，覆盖预订、候补、部分取消、行进、截短、扩容/缩容、
  换车、两班改签、失败回滚），每步比对两车次的容量/占用/版本/候补队列与
  每个订单的逐路段占用；容量错误还比对最早不足下标、余额与版本。
- **并发**：40 个并发预订抢占 10 座，恰好 10 单成功；两笔并发改签恰有一笔
  成功，失败方收到容量错误且源车次占用原样保留。
- **规模**：见上表，局部操作访问量为常数/仅与受影响尾段成正比，与路线
  总长无关。

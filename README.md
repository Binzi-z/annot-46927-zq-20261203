# 估价单合并与选择性撤回服务（Go）

维修顾问各自离线修改同一张估价单；第二天新改价政策到达后，经理需要**撤回某一次早期编辑**，
同时**保留之后其他人做的有效改动**。本仓库用纯 Go 标准库实现了一个带版本历史、确定性合并、
冲突拒绝、选择性撤回、历史读回与版本比较的估价单服务，并附带可重复测试、CLI 场景运行器、
HTTP 本机接口示例和 5 万行基准。

- 模块：`example.com/service-pilot/s08`，Go 1.22+（在 Go 1.27 / Windows 上验证）
- 零第三方依赖，`go test ./...` 即可重复验证全部行为。

## 30 秒验证

```powershell
# 全部单元/集成测试（含题目要求的四个小场景与 50k 行场景）
go test ./... -count=1

# 打印四个必测场景 + 50k 行基准的完整核对报告（退出码非 0 表示有失败）
go run ./cmd/demo

# 直接运行 task/sample.json 形态的场景夹具（输出 JSON 报告）
go run ./cmd/scenario task/sample.json

# 运行 examples/ 下的冲突/撤回夹具
go run ./cmd/scenario examples/scenario-cycle.json
go run ./cmd/scenario examples/scenario-anchor-deleted.json
go run ./cmd/scenario examples/scenario-move-dependency.json
go run ./cmd/scenario examples/scenario-retract-field.json

# 50k 行重复模拟基准
go test ./internal/estimate/ -bench=BenchmarkSimulateRetraction50k -benchtime=10x -run='^$'
```

`cmd/demo` 会逐项断言并打印：两次独立合法移动组合成环、锚点被并发删除、撤回后保留别人后改的
同一行独立字段（即 `task/sample.json` 的 `e-1`/`e-2` 情形）、依赖移动结果的后续编辑阻断撤回，
以及 50,000 行估价单上“改一个独立字段 + 撤回另一处移动”的读取行数 / 字段变更数 / 顺序依赖边数，
并验证旧版本仍可读。

## 本机 HTTP 接口示例

```powershell
go run ./cmd/server -addr 127.0.0.1:8080
```

> 注：在当前隔离沙箱内禁止监听 TCP 端口，因此本环境未实际启动服务器；HTTP 路由与处理器由
> `cmd/server/main_test.go` 通过 `httptest.ResponseRecorder` 全量在进程内验证（路由、JSON、状态码、
> 冲突流、`/api/scenario` 读取真实 `task/sample.json`）。在普通机器上上述命令可直接启动。

端点：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/healthz` | 健康检查 |
| POST | `/api/estimates` | 创建估价单，body `{"id":"quote-demo","rows":[...]}` |
| GET | `/api/estimates` | 列出估价单 |
| GET | `/api/estimates/{id}` | 读取当前 head 版本（`{meta,snapshot}`） |
| POST | `/api/estimates/{id}/packages` | 提交编辑包；冲突返回 `409` + `ConflictReport` |
| GET | `/api/estimates/{id}/versions` | 版本元数据列表 |
| GET | `/api/estimates/{id}/versions/{v}` | 读回指定版本完整快照 |
| GET | `/api/estimates/{id}/diff?a=0&b=2` | 比较两个版本（增删行、字段 old→new、位置变化） |
| POST | `/api/estimates/{id}/retract/simulate` | 只读模拟撤回，body `{"version":2,"editId":"e-1"}`（version 可省略=head） |
| POST | `/api/estimates/{id}/retract` | 执行撤回；被依赖阻断时返回 `409` 且状态不变 |
| GET | `/api/estimates/{id}/rows/{row}/history` | 某稳定行的编辑历史 |
| POST | `/api/scenario` | 直接运行 `task/sample.json` 超集场景夹具（无状态） |

curl 走查（Git Bash / WSL；Windows 上也可用 `curl.exe`）：

```bash
# 1) 用随附 sample 夹具跑完整“撤回 e-1、保留 e-2 的 note”流程
curl -s -X POST localhost:8080/api/scenario -d @task/sample.json

# 2) 创建一张 4 行估价单
curl -s -X POST localhost:8080/api/estimates -H 'Content-Type: application/json' -d '{
  "id":"q1","rows":[
    {"id":"a","quantity":1,"note":""},
    {"id":"b","quantity":1,"note":""},
    {"id":"c","quantity":1,"note":""},
    {"id":"d","quantity":1,"note":""}]}'

# 3) Alice 基于 v0 把 a 移到 c 之后（合法，顺序变为 b c a d）
curl -s -X POST localhost:8080/api/estimates/q1/packages -H 'Content-Type: application/json' -d '{
  "packageId":"p-alice","baseVersion":0,
  "edits":[{"id":"e1","op":"move","row":"a","anchor":"c","where":"after"}]}'

# 4) Bob 同样基于 v0 把 c 移到 a 之后 —— 两个合法移动组合成环，整包 409 拒绝
curl -s -i -X POST localhost:8080/api/estimates/q1/packages -H 'Content-Type: application/json' -d '{
  "packageId":"p-bob","baseVersion":0,
  "edits":[{"id":"e2","op":"move","row":"c","anchor":"a","where":"after"}]}'

# 5) 历史读回 v1 与版本比较
curl -s localhost:8080/api/estimates/q1/versions/1
curl -s 'localhost:8080/api/estimates/q1/diff?a=0&b=1'

# 6) 模拟撤回 e1（本场景无后续依赖，返回预览与稳定 hash），再执行
curl -s -X POST localhost:8080/api/estimates/q1/retract/simulate \
  -H 'Content-Type: application/json' -d '{"version":1,"editId":"e1"}'
curl -s -X POST localhost:8080/api/estimates/q1/retract \
  -H 'Content-Type: application/json' -d '{"version":1,"editId":"e1"}'
```

PowerShell 等价示例：

```powershell
Invoke-RestMethod -Uri http://127.0.0.1:8080/api/scenario -Method Post `
  -ContentType 'application/json' -InFile task/sample.json | ConvertTo-Json -Depth 10
```

## 数据模型与编辑包

估价单行有**稳定 ID**、`quantity`（数量，整数）、`note`（备注）、以及独立的顺序
`order: []string`（行 ID 序列；`rows` 为同序投影）。除两个一等字段外，任意额外字段
（例如新改价政策的 `price`）放在 `item.fields` / 编辑的 `fields` 中，享受完全相同的
基准记录与冲突规则。

编辑（`Edit`）支持四种操作，且同时兼容 `task/sample.json` 的紧凑写法：

```json
{
  "id": "e-1",
  "op": "update",                 // add | delete | update | move（可省略：有 row+quantity/note 即 update）
  "row": "p-1",                   // update/delete/move 的目标行；add 时为新行稳定 ID
  "quantity": 2,                  // 紧凑字段补丁（*int64）
  "note": "pick up",              // 紧凑字段补丁（*string）
  "fields": {"price": "1200"},   // 通用字段补丁（规范字符串值）
  "anchor": "p-2", "where": "after", // move / 锚定新增：after|before|first|last
  "item": {"id": "p-9", "quantity": 3, "note": "new"} // add 的完整行（可选）
}
```

编辑包（`Package`）指定基准版本：`{"packageId":"...","author":"...","baseVersion":0,"edits":[...]}`；
`base` 与 `baseVersion` 两种键都接受（`task/sample.json` 用的是 `base`）。

## 合并语义（与到达顺序无关的确定性内核）

服务为每个被接受的编辑记录其**基准依赖**：字段写入记录基准版本中该字段的规范值；顺序变更记录
基准版本的完整 `order`（`editRec.baseVals` / `editRec.baseOrder`）。每次接受包时，内核对
“全部已接受编辑 + 候选包”运行同一套确定性 `Merge`：

1. **并发删除/修改同一行**：删除编辑与 update/move 编辑来自互不包含对方结果版本的包
   （`a.baseVer < b.pkgVer && b.baseVer < a.pkgVer`，同包内按列出顺序视为一个连贯束）→
   `delete-modify` 冲突，列明行与两个编辑编号。
2. **同字段写入不同值**：并发的两个字段写都相对各自基准发生了真实改变且新值不同 →
   `field-write` 冲突，列明行、字段、两个编辑编号与对应值；同值并发写视为幂等合并；
   因果先后的写（后包基于含前包结果的版本）按赋值重放，后者生效。
3. **合并顺序成环**：把每个移动/锚定新增编译成有向 precedence 边——V0 主干链给出未移动行的
   规范相对序；被移动行在 V0 槽位的两条主干边移除；每次顺序变更贡献 `anchor` 边和一条按其
   **自身基准顺序**推导的邻接闭合边（例如 `move R after A` 在基准中 A 的后继为 S，则加
   `A→R` 与 `R→S`）。图中出现环即 `order-cycle`，迭代 DFS 提取确定性环，列明环上的行与
   形成环的编辑编号。
4. **锚点被删除**：顺序编辑引用的 anchor 被并发删除 → `anchor-deleted` 冲突。
5. 任一冲突：**整包拒绝**，服务状态不变，返回 `ConflictReport{conflicts:[...]}`（HTTP 409）。

无冲突时，最终顺序由约束图的 Kahn 拓扑排序得到，就绪节点按
`(V0 位置组, V0 下标, 行 ID)` 做确定性优先；新增行属于“新行组”按行 ID 定序——因此
**同锚点新增按行 ID 排序**，且整套结果与包到达顺序无关（测试
`TestArrivalOrderIndependence` 用正/反两种到达顺序比较完整快照哈希）。

## 选择性撤回

- 每个被接受的包产生一个不可变 `package` 版本（含完整快照与统计）；撤回成功再追加一个
  `retraction` 版本。所有旧版本永不修改、永不删除，因此**撤回前后及之后的历史查询都保留
  撤回前视图**（`GetVersion(v)` 始终可读）。
- 撤回 `(version, editID)` 先求该版本的**有效编辑集**（撤回版本继承其基准版本的有效集并去掉
  被撤编辑，支持链式撤回），然后：
  - **依赖检查（最小证据）**：只阻断“明确依赖被撤行或位置”的后续编辑——
    - 被撤的是 `add`/`delete`：之后编辑操作同一行或把它用作 anchor → `row-exists`；
    - 被撤的是 `move`：之后的 move/anchored-add 以被移动行作为 anchor → `order-position`，
      并附带来自顺序图的最小 witness 边（双方编辑各自贡献的约束边）；
    - 字段写是**字段级独立**的：之后修改同一行的其他字段（甚至同字段的新赋值）都不阻断；
      重放时跳过被撤编辑，其余赋值按序生效，所以“撤回早期改价/数量编辑，保留别人后改的备注/
      数量”自然成立。
  - 有阻断：`SimulateRetraction`/`Retract` 返回 `RetractionConflict` 与排序后的依赖边证据，
    **不追加版本、状态保持旧状**；重复模拟同一 `(version, editID)` 返回逐字节一致的报告
    （含 `previewHash`）。
  - 无阻断：用同一内核在“有效集去掉目标编辑”上全量重放得到预览；执行时追加撤回版本。
- `VerifyReplay()` 对每个存储版本用其有效编辑前缀重新 `Merge` 并与存储快照比对；
  `SequentialReplay()` 另提供一条朴素的逐包原语重放路径，对因果链与内核顺序结果交叉核对。

## 50,000 行基准（`cmd/demo` 与 `TestFiftyThousandScenario`）

合成 50,000 行 `r-000000 … r-049999`：

- V1：把 `r-025000` 移动到 `r-000100` 之后（待撤回的“另一处变更”）；
- V2：把独立字段 `r-000000.note` 改为新政策文案（字段变更 = 1）；
- V3：在 V2 上撤回 V1 的移动。

报告的关键计数（确定性，随代码固定）：

| 指标 | 值 | 含义 |
|---|---|---|
| `rowsInSnapshot` | 50000 | 快照行数 |
| `rowsRead` | 200000 | 撤回内核各扫描遍累计读取的行记录数（初始快照/索引、主干建图、Kahn 出队、结果装配共 4 遍 × 50k） |
| `fieldChanges` | 1 | 独立字段编辑实际改变的字段值数 |
| `orderDependencyEdges`（移动贡献） | 2 | anchor 边 `r-000100→r-025000` + 闭合边 `r-025000→r-000101` |
| `orderGraphEdges`（V1 图） | 49999 | 主干 49999 边移除被移动行的 2 条旧邻接、加入 2 条新约束后的总图边数 |
| 撤回后图边 | 49999 | 移动边移除，恢复纯 V0 主干 |

同时断言：V0/V1/V2 旧版撤回后仍可读（V0 中 `r-025000` 位置 25000；V1/V2 中位置 101）；
V2 撤回前视图保留新 note 与移动顺序；V3 中独立 note 保留且 `r-025000` 回到位置 25000；
两次模拟 hash 相同；全部 4 个版本 replay 核对通过。

参考性能（本机 Xeon / Go 1.27，`-benchtime=10x`）：`BenchmarkSimulateRetraction50k`
约 0.25 s/op、约 105 MB/op、403k allocs/op（迭代 DFS + 单次建图优化后）；
`BenchmarkVerifyReplay50k`（4 版本全量重放）约 0.87 s/op。

## 目录结构

```
go.mod
task/sample.json                  # 题目随附的场景夹具（CLI/HTTP 可直接消费）
examples/scenario-*.json          # 四个必测场景的可重复夹具
internal/estimate/
  model.go        # Item/Snapshot/Edit/Package/Conflict/Diff 类型与 JSON 规范化
  engine.go       # 确定性 Merge：冲突分析、顺序约束图、迭代环检测、Kahn 定序、物化、统计
  service.go      # 并发安全版本存储、ApplyPackage、Diff、RowHistory、VerifyReplay
  retract.go      # 选择性撤回、依赖阻断与最小证据、模拟/执行
  replay.go       # 朴素逐包顺序重放（交叉核对）
  scenario.go     # task/sample.json 超集夹具运行器
  bench.go        # 50k 合成基准与报告
  demo.go         # 四个必测小场景的可执行断言
  hash.go
  service_test.go # 全部行为测试
  bench_test.go   # 50k 基准
cmd/scenario/main.go  # 夹具 CLI
cmd/demo/main.go      # 场景 + 50k 报告 CLI
cmd/server/main.go    # HTTP 本机接口
cmd/server/main_test.go
```

## 测试覆盖（`go test ./...`）

- `TestSampleFixtureFile`：直接读取并运行 `task/sample.json`，断言撤回 `e-1` 后
  `p-1.quantity` 回到 1、`note="pick up"` 保留。
- `TestCycleOfTwoLegalMoves`：单移动各自合法（`a after c`→`b c a d`；`c after a`→`a c b d`），
  组合成环被拒，环行 `[a c]`、编辑 `[e1,e2]`；反到达顺序同一冲突；拒绝后 head 不变。
- `TestAnchorDeletedConcurrently`：并发删除 anchor 与移动引用 → `anchor-deleted` 及双方编辑号；
  基于删除后版本的移动在基准校验阶段报错。
- `TestConcurrentDeleteModifySameRow` / `TestConcurrentSameFieldDifferentValues` /
  `TestConcurrentSameFieldSameValueMerges` / `TestGenericPriceFieldConflictAndRetraction`。
- `TestSameAnchorAddsOrderedByRowID`：同锚点新增 `z-9`/`a-1` 无论到达顺序都排成 `a,a-1,z-9,b,c`。
- `TestArrivalOrderIndependence`：五类互不冲突编辑正/反顺序应用后完整快照 JSON 一致。
- `TestRetractKeepsLaterIndependentFieldAndHistory`：双次模拟逐字节一致、撤回后三版本视图
  （v1 旧数量、v2 撤回前、v3 数量回退且 note 保留）、行历史、replay。
- `TestRetractionBlockedByDependentMove`：依赖移动结果的后续移动阻断撤回，唯一 blocker 为
  `order-position` + 2 条 witness 边；重复模拟一致；执行不追加版本。
- `TestRetractMoveWithoutDependentsRestoresOrderAndKeepsField`：仅后续独立字段时撤回移动成功、
  顺序恢复、字段保留、旧移动视图可读。
- `TestChainedRetractionsCompose`：两次链式撤回正确复合；撤回已撤编辑报错；replay 通过。
- `TestDiffVersions` / `TestDuplicatePackageAndEditIDsRejected` /
  `TestReturnedSnapshotsAreIndependentCopies` / `TestSequentialReplayMatchesKernelForCausalChain`。
- `TestFiftyThousandScenario` 与 `TestDemoReportAllScenariosPass`。
- `cmd/server`：HTTP 层健康检查、`/api/scenario` 真实夹具、包应用/版本读/模拟撤回/执行撤回/
  head/diff/history/409 冲突流。

---
name: bugfix
description: Structured single-bug investigation and fix for new-api — root cause proof, cross-layer seam check, minimal fix, and Go/DB/Web anti-regression gates. Defaults to read-only if the user only asks for diagnosis.
---

# Bug Fix Workflow (new-api)

**共享约定：** 开始前遵守根 `AGENTS.md` 与 [工作区共享执行约定](../../rules/workspacerules.md)。若用户仅要求排查/诊断，保持严格只读；技能调用不自动授权 Git 提交或生产变更。

**流程：** `PROVE ROOT CAUSE → CHECK PARALLEL SEAMS → MINIMAL FIX → VERIFICATION GATES`

---

## Phase 1: PROVE ROOT CAUSE（证因与证伪）

1. 检查 `git status`，了解当前工作区基线，不覆盖无关改动。
   - 多轮修改尚未提交时，在动手前记录 HEAD，按相关路径保存 `git diff HEAD --binary -- <paths>`，另存必要的未跟踪源码。只在隔离副本中还原本轮起点，排除凭据、私有数据与无关文件。
2. 沿真实调用链双向追踪：
   - **Web 前端**：组件状态 / `web/src/features/**` 请求参数（含省略的可选字段与 i18n）
   - **Go 网关层**：`router/` → `middleware/`（鉴权、限流、配额）→ `controller/` → `service/` → `relay/`（上游协议转换与流式/任务响应）
   - **数据与缓存层**：`model/`（GORM 查询、事务、`lockForUpdate(tx)`）→ SQLite / MySQL / PostgreSQL 差异 → Redis / 本地缓存失效
3. **先证伪再动手**：确认对端代码没有已有补偿或约束，确保问题在真实运行态可触发，避免把假阳性“修”成新回归。
4. **平行入口扫网**：检查同类逻辑是否同时存在于同步 vs 流式（SSE）、OpenAI / Claude / Gemini / Responses 等多协议适配器、任务插件（`plugins/tasks/`）以及兼容旧路径与新 `maas_*` 路径中。

---

## Phase 2: MINIMAL FIX（最小根因修复）

1. 在问题源头或共享层做最小可维护修复，不掩盖下游症状，不顺手重构无关代码。
2. 遵守项目硬规则：
   - 触及计费/配额/用量/定价时，先完整阅读 [billing.md](../../rules/billing.md)。
   - 根模块 JSON 序列化使用 `common.Marshal` / `common.Unmarshal` 等封装（`relaykit/` 内使用 `kitutil.*`）；上游可选标量字段使用指针 + `omitempty` 以保留显式零值。
   - 行锁统一使用 `lockForUpdate(tx)`，避免单库专属 SQL 或 `gorm:"default:true"` 导致跨库迁移漂移。
   - 补齐定向回归测试（遵循根 `AGENTS.md` 测试原则：优先扩展现有测试文件，使用 `testify/require` 与 `testify/assert`，不按层散落重复单测）。

---

## Phase 3: VERIFICATION GATES（补丁后置验证）

按实际改动范围执行对应门禁：

1. **Go 编译与单测**：运行受影响包的 `go test`；若改动 `relaykit/` 或 `tokenkit/`，在对应模块内执行 `GOWORK=off go build ./...`（及 `go test ./...`）。
2. **三库兼容与并发门禁**（涉及 `model/`、迁移、原始 SQL、行锁或事务时）：按根 `AGENTS.md` 在真实 SQLite、MySQL、PostgreSQL 上验证迁移幂等与查询/锁行为；无法运行全部引擎时必须明确报告阻塞项。
3. **跨端契约与前端检查**（涉及 API DTO 或 `web/` 时）：核对前后端字段名、可选字段省略行为、错误码与 i18n 键（使用 `bun` 运行相关检查/测试/构建）。
   - 跨视图编辑时，分别在保存请求在途、保存成功但刷新未返回时切换布局并继续操作。另测后台刷新后未编辑直接失焦。核对写请求次数、字段与最终持久化值，区分连续增量和重复提交同一绝对值。
4. **Diff 红队反审（高风险改动必做）**：检查 `git diff` 确认改动最小、无多余调试代码并执行 `gofmt`。凡涉及**计费/账本、并发/行锁、状态机、异步 Worker、Webhook 或跨端契约**的修复，在向用户汇报前必须以独立只读视角对本次补丁逐项排查二阶副作用：
   - 持锁事务内是否新塞入了全局 Flush、网络 I/O 或另开 DB 连接？
   - 防重/限流/增量计算是否误用进程内锁（`sync.Map`/`sync.Mutex`）替代了 DB 行锁或 Redis 原子操作？
   - 新引入的状态、错误码或失败清理动作，下游消费者（Reconcile / Cancel / Retry / Delete / UI）是否全部识别？失败清理是否会误删并发成功方的活数据？
   - 依赖的配置/环境变量在**默认空配置部署**与**从有到无修改配置**两种边界下是否仍正确生效？
   - SQLite（单写并发=1）与 MySQL/PG（高并发）的批次上限、租约窗口与死锁重试是否对称？
   - 即时扣款与延迟刷库并存时，模拟缓存丢失、提交后并发回填、离线扣款和退款后恢复，以及旧节点尚未刷库的预扣。恢复后的首笔请求分别验证超额拒绝和足额放行，核对钱包、令牌、缓存与刷库后余额。
   - 引入任务隔离或延迟重试时，让队列只剩异常任务，在截止时间推进调度器。验证无需新任务唤醒也能按策略到期、恢复或清理，重复扫描不会重复退款。

---

## Phase 4: REPORT

禁止笼统宣称“所有问题已彻底解决/全系统零缺陷”。简明分三栏输出：
1. **本轮清单闭环**：根因证据（精确 `file:line`）、修复说明、检查过的平行入口；
2. **验证与红队反审结果**：实际执行的验证命令与结果，以及补丁二阶副作用自审结论；
3. **未覆盖边界与残留风险**：明确列出本次静态检查/单测无法覆盖的多副本压测、真实外部 Webhook/上游联调等边界。

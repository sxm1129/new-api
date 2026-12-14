---
name: code-review
description: Code quality, concurrency, and financial-integrity review for new-api — quick or deep mode with 2-round cross-examination across Go backend, GORM multi-DB, relay/billing, and React frontend. Strictly read-only unless the user asks to fix findings.
---

# Code Review Workflow (new-api)

**共享约定：** 开始前遵守根 `AGENTS.md` 与 [工作区共享执行约定](../../rules/workspacerules.md)。默认严格只读，在对话中交付审查报告；仅在用户明确要求修复时才修改代码。

**模式：** `quick`（单次 PR / 局部改动，1 轮）| `deep`（发版前 / 计费与并发核心 / 跨端改造，2 轮交叉证伪）

---

## 1. 核心准则：纵切接缝 + 两轮证伪

1. **按端到端业务纵切审查，不只按目录横切**  
   顺着真实调用链核对 **5 道接缝**：
   - **Seam 1（前端状态与传参）**：核对 `web/src/features/**` 真实请求 payload（含省略的可选字段）、切换实体时的状态重置、`toIntlLocale` / 货币格式化、7 语言 i18n 完整性。
     - 同一实体有多个编辑入口时，先打开旧快照，再从另一入口保存字段 A，原入口只改 B。检查请求是否携带过期的 A，并区分省略与显式零值。
   - **Seam 2（路由、鉴权与输入边界）**：`router/` → `middleware/`（认证、Casbin 权限、限流、OWASP 控点）→ `controller/` DTO 绑定与计费乘数上限校验（防 `Extra`/`metadata`/multipart 绕过）。
   - **Seam 3（Relay 协议与流式/任务语义）**：`relay/` 与 `relaykit/` 可选标量指针与零值保留、`streamSupportedChannels`、流式中断/缺失 usage 回退、异步任务超时/未知提交状态处理。
     - 对支持多种响应结构的插件，固定同一任务和完整用量，只改变响应包络、嵌套位置或增加一致的冗余字段。用本地上游夹具经实际宿主和插件核对终态、实扣额及请求次数，检查重复查询能否推翻首次成功。
   - **Seam 4（事务、并发与三库兼容）**：`service/` 与 `model/` 的事务边界（事务内禁止网络 I/O）、固定锁序与 `lockForUpdate(tx)`、幂等防重、SQLite / MySQL / PostgreSQL 语法与迁移兼容性、缓存失效闭环。
     - 沿 Seam 1 的交错写入核对事务中的实际更新字段、数据库回读与刷新结果。保存 B 后应保留另一入口已提交的 A，或明确报告版本冲突。
   - **Seam 5（计费与账务不变量）**：涉及计费/配额/价格/用量时，必须先完整阅读 [billing.md](../../rules/billing.md)，核对防负扣费/溢出、预扣-结算-退款守恒、冻结报价不被历史重算、消费日志与账务事实一致。
     - 资金确认后，分别注入令牌调整、消费记录、回执写入或交付失败，逐项核对资金、令牌、日志与用户可见结果。对不保留结果的任务，验证授权范围内仍可交付、恢复或幂等补偿，重试不会重复扣退。

2. **强制第二轮证伪（Deep 模式必做）**
   - **Round 1（发现）**：记录带精确 `file:line` 的候选问题；尚未读取对端源码确认的跨端假设标为 `Pending Cross-Check`，不得直接定为 Confirmed Bug。
   - **Round 2（交叉证伪与定级）**：读取上下游对端源码核实是否存在已有校验/补偿，淘汰假阳性；按真实可达性与影响校准级别：
     - 判断新增回归时，以本轮实际起点和候选版本运行同一反例，保持工具链、配置和夹具一致。只读 Go 复审可在临时目录用两份 `Replace` 映射运行 `go test -mod=readonly -count=1 -overlay <清单> -run '<用例>' <包>`。缺少可比基线时注明归因未确认。
     - **P0（阻断）**：资损/双扣/漏扣/负扣费、越权/认证绕过、并发死锁/数据损坏、跨库启动或迁移失败。
     - **P1（高危）**：主路径功能错误、跨端字段错配、缓存脏读导致核心行为异常、模块独立构建破坏（`relaykit`/`tokenkit`）。
     - **P2（中低）**：边界健壮性、错误提示/i18n 缺失、可维护性或非主路径缺陷。

---

## 2. 项目硬红线快检清单

- [ ] 根模块未直接调用 `encoding/json` 编解码（应走 `common.*`）；`relaykit/` 与 `tokenkit/` 无反向依赖根模块。
- [ ] 未使用失效的 GORM v1 `tx.Set("gorm:query_option", "FOR UPDATE")`；行锁走 `lockForUpdate(tx)`。
- [ ] 无单库专属 SQL/JSON 操作符、`ALTER COLUMN`（破坏 SQLite）或易漂移的 `gorm:"default:true"`。
- [ ] 认证/会话变更满足 OWASP 服务端校验要求且审计日志不泄露密钥/密码/可用 Token。
- [ ] 计费乘数（`n`、`max_tokens`、`seconds`/时长、分辨率等）在所有入口（含 passthrough/multipart/插件）均有上界校验。
- [ ] 前端未重复造已有共享组件，未把 `zhCN`/`zhTW` 直接传给 `Intl.*`。
- [ ] 5xx（含 `503`）响应不透出原始 SQL/驱动错误；Step-up 一次性 proof 在资源存在性与权限校验之后再消费；MySQL `type:text` 字段的应用层上限不超过 65,535 字节。
- [ ] 前端并发冲突判断精确匹配 `code === 'version_conflict'`（不误伤业务 409），且权限受限接口在查询 `enabled` 侧已按角色门控。
- [ ] **默认零配置可用性**：依赖环境变量或系统配置做白名单/回调校验的路径，在默认空值下不会阻断主流程（且从有到无修改配置时能即时清除旧状态）。
- [ ] **多副本无共享内存假设**：防重、限流、增量冲正与父子任务唯一性均在 DB 事务行锁或 Redis 原子操作内闭环，不依赖进程内锁，且不在释放锁后再另开事务写入（防 TOCTOU）。
- [ ] **跨端配置“真生效”**：前端暴露的配置/风控 UI 字段在生产运行时确有读取与执行链路，不存在仅落库不生效的“安慰剂 UI”。

---

## 3. 输出契约

```markdown
### 一、已确认问题（按 P0 → P1 → P2 排序）
- **[P0/P1/P2] 问题标题** — `path/to/file:L10-L25`
  - **接缝与触发条件**：具体调用链与复现条件
  - **影响**：资损 / 安全 / 兼容 / 功能影响
  - **修复建议**：最小根因改法

### 二、已证伪 / 排除项（Deep 模式）
- 列出经对端源码核验后排除的疑点及依据

### 三、残留风险与未验证边界
- 明确列出本次静态审查无法覆盖的运行态/多库/上游依赖项
```

若用户后续要求修复，切换至 [bugfix](../bugfix/SKILL.md) 执行最小修复与后置验证。

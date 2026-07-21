# WIP · 维度 C：Prior art（内部先例）+ Constraints（团队/隐私/合规）

研究目标：为「全量历史用量回填」找内部可参考先例与必须遵守的约束。
硬约束：**只报发现，不提方案**。证据以 `file:line` 或路径标注。

分支背景：当前工作树 = `tc-multica-usage-v2`（`tc-multica` 的 worktree，`.git` 指向 `tc-multica/.git/worktrees/...`）。
HEAD 提交 `3647563ea feat(usage): implement canonical accounting v2` —— 即 migration 121-126 + `usagev2`/`usageingest`/`jobs_usage_v2` 这套 canonical accounting v2 刚落地，尚无 v2 侧的历史回填通道。

---

## 1. 内部回填先例

### 1a. `backfill_task_usage_hourly`（rollup 派生表回填，任务点名的蓝本）
文件：`server/cmd/backfill_task_usage_hourly/main.go`、`server/internal/taskusagebackfill/backfill.go`（+ `hook_test.go`）。

**它回填的是哪张表**：从原始 `task_usage`（raw）重算 → 写入 `task_usage_hourly`（rollup 派生表）。是**派生汇总表的重算回填**，不是源数据 ingest。

**触发方式（两个 caller）**：
- 显式 operator CLI：`server/cmd/backfill_task_usage_hourly`（self-host 升级顺序，main.go:6-18 文档化：先上 101/102 建表+触发器 → 跑本命令 seed 历史桶 → 再上 103/104）。
- migrate 钩子：`taskusagebackfill.Hook`，在 migration 103 跑之前由 `cmd/migrate` 调用（backfill.go:6-13、MUL-2957），让从 v0.3.4 直升的 operator 在同一次 `migrate up` 内完成回填、避免踩 103 的 fail-closed 水位守卫。

**幂等保障**：核心是复用与 cron worker 同一个 SQL 窗口原语 `rollup_task_usage_hourly_window($from,$to)`——它对每个 dirty key 从 raw 重算并 **REPLACE** 桶（main.go:20-28）。因此重跑安全、部分完成可续跑、**无需先 TRUNCATE**。

**并发/断点**：
- Advisory lock `4246`（`AdvisoryLockKey`，backfill.go:38-51）串行化 cron / in-process scheduler / 其它 backfill / 混版滚动部署；赢者持锁、输者 no-op。锁在专用 session 连接上持有整个 run（main.go:96-115）。
- 按**月切片**顺序 walk `MIN(created_at)..MAX(created_at)`（main.go:117-180）。每切片独立事务（窗口函数内），SIGINT/SIGTERM 取消 ctx → Postgres 回滚在途切片，靠幂等设计从断点续跑（main.go:79-84）。
- 结束在 fresh context 上 **stamp 水位** 到 `now()-5min`（**用 DB 时钟，非 app 时钟**，防容器时钟漂移把水位盖到 DB 未来——MUL-2957 review blocker #3，backfill.go:60-63、338-354），使下一 cron tick 只处理回填地平线之后的事件、不重做。

**覆盖范围/节流开关**（main.go:65-71）：`--dry-run`、`--months-back N`（局部回填；因为水位仍会前进=永久丢弃 cutoff 之前的桶，必须再加 `--force-partial` 显式承认数据丢失）、`--sleep-between-slices`（节流：每切片扫 task_usage/agent_task_queue/agent/issue，多年历史是持续重负载，需与 DBA 协调维护窗口——main.go:29-34）。

**可复用模式（只描述其做法）**：月切片 walk + 与在线 worker 共享的幂等 REPLACE 窗口原语 + advisory lock 串行 + DB 时钟水位戳 + dry-run/节流/局部三开关 + fresh-context 收尾（unlock/stamp 不被取消跳过）。

### 1b. daemon ambient 用量「最近 N 天回填」（TEA-618 W2 · v0.4.24 · 源侧回填，检索中发现的第二先例）
git log：`d3cfb6aa6 feat(daemon): backfill last N days of ambient usage on first scan (TEA-618 W2)`、`616a23b27 docs(release): v0.4.24 ...(ambient usage 7-day backfill)`。
文件：`server/internal/daemon/config.go:64-69,118,476`、`server/internal/daemon/ambient_usage.go:36-51`。

- 有界窗口：`DefaultAmbientBackfillDays = 7`，env `MULTICA_AMBIENT_BACKFILL_DAYS`；**`<=0` = 关闭回填 → 退回 legacy forward-only seed（首扫不发射）**。早于 `now()-N天` 的事件永不发射。
- 版本戳幂等：`ambientBackfillVersion = 1` 戳在每个 collector state 上；state 的 `BackfillVersion` 低于常量即在下次扫描触发**一次性**窗口回填——同时覆盖全新 daemon（空 state）与已 seed 的 daemon 升级（forward-only 水位在、BackfillVersion=0）。**bump 常量即全队重跑回填，无需删 state 文件**（ambient_usage.go:36-42）。
- 原子 state：temp+rename 写盘，防崩溃中途留半截水位而丢历史（ambient_usage.go:95-110）。
- 隐私：回填路径同样只走 reduce，测试断言 backfill 路径无内容泄漏（`ambient_claude_test.go:245`）。

> 注意两先例的层次差异：1a 是**服务端派生表重算**（raw→rollup），1b 是**daemon 源侧把历史事件发射进 ingest 管线**。「全量历史回填」若指后者，1b 的「有界窗口 + 版本戳幂等 + 关闭即回退 forward-only」是最贴的形态；若指前者的 v2 等价物，注意 `jobs_usage_v2` 的 rollup 是 **dirty-queue 驱动**（见 §5 retention），与 task_usage_hourly 的水位/窗口模型不同。

---

## 2. cases / decisions 经验

- **case `cases/2026-06-04-runtime-token-usage.html`（v1 ambient 系统的复盘，与本任务同域，最相关）**：
  - 关键判断（:42-47）：**「Claude adapter 只向前 seeding（seed 不发射），不回填历史」**——v1 首扫明确**选择不回填**：记录每个现存文件的 EOF offset，之后只 tail 追加字节+全新文件从 0 读。理由：本机已有 961 份 transcript，回填全部历史=巨量首传。（本任务=推翻这个 v1 决定改为全量回填，须正视当初为何不做。）
  - 用量正确性（:29 完成标准 B1）：同 `(message.id,requestId)` 重复行去重后求和须 = ccusage 参考、**不被放大**；实测 961 文件去重 46841 vs jq 参考 46842（差 1 为末行无换行的延迟边界）。回填改变扫描范围时该不变量必须仍成立。
  - 规则候选（:54）：① schema/DB 层工作若共享 dev DB 停摆/镜像不兼容 → 起匹配 prod 镜像的一次性容器验证，勿销毁性重置共享 DB；② **给热表（如 agent_task_queue）加触发器必须跑完整测试套件当回归门**（它在所有无关测试每次操作都触发）；③ 本地 E2E 非后端 feature 验证面，用 Go 套件对已迁移 DB 验证。
- **decision `decisions/2026-06-03-local-log-privacy.md`**：见 §4，是隐私边界的单源约定。
- **case `cases/2026-06-11-tcm-team-overview-ui.html:129`（判断三）**：「无数据源的指标：宁可不显，也不造零值/假代理——用证据划界而非硬凑」。明确点到「建 issue_event/completed_at 基建 = 动写路径热点 + **无历史可回填**，是独立后端项目」，并援引 design-review 规矩 **B-D1（member-profile-card:22 已拒绝伪造 presence）**：禁造假数据。→ 对回填的约束：只回填有**硬证据**（真实 transcript）的数字，缺证据的桶不得造零值/合成值填充。
- **团队 CLAUDE.md「不能再犯的错」**（跨项目，与回填若引入 migration 直接相关）：
  - nullable 外键列 add_column 必须**显式命名 FK 约束**（否则 Alembic-autogen 式 downgrade 用 None 名 drop 不掉，迁移不可逆）。
  - 高频/大表 add_column + create_index 应评估 **CONCURRENTLY**，避免大表锁写。
  - 本机依赖用**避让端口**写进 .env.example/compose。

---

## 3. 团队 migration 规范在本仓 121-126 的印证

- **121/122/123/124/126 全是对新建空表的 CREATE TABLE**（`usage_accounting_scope`/`usage_event`/`usage_v2_hourly`/`usage_accounting_selection`/… 均本迁移内新建）。「nullable FK add_column 命名约束」「add_column+index CONCURRENTLY」这两条针对**既有热表 ALTER**的规则，对这些新表基本 N/A。
- **CONCURRENTLY 规则已被显式考量并留痕**：
  - `121_...up.sql:727-729`：「所有索引都建在本迁移内新建的空表上；CONCURRENTLY 会增加复杂度且不能共享这个多语句原子迁移；**没有既有热表被阻塞**」。
  - `122_...up.sql`（末尾注释）：「正常建索引比 CONCURRENTLY 更快更安全；**CONCURRENTLY 保留给之后对已填充热表的索引**」。→ 团队规则被主动遵守+justify。
- **唯一的 ALTER TABLE ADD COLUMN 在 `125_...up.sql:30-50`**：`usage_accounting_selection ADD COLUMN source_set_hash TEXT`——
  - 它**不是 nullable 外键**（是 hash 文本列），加法用「先 nullable 加列 → `UPDATE` 回填 → `ALTER ... SET NOT NULL` + 命名 CHECK `ck_usage_accounting_selection_source_set_hash`」三步（125:31-50），且该表是 124 新建的低量表、非热表 → CONCURRENTLY 规则不触发。
  - 全仓 FK/CHECK 约束**一律显式命名**（`fk_...`/`ck_...`），符合「命名约束」精神。
- **对本任务的推论**：若回填引入**新表/migration**（如 v2 回填水位/state 表，或给既有表补列），须遵守：nullable FK 列显式命名 FK 约束；只有触及**已填充热表**才需 CONCURRENTLY；本机依赖用避让端口。121-126 现状已合规，可照其模式办。

---

## 4. 隐私边界（reduce→上传链路证据）

- **声明**（`server/migrations/121_...up.sql:7-9`）逐字：「Privacy boundary: these tables accept only random identifiers, keyed-HMAC event keys, hashes, normalized counters and state. There is no path, prompt, response, tool I/O, cwd, credential or arbitrary payload column.」
- **reducer 只读数字+标识**（`server/internal/usagev2/claude.go:17-32`）：`claudeLine` 只反序列化 `sessionId / requestId / timestamp / message.id / message.model / usage{4 token 数}`；claude.go:11 注释「decoded into a numbers-and-identifiers-only shape」。`Occurrence.FileKey` = 「ledger-local opaque identifier, **not a path and not a server wire field**」（types.go:69-77）。`usagev2` 包「intentionally has no persistence, network, or server-rollup dependencies」（types.go:1-5）——**归约在本地纯函数内完成**。
- **上传 wire 契约只含 hash/计数**（`server/internal/usageingest/types.go`）：`Event/Claim/TaskCapture` 字段仅 `event_key/payload_hash/evidence_hash/baseline_hash/source_set_hash`（全部 `lowerHex64` = `^[0-9a-f]{64}$` 校验，types.go:21,507-511,554,583）+ token 计数 + `model_raw` + 时间戳 + UUID + 枚举。**wire 类型上不存在任何 content/prompt/path/response 字段**，`ValidateEvent/…` 强校验（types.go:506-590）。
- **decision `2026-06-03-local-log-privacy.md`** 立的「numbers leave the machine, words never do」是单源约定：type-level（上传结构体+表 schema 无 content 字段）+ test-level（反射断言无 `content|prompt|text|body` 字段、fixture 内容不出现在序列化 payload）+ fail-soft（按 key 抽取、畸形行跳过不整行反序列化）三重强制；「任何未来 adapter 继承此 doctrine 不变」。
- **回填对隐私的影响结论**：全量回填=在**本地读更多 transcript 原文**（整个 `~/.claude/projects/**` 历史 vs 最近 N 天）。但 **reduce→上传契约保证只有 hash/计数离开本机**；原文接触面仍是本地、瞬时（按 key 抽取、不落库、fail-soft）。因此**离机数据的隐私契约不因回填而扩大**——前提是回填复用同一 reducer + 同一 wire 校验路径；扩大的只是「本地读取范围」，本就是 daemon 职责域。v1 case 的隐私完成标准（:29）已是绿。

---

## 5. 账务 / 合规影响

- **无基于用量的计费/结算/对账/发票**：`server/internal/handler/cloud_billing.go` 是 **Stripe webhook 接收器**（Stripe→upstream 代理，cloud_billing.go:177-232），**不读** `task_usage/usage_event/usage_v2_*/ambient_usage`。全仓 `billing|invoice|settle|reconcil|refund` 命中的是 Stripe / cloud-PAT / credits 通道，**无一 JOIN token 用量表**。→ 覆盖历史用量数字**不影响任何钱的结算**。
- **用量数字的消费方=纯观测/看板**（read-only）：`packages/core/runtimes/queries.ts:26-83`（getRuntimeUsage / recordedUsage / by-agent / by-hour）、`packages/core/dashboard/queries.ts:6-28`（recorded-usage、usage v2 ambient per-person leaderboard / heatmap）。改历史数字=改这些看板的展示值。
- **Retention（硬约束，限制「能回填多远」）**：`server/internal/scheduler/jobs_usage_v2.go:95-116` + `prune_usage_v2_data(INTERVAL '90 days', INTERVAL '400 days')`：**raw `usage_event` 保留 90 天、rollup 保留 400 天**；dirty 队列**无**基于年龄的删除。v2 rollup 是 **dirty-queue 驱动**（`rollup_usage_v2_dirty()`，advisory lock 4248，每分钟 drain，jobs_usage_v2.go:11-72），非水位窗口 walk。
- **审计留痕 / 不可变（v2 by design 就把「改历史」高度约束住）**：
  - `usage_accounting_selection` 历史**append-only**、closed interval **immutable**，只有 future-open tail 可被关闭；写入只能走 `initialize/schedule/append` 函数（`125_...up.sql:194-232` 的 `usage_v2_guard_selection_history`）。
  - accounting generation 非 draft 即 **sealed/immutable**、retired/revoked 不可复活（121:183-260、125:97-192）；`handover_at` 一经设置**不可变**（121:557-588）。
  - 反复活账本：`usage_generation_revocation`（121:262-277）、`usage_event_tombstone`（121:331-347）**无 workspace/source FK、跨 workspace 级联删除存活**；claim 转移全量记 `usage_claim_transfer_audit`（121:531-553）；`source_revision` 必须**严格递增**（121:624-664）。
  - `usage_generation.oldest_correctable_at`（121:71）界定「可纠正的最早时刻」，`coverage_start_at` 界定覆盖起点。
- **结论**：账务无风险（无用量计费）。但「覆盖原有数据」在 **v2 设计层是被有意约束的**：(a) 90 天 raw 保留 → 无法重算 90 天前的 raw；(b) selection/generation 是 append-only+immutable+带 `reason`/`created_by` 审计 → 历史口径变更应走「新 generation/新 selection 区间」而非原地覆盖；(c) `oldest_correctable_at` 上界。叠加 case 2026-06-11「不造假数据 / design-review B-D1」。**decisions 目录无「用量数字可自由变更/需审计留痕」的单独决策**——但上述 v2 schema 触发器本身就是审计留痕机制的载体。

---

## 6. 外部通用模式（≤5，只列名+一句话，不展开不推荐）

1. **Idempotency / dedup key**：以稳定业务键（此仓 = HMAC(event_key)）去重，重放不放大。
2. **Point-in-time attribution**：把归属维度（owner/agent/project/task）在事件时刻**快照**下来（此仓已有 `*_snapshot` 列），回填按当时口径而非当下口径。
3. **Shadow table then atomic swap**：新口径写影子表、比对无误后原子切换（此仓 122 注释已用 shadow-deploy 语汇 + 124 的 `usage_accounting_selection` 区间切换即类似「选择器切换」）。
4. **Event replay / reprocessing from immutable log**：从不可变原始事件流重放重算派生层（此仓 = 从 `usage_event` 重算 contribution/hourly）。
5. **Watermark / checkpoint 可续窗口**：记录处理水位、按窗口切片、断点续跑（此仓 1a 的月切片+水位戳即此）。

（备选未选入：backfill-version stamp 全队重跑——见 §1b，属内部先例已覆盖。）

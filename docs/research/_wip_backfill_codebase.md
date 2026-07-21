# 维度 A — Codebase 现状与回填接入点（只报机制/事实，不含方案）

研究对象：全量历史用量回填（扫各成员本地历史 Claude/Codex transcript → 覆盖服务端用量 → 之后自动增量）。
代码库：`/Users/alienworm/multica/tc-multica-usage-v2`（Go 后端）。所有行号基于当前 checkout（HEAD `3647563ea feat(usage): implement canonical accounting v2`）。

新发现组件（不在原地图内）：
- `server/internal/usageevidence/evidence.go` — 直接调用 reducer 的独立离线调用点（`reduceCandidate:638`）。
- `server/internal/scheduler/jobs_usage_v2.go` — retention/rollup 定时任务的 Go 侧接线。
- `server/internal/usageledger/store.go migrateV1ToV2` = **本地 daemon SQLite ledger 的 schema 迁移**（加 `acked_at` 列 + tombstones 表），**不是**服务端 v1→v2 用量数据迁移。对"回填服务端"是红鲱鱼。

---

## 1. Reducer 契约（离线批跑结论）

入口签名：
- `usagev2.ReduceClaude(records []ClaudeRecord) Reduction` — `usagev2/claude.go:48`
- `usagev2.ReduceCodex(files []CodexFile, lineages map[string]CodexLineage) Reduction` — `usagev2/codex.go:121`
- `usagev2.ReduceCodexWithOrdinalState(files, lineages, ordinalState map[string]int) (Reduction, map[string]int)` — `usagev2/codex.go:132`

输入形状：
- Claude：`ClaudeRecord{Raw []byte; Occurrence Occurrence}`（`claude.go:10-15`）。`Raw` = 一整行 JSONL 原始字节。仅 `type=="assistant"` 且 message.id/requestId/sessionId/model + usage 齐全的行会被采纳（`claude.go:72-102`）。**整份历史所有行可一次性塞进一个 slice**；内部按 `(message.id, requestId)` 分组（`claude.go:55`），与 session/model/文件路径无关。
- Codex：`CodexFile{FileKey string; Active bool; Lines [][]byte}`（`codex.go:13-17`）。**多个整文件一次传入**；内部按 `lineageRoot+owner` 分组（`codex.go:152`）。fork/inherit 血缘由调用方通过 `lineages` 提供，parser 不猜父子（`codex.go:48-61`）；daemon 侧血缘由 `usageV2CodexLineages()`（`usage_v2.go:715`）构建。

输出：`Reduction{Events []Event; Gaps []CoverageGap}`（`types.go:106-110`）。`Event` 含 Provider/KeyParts/EventAt/ModelRaw/Tokens(5 桶)/State/Reason/Occurrences（`types.go:82-93`）。确定性输出（结果已排序）。

**离线/批量结论：能。** 包 doc 明写"无 persistence/network/server-rollup 依赖"（`types.go:1-5`）。铁证：`usageevidence/evidence.go:638-687` 的 `reduceCandidate` 手工 marshal 合成 JSONL 后直接调 `ReduceClaude`/`ReduceCodex`，无 DB/daemon/网络。可对整份历史文件集一次性跑。
注意点：`ReduceCodexWithOrdinalState` 的 `ordinalState` 用于跨增量扫描保持同时间戳事件身份稳定（`codex.go:126-136`）；一次性全量批跑传 `nil` 即可（`ReduceCodex` 就是这么做）。

---

## 2. handover 可改造点

列定义：`usage_accounting_scope.handover_at TIMESTAMPTZ`，可空（`migrations/121:17`）；CHECK 必须是 UTC 整点（`121:26-31`）。

不可变 + 必须未来（DB 触发器 `usage_v2_guard_handover`，`121:557-588`）：
- **一旦设置即不可变**：`121:565-569`（UPDATE 时 OLD 非空且改动 → `'usage handover_at is immutable once set'`）。
- **设置时必须是未来 UTC 整点**：`121:571-575`（NEW 非空且 (INSERT 或 OLD 为空) 且 `NEW.handover_at < v_next_utc_hour` → `'must be a future UTC hour'`；`v_next_utc_hour` = 当前小时截断 +1h）。
- 设置 handover 要求 `source_set_hash` 非空（`121:577-579`）。

Go 侧唯一写入点：`usageingest/service.go:1019` `UPDATE usage_accounting_scope SET handover_at=$2`（在 daemon source 注册 `registerIdentity` 内），值 = `reg.RequestedHandoverAt`；handler 捕获 `service.go:1014-1024`。**无 handler/admin HTTP 端点可设 handover。**
daemon 恒请求 now+2h：`daemon/usage_v2.go:409` `time.Now().UTC().Truncate(time.Hour).Add(2*time.Hour)`。Wire 校验 `isUTCHour`：`usageingest/types.go:469-472`。

**"为回填注册一个指向历史起点的 handover scope"：被 `121:571-575` 的未来整点触发器直接拒绝**（过去时间的 handover_at 在 INSERT/UPDATE 即 RAISE）。当前无任何代码路径设置历史 handover。

服务端"必须未来 / 不能早于 handover"的全部校验点：
| 位置 | 条件 | 报错 |
|---|---|---|
| 触发器 `121:571-575` | `NEW.handover_at < v_next_utc_hour` | must be a future UTC hour |
| 触发器 `121:565-569` | 改已设置的 handover | immutable once set |
| Go handler `service.go:1020` | 上面触发器抛错的捕获 | must be a future UTC hour |
| `append_usage_accounting_selection` `124:196-199` / `125:358-361` | `p_effective_from < v_next_utc_hour` | must start on a future UTC hour |
| 同上 `124:208-210` / `125:366-368` | `p_effective_from < v_scope.handover_at` | cannot precede handover |
| selection 历史守卫 `124:103-107` / `125:225-229` | 只能关闭未来 open tail | only future open tail may be closed |
| source-set rotation 排期 `125:289-292` | `p_effective_from < v_next_utc_hour` | rotation must start on a future UTC hour |

---

## 3. oldest_correctable_at（90 天硬墙）

定义：**存储列** `usage_generation.oldest_correctable_at TIMESTAMPTZ NOT NULL DEFAULT now()`（`migrations/121:71`）。不是读时计算，是每 generation 的水位线，**只单调前进**。CHECK `oldest_correctable_at >= coverage_start_at`（`121:85-89`）。

写入/前进：
- **注册时置为 now−90d**：`service.go:983` `oldestCorrectable = s.Now().UTC().Add(-90 * 24 * time.Hour)`（INSERT usage_generation）。rotation staging 路径同值：`service.go:678`。
- **prune 时前进**：`migrations/123:735-738` `SET oldest_correctable_at = GREATEST(oldest_correctable_at, v_raw_cutoff)`，`v_raw_cutoff = now − p_raw_retention`（`123:661`）。

90 天常量来源（**全部硬编码，无 env/配置项**；grep 确认无 RETENTION/CORRECTABLE 环境变量）：
- Go 字面量 `90 * 24 * time.Hour`：`service.go:983`、`service.go:678`
- migration 默认参数：`123:654` `p_raw_retention DEFAULT INTERVAL '90 days'`
- 定时任务字面量：`scheduler/jobs_usage_v2.go:100` `prune_usage_v2_data(INTERVAL '90 days', INTERVAL '400 days')`（无 env 绑定）

410 拒绝判定点：
- **事件摄取**：`service.go:88-89` `if row.Event.EventAt.Before(identity.OldestCorrectableAt) → requestError(http.StatusGone, "usage event is older than oldest_correctable_at")`。
- claim：`service.go:1469`（"claim is older than oldest_correctable_at"）；claim transfer：`service.go:207-208`。

含义：**新注册的 generation 的 oldest_correctable_at = now−90d，因此任何 EventAt < now−90d 的历史事件在摄取端即被 410。这是"全量历史回填"最硬的墙。** 注册时 oldest_correctable_at 非 registration 请求参数，服务端强制算出，无法请求更早值。

---

## 4. 覆盖（replacement）语义

`usage_event` PK = `(generation_id, event_key)`（`121:302`）。摄取**不是** `INSERT ... ON CONFLICT`，而是 `ingestEvent`（`service.go:1273-1442`）里"SELECT FOR UPDATE 现有行 → 按 source_revision 走状态机"：
- tombstone 命中 → terminal/tombstoned 拒绝（`1277-1292`；DB 触发器也禁重插 `121:629-636`）。
- 无现有行 → 直接 INSERT → `accepted`（`1302-1328`）。
- `new.source_revision < current` → `stale`，不写（`1333-1339`）（幂等/单调）。
- `== current` 且 payload_hash 相同 → `duplicate`，不写（`1340-1346`）。
- `== current` 且 hash 不同 → 记 `usage_event_revision_conflict`（`ON CONFLICT DO NOTHING` `1360`），**canonical usage_event 行不动** → `revision_conflict`（`1348-1380`）。
- `> current` → 校验状态迁移后 **原地 UPDATE** → `accepted`（`1408-1425`）。

⇒ **要"覆盖"一条已存在的服务端事件，必须用相同 `(generation_id, event_key)` + 更高 `source_revision` 重发。跨 generation 的写入是新行，永不覆盖旧行。** 重复摄取相同数据幂等（duplicate）。同 revision 不同 hash 不覆盖、走冲突表。

三条 replacement 机制各自作用：
1. **source_instance rotation（migration 125）**：本地 root 集合变化时，服务端为新 `source_set_hash` + 新 accounting generation 排期，在**未来整点**（`125:289-292`）切换；`schedule_usage_source_set_selection` 唯一 Go 调用点 `service.go:738`；`applyDueSourceSetRotation` 在 `authorizeIdentity` 开头到点应用（`service.go:1053`）。作用：把某未来时刻起的小时归到新 accounting generation。
2. **revoke**：`RevokeGeneration`（`service.go:296`）/`RevokeSourceSet`（`service.go:360`）写 `usage_generation_revocation`（反复活账本，无 workspace FK，`121:262-277`）并置 `status='revoked'`；revoke 触发器删活 contribution 但保留已发布 hourly 行直到 dirty 重算（`123:210-241`、`125:444-496`）；被 revoke 的 generation 再摄取 → 410（`service.go:915` 等）。daemon 侧客户端 `RevokeUsageV2SourceSet`（`usage_v2_client.go:122`）。
3. **usage_accounting_selection 窗口（migration 124）**：每 scope 一条 append-only (window→mode) 时间线，mode ∈ {legacy_selected, v2, legacy_compat}；`usage_selected_hourly` 视图（`124:305`）按小时裁定哪份数据权威。**这才是"哪份数据算数"的真开关**——替换靠 append 新 selection 区间，不改行。**关键现状：`append_usage_accounting_selection` 无任何 Go 调用点**（grep：Go 侧只调 `schedule_usage_source_set_selection:738` 与 `initialize_usage_accounting_selection:1032`）——v1→v2 的 selection cutover append 仅是 DB 原语，尚未接到任何 server/daemon 代码。

rollup 是"替换非增量"：contribution 全量重算 + dirty 队列 + 替换式 upsert（`migrations/123` 头注释 + `rollup_usage_v2_dirty_window:246`、`rollup_usage_v2_dirty:610`）。

---

## 5. v1 老表去留

- selection 下界钉死 1970、legacy tail 从 1970 起：`initialize_usage_accounting_selection` 插入 `tstzrange('1970-01-01', NULL, '[)')` mode `legacy_selected`（`124:154-160` / `125:262`）；窗口下界 CHECK `>= 1970`（`124:39`）。
- 不可变 handover U 是任何非 legacy selection 的地板：append 拒绝 `p_effective_from < handover`（`124:208-210`）。**⇒ 小时 < handover 恒为 `legacy_selected`。**
- `legacy_selected` 分支读的是**原始 v1 hourly 表**：`usage_selected_hourly` 第 1 个 UNION 读 `task_usage_hourly`（`124:331`），第 2 个读 `ambient_usage_hourly`（`124:372`），条件 `h.bucket_hour < s.handover_at`（`124:343`、`124:384`）。**所以 legacy 分支(124:306-385) 读的正是原始 `task_usage_hourly` / `ambient_usage_hourly`。**
- **selection 能否把"历史小时"切到 v2 或 legacy_compat？不能（对 < handover 的小时）**：`append_usage_accounting_selection` 拒绝 `p_effective_from < handover`（`124:208`）且 `< 下一 UTC 整点`（`124:196`）。`legacy_compat`/`v2` 只在小时 `>= handover` 生效（compat：`124:426-431`；v2：`124:461-465`）。历史小时（< handover）被钉在真实 v1 rollup，selection 机制无法重切。
- v1 源表：`task_usage`（migration 032）、`task_usage_hourly`（101）、`ambient_usage`（114 起）。migration 121 头注释明写这些在 cutover 前仍是生产读写路径（`121:3-5`）。

---

## 6. daemon 历史扫描

驱动：`usageV2Loop`（`daemon/usage_v2.go:110`）→ `scanSource`（`499`）→ `reduceUsageV2Root`（`648`）→ `readClaudeUsageV2`（`945`）/`readCodexUsageV2`（`970`）经 `walkUsageV2JSONL`（`990`）。

- `walkUsageV2JSONL` 每轮遍历 `source.root.TranscriptDirs` 下**所有 `*.jsonl`**：Claude `<root>/projects`（`usage_roots.go:83`）；Codex `<root>/sessions` + `<root>/archived_sessions`（`usage_roots.go:85-88`）。跳过 symlink 与 `.git`（`1001-1006`）。
- 两个 reader **每轮从字节 0 读整份文件**（offset 从 0 累加、所有行都 append：`945-967`、`970-987`）。返回的 `offsets` map 只是总长度/行数，**不是断点续读游标**。⇒ **reducer 本就对当前全量 transcript 语料整跑，天然全量、非字节增量。**
- 增量性在"逐事件"层：`usageV2Cursor` 按 eventKey→{Revision,Hash,State,EventAt} 存（`66-91`）；重跑后 payload 变化的事件 source_revision+1（`scanSource:536-543`）。
- **约束历史的唯一闸门 = 90 天 correction window**：`scanSource:516-524` 丢弃 EventAt < oldestCorrectableAt 的 cursor 项与 reduced 事件（**根本不入 outbox**）；`discardOutsideCorrectionWindow:1155-1167` 上传前再丢一次早于窗口的 outbox 事件。即便文件被整读整 reduce，早于 now−90d 的事件也被 daemon 侧静默丢弃，服务端也会 410。
- coverage 起点 = handoverAt：`reportCoverage:610` `fromHour = source.handoverAt`、`617` `CoverageStartAt=&source.handoverAt`；仅上报 hour >= handoverAt（`572` 若 handoverAt 不早于 closedThrough 则跳过），并有 31 天下界钳（`611`）。
- root 发现：`discoverUsageRoots`（`usage_roots.go:39`）认 `CODEX_HOME`/`CLAUDE_CONFIG_DIR` env + XDG(`~/.config/claude`) + provider-home(`~/.claude`,`~/.codex`)，realpath 去重（`47-104`）。

要"全量历史扫描"，复用/绕过点（仅列机制，不评方案）：文件枚举与整读天然全量（`walkUsageV2JSONL`/两 reader）；reducer 天然批量（见 §1）；被拦的是 §3 的 oldest_correctable_at（daemon 侧 `scanSource:522` + `discardOutsideCorrectionWindow:1156`，服务端 `service.go:88`）与 §2 的未来-only handover。

---

## 硬墙一览（供 §汇总引用）

1. 摄取 90 天墙：`service.go:88`（410）+ 注册置 now−90d `service.go:983`；90 天硬编码无 env（`service.go:983/678`、`123:654`、`jobs_usage_v2.go:100`）。
2. handover 必须未来且不可变：触发器 `121:571-575`/`121:565-569`，Go 捕获 `service.go:1020`；daemon 恒 now+2h `usage_v2.go:409`。
3. selection 必须未来且 ≥ handover：`append_usage_accounting_selection` `124:196-199`+`124:208-210`（`125` 同）；`append_*` 尚无 Go 调用点。
4. daemon 自我审查：`scanSource:522`、`discardOutsideCorrectionWindow:1156` 丢弃早于窗口事件。
5. 覆盖需同 `(generation_id,event_key)` + 更高 source_revision（`ingestEvent:1333-1425`）；tombstone 不可复活（`121:629-636`）。
6. 历史小时（< handover）恒 legacy_selected→读原始 v1 `task_usage_hourly`/`ambient_usage_hourly`（`124:331/372/343/384`）。

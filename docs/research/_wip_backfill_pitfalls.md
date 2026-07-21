# 维度 B：全量重扫历史 transcript + 覆盖服务端用量 —— Pitfalls / Foot-guns

> 研究目标：找出"全量重扫各成员本地所有历史 transcript 并覆盖服务端用量"的已知失败模式，结合本仓具体机制给证据。
> 硬约束：**只报坑（触发条件 → 后果 → 证据），不提方案/修复。**
> 关键前提：本仓有**两条**用量管线，坑的形态不同——
> - **v1**：`ambient_usage` + `task_usage`（migration 114/115），自然 ID 去重、读时 live join owner。
> - **v2 canonical**：`usage_event`（migration 121-126），HMAC event_key + source_revision + 90 天可纠正窗 + owner 快照。
> 下面逐坑标注命中哪条管线。

---

## 子问题逐条证据

### 1. 幂等 / 去重：重扫会不会重复计入？

**v1 ambient —— 跨扫幂等，但按 session 结构性过计。**
- 去重键 `uq_ambient_usage_key UNIQUE (runtime_id, provider, model, session_id, message_id, request_id)`，`ON CONFLICT DO NOTHING`。`server/migrations/114_ambient_usage_schema.up.sql:68-69`、`server/pkg/db/queries/ambient_usage.sql:26`。→ 重扫同一文件重发相同元组即 no-op，**跨扫幂等成立**（`ambient_usage.sql:5-9`）。
- **但 `session_id` 在键里**：Claude resume/fork 把旧 transcript 行**逐字复制**进新 session 文件（相同 message.id+requestId，新 sessionId），于是同一 assistant turn 每出现于一个 session 就被计一次；经验值 ~4-5% 的键跨 >1 session。`114:57-67`。→ 全量重扫会把每个 fork/resume 副本**如实重新物化**，这个 ~4-5% 过计是 v1 结构性内建，重扫不修复、只会确定性复现。
- `model` 也在键里（`114:69`）：同一 (session,message,request) 若跨扫报了不同 model 串（模型名归一化变更）→ 视为不同行 → 过计。

**v2 canonical —— 幂等强依赖 event_key + source_revision 稳定。**
- `usage_event` 主键 = `(generation_id, event_key)`。`server/migrations/121_usage_v2_canonical_schema.up.sql:302`。
- `event_key = HMAC(sourceSecret, KeyParts)`，`sourceSecret = HKDF-SHA256(installationSecret, source_instance_id)`。`server/internal/usageledger/identity.go:155-169`（DeriveSourceSecret）、`:173-177`（EventKey）。
- **HMAC 轮换 → key 漂移**：`source_instance_id` 是随机 UUID（`identity.go:127-129`），注释明写"secret reset 必须新建 source+generation，不复用任一 ID"（`identity.go:131-135`）。migration 125 引入的 scheduled source-set rotation 会铸新 generation（`applyDueSourceSetRotation` `service.go:756`、`889`）。→ 轮换/换 source/重置 secret 后，同一条历史行的 `generation_id` 与 `sourceSecret` **同时变**，产出**不同的 (generation_id,event_key)** → 作为全新事件插入，旧 rollup 未撤销 + 新事件重复计入 → **双计**。
- **source_revision 幂等**：`ingestEvent` 判重靠 client 提供的 `source_revision`：`< current` → "stale" 静默丢；`== current 且 payload_hash 相同` → "duplicate" no-op；`> current` → UPDATE 覆盖。`service.go:1333-1346`、`1408-1425`。→ 幂等只在 (event_key, source_revision, payload_hash) 逐字节一致时成立。

### 2. 成员归属：历史如何定 owner_id / agent_id？

- **task 归属**：`loadTaskSnapshot` 现查 `agent_task_queue → agent → issue`，要求 `q.id=taskID AND q.runtime_id AND a.workspace_id`；查不到 → **404 "task not found"**。`service.go:1735-1748`。仅用于 claim / task_capture。
- **纯 ambient 历史（无 task/claim）**：
  - v2：`usage_event.owner_id_snapshot` 在 (re)ingest 时写入 **`runtime.OwnerID`（当前值）**，INSERT 与 UPDATE 都是当前值。`service.go:1318`、`:1422`。contribution 里 ambient 分支取 `e.owner_id_snapshot`。`migration 123:91`。
  - v1：读视图直接 **live join `agent_runtime.owner_id`**，不物化快照。`migration 126_usage_v2_selection_source_set_history.up.sql:56`、`migration 124:357`；`114:101-103` 注释自陈"runtime re-attribution 无需 backfill"。
  - → 两条路都是"取当前归属"。**若某 runtime 的 owner 映射历史上变过**，全量重扫（或即便不重扫、仅读）会把该 runtime 的**全部历史 ambient 用量归给"现在"的成员**，历史归属不保留。
- `owner_id_snapshot` 无 FK（`121:298`、`122:76`），task/agent/runtime GC 不重写历史——但这也意味着快照写入时刻的 owner 才是唯一事实来源，重扫时刻 = 当前。

### 3. transcript 格式演进：reducer 兼容旧格式吗？

- **无版本判定字段**：`claudeLine`/`codexLine` 结构体均无 version 字段（`claude.go:17-32`、`codex.go:63-84`）；reducer 里 grep 不到任何 version 分支。KeyParts 硬编码 `"claude-v2"` / `"codex-v2"`（`claude.go:166`、`codex.go:527`）。
- **Claude 旧格式静默少算、零痕迹**：`parseClaudeRecord` 对非 `type=="assistant"`、或缺 `message.id/requestId/sessionId/model`、或 `model=="<synthetic>"`、或时间戳非 `RFC3339Nano` 的行**直接 return false**（`claude.go:74`、`:82`、`:85-88`），且 `ReduceClaude` 只 `continue`、**不产生 CoverageGap**（`claude.go:52-54`；对比 codex 会 emit gap）。→ 旧版 Claude transcript 字段改名/缺字段 → **静默漏解析，无 gap、无告警**，用量少算。
- **testdata 覆盖面**：仅当前格式变体，无"旧版本"fixture。`testdata/claude/`：`streaming_fork`、`payload_conflict`；`testdata/codex/`：counter_reset/inherited/invalid_cache/invalid_reasoning/missing_model/missing_token_count/model_epochs_aba/same_timestamp/concurrent_child/info_model_fallback。manifest 只钉 `taxonomy_version=2`（`claude_test.go:73-79`）。→ 没有任何测试锁定"旧 JSONL 格式仍可解析"。
- **parser 升级绑定新 generation → 双计**：同一 `generation_id` 上 `parser_version/taxonomy_version` 不可变，重扫若带新 parser_version → **409 "usage generation contract is immutable"**（`service.go:1003-1005`）。要改 reducer 必须换 `generation_id` → PK 变 → 同一历史行重复计入（同坑 #2）。

### 4. 保留期交互：90 天 raw + prune 会不会删掉刚回填的历史？

- **90 天可纠正窗 = 回填硬墙（最致命）**：新 generation 注册即把 `oldest_correctable_at = now-90d`（`service.go:983`；rotation staging 同值 `:678`）；prune 每日把它单调推进到 `now-90d`（`migration 123:735-738`）。`Ingest` 对 `EventAt.Before(oldest_correctable_at)` 的事件**直接 410 Gone 拒收**（`service.go:88-89`；task_capture 同理 `:207-208`）。→ **v2 全量重扫无法 ingest 任何早于 90 天的事件**，本地有多少历史都被 410 挡掉。
- **raw 保留 90 天**：`prune_usage_v2_data` 删 `usage_event WHERE event_at < now-90d AND updated_at < now-90d`（`migration 123:716-718`）。回填的 raw 行 `updated_at` 默认 now()，故不会被当日 prune 立刻删；但 `event_at` 老。
- **rollup 保留 400 天 → 回填 >400 天的桶被下一次 prune 秒删**：`DELETE usage_v2_hourly WHERE bucket_hour < now-400d`（`migration 123:740`；job 固定 90/400 `jobs_usage_v2.go:98-101`）。回填历史事件的 `bucket_hour = 旧 event_at`；若 <now-400d，rollup job 生成后被同日 retention **立即删除** → 白做 + churn。
- **回填的历史算 raw 还是 rollup？两者都是**：insert 进 `usage_event`（raw，`event_at`=旧、`updated_at`=now）+ 触发器 rollup 进 `usage_v2_hourly`（`bucket_hour`=旧 event_at 的 UTC 小时）。故同时受 raw(90d/event_at&updated_at) 与 rollup(400d/bucket_hour) 两套删除规则约束。
- prune 期间 `multica.usage_v2_pruning='on'`，删 raw 不 enqueue dirty（`migration 123:143-145`、`:54-69`），故删 raw **不撤销** rollup（rollup 独立活 400 天）——这也意味着若 event_key 漂移过（坑 #2），旧 rollup 永远回收不掉。

### 5. 原子性 / 断点续跑：跨多成员多机器中途失败？

- **单批次事务 = 全或无，但无跨成员/跨机全局事务**：`Ingest` 把整个 `req.Rows` 包在一个 tx 里（`service.go:57-102`，任一行 err → `return response,err` → `defer tx.Rollback`）。→ 单个 HTTP 批次原子。**但全量覆盖跨多成员、多机器、多批次**，各 daemon 各自发批；中途某批 410/409/404/网络失败 → 已提交批次留下、未提交的没进 → **部分成员/部分时段被覆盖、其余仍旧值的半覆盖态**，无全局回滚、无断点续跑协调点。
- **dirty 队列不丢但可积压**：dirty 行永不按龄过期（`jobs_usage_v2.go:18-20,74-76`、`migration 123:628-631`）；崩溃/重试/重叠靠 replacement 语义收敛（`migration 123:1-6`，SUM 重算而非增量）。→ 一致性最终能收敛，但注入中途崩溃时**已 enqueue 未 rollup 的桶会长时间显示滞后/中间态**。
- **GiST 排他约束（cutover 层，非 raw ingest）**：`usage_accounting_selection` 上 `EXCLUDE USING gist (scope_id WITH =, selection_window WITH &&)`（`migration 124:49-53`）；append 走 `FOR UPDATE` 串行（`124:201-204`、`:262-266`）。→ 若回填**联动**触发多个重叠 selection 窗口并发追加 → 排他违约/串行阻塞。对纯 raw 重扫影响小，仅当回填带 selection 切换时命中。
- selection 历史 append-only 不可改（`usage_v2_guard_selection_history` `124:63-115`）：回填想"重写"某段历史归属选择是被 trigger 硬拒的。

### 6. 时区 / bucket：UTC 与 event_at 来源

- **bucket 全 UTC**：`usage_v2_utc_hour(ts)=date_trunc('hour', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`（`migration 123:8-14`），所有 hourly/coverage/selection 表都有 UTC-hour CHECK（`122:38-42,101-105,187-191` 等）。v1 ambient 亦 UTC（`114:99-106`）。→ bucket 侧本身无 DST 歧义。
- **event_at 来源 = transcript 时间戳，offset-aware 解析**：Claude `time.Parse(RFC3339Nano, timestamp).UTC()`（`claude.go:85-88`、`:109`）；Codex 同（`codex.go:224`、`:248`）。→ **风险不在 DST，而在"解析即弃"**：任何**无 offset / 非 RFC3339Nano** 的旧时间戳 → Claude return false（整条丢）、Codex `continue`（该 checkpoint 丢，且**不发 gap**，除非整文件零 checkpoint 才发 `ReasonCodexMissingTokenCount` `codex.go:265-267`）。→ 老格式若曾写本地时间无时区，历史事件**桶内静默部分丢失**。

### 7. 量级 / 性能：百万级历史事件

- **单事务无服务端条数上限**：`Ingest` 对整个 `req.Rows` 单 tx（`service.go:57`），grep 不到 `MaxRows`/`len(req.Rows)` 上限。→ 巨批次 = 一个长事务持大量 `usage_event ... FOR UPDATE` 行锁（`service.go:1296-1301`）。
- **每事件写放大**：每条 usage_event insert/update 触发 BEFORE `usage_v2_guard_event_revision` + AFTER `usage_v2_event_refresh_after_write`（→ `usage_v2_refresh_event_contribution`：DELETE+INSERT contribution + enqueue dirty，`migration 123:46-136,154-166`）+ AFTER `usage_v2_record_event_tombstone`（`121:666-687`）。→ N 事件 = N×(多触发器 + contribution DELETE/INSERT + dirty upsert)。
- **rollup 吞吐瓶颈**：`rollup_usage_v2_dirty()` 每次仅 `p_limit=5000` 键（`migration 123:610-631`），job cadence 1 分钟（`jobs_usage_v2.go:24-26`）。→ 百万级 distinct rollup 键 → 排空 ≥ 数百分钟，dirty backlog 期间**读到的用量长期滞后于已注入 raw**（不丢，但不一致窗口很大）。
- v1 ambient rollup 走 created_at 水位线 + dirty（`114:72-96,145-164`），大批量回填同样把水位线后推、dirty 堆积。

---

## 坑清单（按严重度排序）

| # | 坑名 | 管线 | 触发条件 → 后果 | 证据 |
|---|---|---|---|---|
| 1 | 90 天 410 硬墙 | v2 | 重扫 event_at 早于 oldest_correctable_at(=now-90d) 的历史 → 服务端 410 Gone 拒收 → **90 天前历史根本无法回填** | service.go:88-89, 983, 678；migration 123:735-738；jobs_usage_v2.go:100 |
| 2 | event_key 随 source 轮换漂移 → 双计 | v2 | source-set rotation/新 source_instance_id/secret 重置 → generation_id+sourceSecret 同变 → 同历史行产出新 (gen,key) → 旧 rollup 不撤+新事件重计 | identity.go:131-135,155-177；migration 121:302；125 全篇；service.go:756,889 |
| 3 | parser/reducer 升级绑新 generation → 双计 | v2 | 改 reducer 必换 parser_version→同 generation 上不可变(409)→只能换 generation_id→PK 变→历史行重复计入 | service.go:1003-1005；migration 121:302,66-67 |
| 4 | ambient owner 取当前 runtime 非历史 | v1+v2 | runtime owner 映射变过 → 重扫把全部历史 ambient 归给"现在"的成员，历史归属不保留 | service.go:1318,1422；migration 126:56, 124:357, 114:101-103 |
| 5 | 本地 ledger 丢失 → 重扫被判 stale 静默丢 | v2 | 换机/从头重扫使 daemon 的 source_revision 从 1 重算 < 服务端现值 → "stale" 静默不覆盖 → "覆盖用量"目标悄悄失败 | service.go:1333-1338 |
| 6 | Claude 旧格式静默少算 | v2 | 行非 assistant/缺 id/requestId/sessionId/model 或时间戳非 RFC3339Nano → return false 且不发 gap → 零痕迹少算 | claude.go:74,82,85-88,52-54 |
| 7 | 回填 >400 天桶被下一次 prune 秒删 | v2 | 回填事件 bucket_hour<now-400d → rollup 生成后同日 retention 立即删 → 白做+churn | migration 123:740；jobs_usage_v2.go:100 |
| 8 | v1 ambient 按 session 结构性过计 ~4-5% | v1 | session_id 在去重键内 → Claude resume/fork 逐字复制的旧行跨 session 各计一次；全量重扫如实复现该过计 | migration 114:57-69 |
| 9 | 坏时间戳桶内静默丢(不报 gap) | v2 | codex token_count 行时间戳解析失败 → continue 不发 gap(仅整文件零 checkpoint 才发)；旧无 offset 时间戳 → 桶内部分静默丢 | codex.go:224-227,265-267；claude.go:85-88 |
| 10 | 无跨成员/跨机原子性 → 半覆盖 | v2 | 覆盖跨多成员多机多批次，中途 410/409/404/网络失败 → 已提交留下+未提交没进 → 部分覆盖态，无全局回滚/断点续跑 | service.go:57-102,96 |
| 11 | 百万级回填写放大 + rollup 严重滞后 | v1+v2 | 每事件多触发器+contribution DELETE/INSERT+dirty；单批次无条数上限持长事务锁；rollup 5000 键/分 → backlog 数百分钟，读值长期滞后 | migration 123:154-166,610-631；jobs_usage_v2.go:24-26；service.go:57 |
| 12 | task 归属 task_queue 行被 GC → 整批失败 | v2 | 历史 claim 靠现查 agent_task_queue；历史 task 行已删 → 404 → 整个 ingest 批次回滚失败 | service.go:1737-1748；Ingest:96 |
| 13 | GiST 排他/串行：并发 cutover 冲突 | v2 | 回填联动多个重叠 selection 窗口并发追加 → 排他违约/FOR UPDATE 阻塞(仅带 selection 切换时命中) | migration 124:49-53,201-204,262-266 |

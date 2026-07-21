# Research: 全量历史用量回填 (usage history backfill)

> 关联 TEA-1084 usage accounting v2 · 分支 feat/tea-1084-usage-accounting-v2 · 2026-07-20
> 详细逐维发现见同目录 `_wip_backfill_codebase.md` / `_wip_backfill_pitfalls.md` / `_wip_backfill_priorart_constraints.md`

## Question

我们能否、以及如何把各成员本地机器上**所有**历史 Claude/Codex transcript 的 token 用量全量回填进服务端,**覆盖**现有(v1 legacy + v2 canonical)用量数据,并让 daemon 之后继续自动增量同步?本文档只交付发现与选项,不做方案取舍(那是 Plan session 的事)。

## Findings

### Existing codebase(接入点与三道硬墙)

- **reducer 能离线批跑全量**:`usagev2/{claude.go,codex.go}` 是纯函数、无 DB/网络依赖(`usagev2/types.go:1-5`);`usageevidence/evidence.go:655/683` 已在手工喂合成 JSONL 直调。入口 `ReduceClaude([]ClaudeRecord)`(`claude.go:48`)、`ReduceCodex(...)`(`codex.go:121`),整份历史可一次性传入。**归约能力现成**。
- **daemon 扫描本就是全量**:两个 reader 每轮从字节 0 整读全部 `*.jsonl`(`daemon/usage_v2.go:945-987`),`offsets` 只是长度不是续读游标;`walkUsageV2JSONL:990` 遍历 Claude `<root>/projects`、Codex `<root>/sessions`+`archived_sessions`(`usage_roots.go:83-88`)。**全量扫描能力已在,唯一拦路是 90 天窗口**。
- **硬墙①:90 天 correction window(最硬)**:注册时 `oldest_correctable_at = now−90d` 硬编码 `usageingest/service.go:983`;摄取端早于该点直接 `410 Gone`(`service.go:88`)。90 天常量在 4 处硬编码、**无 env/配置项**(`service.go:983/678`、`migrations/123:654`、`scheduler/jobs_usage_v2.go:100`)。→ 90 天前的历史当前**根本进不去**。
- **硬墙②:handover 必须未来且不可变**:DB 触发器 `migrations/121:571-575`(未来整点)+ `121:565-569`(不可变);Go 捕获 `service.go:1020`;daemon 恒请求 `now+2h`(`daemon/usage_v2.go:409`)。→ 无法注册一个指向历史起点的 handover。
- **硬墙③:selection 必须未来且 ≥ handover**:`append_usage_accounting_selection` 校验 `migrations/124:196-199`(未来整点)+ `124:208-210`(不早于 handover)。→ selection 无法把 `< handover` 的历史小时切到 v2。
- **覆盖语义**:`usage_event` PK `(generation_id, event_key)`,摄取是 **source_revision 状态机**、非 `ON CONFLICT`(`ingestEvent:1333-1425`)。同 key + 更高 source_revision 才覆盖;跨 generation 只是新行(→ 双计风险)。三条 replacement 机制:① source-set rotation(`migrations/125`,唯一 Go 调用点 `service.go:738`,未来生效)② revoke(`service.go:296/360`)③ **usage_accounting_selection 窗口**(视图 `migrations/124:305` 裁定权威数据,是真正的开关)。**关键现状:`append_usage_accounting_selection` 全仓无任何 Go 调用点 —— v1→v2 的 selection cutover 只是 DB 原语、尚未接线**。
- **v1 老表**:历史小时(< handover)恒 `legacy_selected`,直读原始 `task_usage_hourly` / `ambient_usage_hourly`(`124:331/372`);dashboard by-person 现在读的就是 v1(`dashboard.go:223`)。

### Prior art(内部先例 + 外部模式)

- **内部先例 1 · `backfill_task_usage_hourly`**(`server/cmd/backfill_task_usage_hourly` + `internal/taskusagebackfill`):从 raw `task_usage` 按月切片 walk、重算派生表 `task_usage_hourly`;幂等靠复用 cron 同款 SQL 窗口原语 REPLACE 桶(可续跑、免 TRUNCATE);advisory lock 4246 串行;结束用 **DB 时钟**戳水位;开关 `--dry-run / --months-back / --sleep-between-slices`。是**派生表重算**蓝本。
- **内部先例 2 · daemon ambient「最近 N 天回填」(TEA-618, v0.4.24)**:有界窗口 `DefaultAmbientBackfillDays=7`、`<=0` 退回 forward-only seed、`ambientBackfillVersion` 版本戳幂等(bump 即全队重跑)、原子 temp+rename state。**这是源侧回填,最贴"从源头补历史"**,是最相关蓝本。
- **外部通用模式**:idempotency/dedup key · point-in-time attribution(快照维度) · shadow table + atomic swap · event replay from immutable log · watermark/checkpoint 可续窗口。

### Pitfalls(失败模式,按严重度;v1=ambient/task 管线,v2=usage_event 管线)

1. **[90天410硬墙·v2]** 重扫 event_at 早于 `oldest_correctable_at` → 410 拒收,90天前历史无法回填(`service.go:88-89,983`;`migration 123:735-738`)。
2. **[event_key 随 source 轮换漂移·v2]** source-set rotation / 新 source_instance / secret 重置 → 同历史行产新 `(gen,key)` → 旧 rollup 不撤 + 新事件重计 = **双计**(`identity.go:131-177`;`migration 121:302`;`125`)。
3. **[parser 升级绑新 generation·v2]** 改 reducer 必换 parser_version → generation 不可变(409)→ 换 generation_id → PK 变 → 重复计入(`service.go:1003-1005`)。
4. **[ambient owner 取当前 runtime 非历史·v1+v2]** runtime→owner 映射变过 → 重扫把全部历史 ambient 归给"现在"的成员(`service.go:1318,1422`;`migration 126:56,124:357`)。
5. **[本地 ledger 丢失→重扫判 stale 静默丢·v2]** 换机/从头重扫使 source_revision 从 1 重算 < 服务端现值 → "stale" 不覆盖 → **覆盖悄悄失败**(`service.go:1333-1338`)。
6. **[Claude 旧格式静默少算·v2]** 行缺 id/requestId/model 或时间戳非 RFC3339Nano → `return false` 且不发 gap → **零痕迹少算**(`claude.go:74,82,85-88`)。
7. **[回填 >400 天桶被 prune 秒删·v2]** bucket_hour < now−400d → rollup 生成后同日 retention 立即删 = 白做 + churn(`migration 123:740`;`jobs_usage_v2.go:100`)。
8. **[v1 ambient 按 session 结构性过计 ~4-5%·v1]** session_id 在去重键内 → Claude resume/fork 逐字复制行跨 session 各计一次,重扫如实复现(`migration 114:57-69`)。
9. **[坏时间戳桶内静默丢不报 gap·v2]** codex token_count 时间戳解析失败 → continue 不发 gap(`codex.go:224-227,265-267`)。
10. **[无跨成员/跨机原子性→半覆盖·v2]** 覆盖跨多成员多机多批次,中途 410/409/404 → 部分覆盖态无全局回滚(`service.go:57-102`)。
11. **[百万级写放大 + rollup 严重滞后·v1+v2]** 每事件多触发器 + contribution DELETE/INSERT + dirty;rollup 5000 键/分 → backlog 数百分钟读值滞后(`migration 123:154-166,610`;`jobs_usage_v2.go:24-26`)。
12. **[task 归属 task_queue 被 GC→整批失败·v2]** 历史 claim 靠现查 agent_task_queue,行已删 → 404 → 整批回滚(`service.go:1737-1748`)。
13. **[GiST 排他/串行并发 cutover 冲突·v2]** 回填联动多个重叠 selection 窗口并发追加 → 排他违约/阻塞(`migration 124:49-53`)。

> 补充:v1 ambient 重扫本身跨扫幂等(`ON CONFLICT DO NOTHING`,`ambient_usage.sql:26`);双计风险集中在 v2 的 key 漂移;owner 两条管线都"取当前值"不保留历史归属;reducer 无格式版本判定,旧格式失败一律静默。

### Constraints(团队 / 隐私 / 合规)

- **隐私(离机不扩大)**:reduce 在本地纯函数完成、只读数字+id(`usagev2/claude.go:17-32`),wire 仅 hash/计数(`usageingest/types.go:507-511` 全 `^[0-9a-f]{64}$` 校验),`migration 121:7-9` 声明无 path/prompt/response 列。**回填只扩大本地读取范围,不扩大上传面**。
- **Retention 限深度**:raw `usage_event` 90 天、rollup 400 天(`jobs_usage_v2.go:95-116`)。90 天前无 raw 可重算。
- **改历史被 v2 设计约束**:selection append-only、generation/handover 一经 seal 即 immutable、`oldest_correctable_at` 有上界。口径变更设计意图是**走新 generation/selection(带 reason/created_by 审计)而非原地覆盖**。
- **migration 规范已被遵守**(121-126):新建空表为主;CONCURRENTLY 显式 justify 留给热表;125 唯一 ADD COLUMN 非 FK、走 nullable→UPDATE→SET NOT NULL+命名 CHECK。回填若新增表/列须沿用:nullable FK 命名约束、热表才 CONCURRENTLY、依赖用避让端口。
- **v1 曾明确「seed 不发射、不回填历史」**(case 2026-06-04)——**本任务即推翻该决策**,须正视当初"961 文件巨量首传"的顾虑;去重不放大不变量(B1)须仍成立;"无证据不造假数据"(case 2026-06-11 / design-review B-D1)。
- **账务影响:无风险**。`cloud_billing.go` 是 Stripe webhook,不读任何用量表;全仓无用量计费/结算/对账/发票依赖这些数字;消费方仅 dashboard/runtime 观测端点。

## Open questions(进 Plan 前必须解决)

1. **90 天窗口怎么破?** 这是最硬墙,而"全部历史"必然大量超过 90 天。是给 backfill 事件豁免 `oldest_correctable_at`、还是另开一条不经 correction-window 的通道?这决定整个架构。
2. **"覆盖"以谁为最终权威、走哪条 replacement?** selection cutover 尚未接线,且当前禁止 `< handover` 的历史 selection。是扩展 selection 允许历史窗口(需放宽 124:196/208 校验 + 审计),还是新建"历史回填专用"记账路径?
3. **owner/agent 历史归属**:纯 ambient 历史无 task,owner 只能取"当前 runtime owner"。历史上映射变过时,接受"按当前归属"还是要 point-in-time 快照?
4. **event_key / generation 稳定性**:全量重扫要幂等,必须冻结 source_instance/secret 与 parser_version,否则双计。回填期间如何锁定这些标识?
5. **v1 老表最终去留**:覆盖成功后 v1 legacy 数据停读、迁移还是并存?dashboard by-person 何时、如何从 v1 切到 v2?
6. **范围与量级**:历史追溯多久?多少成员?预估事件量级(直接决定 pitfall 11 的性能设计与 pitfall 7 的 400 天上限冲突)。
7. **本地 ledger 一致性**:换机/ledger 丢失导致 source_revision 重置 → stale 静默丢(pitfall 5)。全量回填如何处理各成员的 ledger 状态?

## Recommended approaches(options, not decisions)

1. **源侧扩窗回填(TEA-618 蓝本扩展)**:把 daemon ambient backfill 的有界窗口(7 天)扩到"全部历史",配 `oldest_correctable_at` 对 backfill 豁免,走现有 ingest 通道复用 event_key 幂等。*触及:90 天硬墙、版本戳全队重跑机制。*
2. **独立历史回填通道(bypass correction window)**:新建专门 backfill ingest 端点/服务,不经 90 天校验,离线 reducer 全量历史事件直写 `usage_event` + 一条历史 selection 切到 v2。*触及:selection 历史窗口放宽 + 审计留痕。*
3. **v1 层重算覆盖(backfill_task_usage_hourly 蓝本)**:不碰 v2,直接在 `ambient_usage`/`task_usage` 全量重扫覆盖,dashboard 继续读 v1。*最小改动,但停留在 legacy_unverified 口径,不满足 canonical 目标。*
4. **Shadow table + atomic swap**:全量历史先写影子表,校验无误后原子切换。*重但安全,契合"覆盖原有数据"诉求。*

> 以上为选项,取舍留给 Plan session。

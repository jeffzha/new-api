# 索引变更与发布规则

## 国内产品代理商发件调度索引 v1（2026-12-15，工具交付，未在目标库执行）

由聚合管理同区域共享代理商主库 `public.agency_hub_ops_events`，非日志库、非 OPS 库。新库仍由原 ORM 建全量索引。下表只用于 PostgreSQL 16 在线准备；MySQL、SQLite 继续使用原索引和查询。不同网关按实际库分别验收，不共用回执。主键 `agency_hub_ops_events_pkey`、事件唯一键 `uidx_agency_ops_event`、复核 `idx_agency_ops_reviewed` 必须有效，全程不变。

| 用途 / lane | 正式名 | 备用名 | 旧全量键 | 新活动键和条件 |
| --- | --- | --- | --- | --- |
| 到期待发 due | `idx_agency_ops_event_due` | `idx_agency_ops_active_due` | status,next_at_ms | status,next_at_ms,id；status IN ('queued','retry') |
| 优先调度 priority | `idx_agency_ops_priority_due` | `idx_agency_ops_active_priority` | status,priority,next_at_ms,id | status,priority,next_at_ms,id；status IN ('queued','retry') |
| 租约回收 lease | `idx_agency_ops_event_lease` | `idx_agency_ops_active_lease` | lease_until | lease_until,id；status = 'leased' |

每次从干净且固定的发布提交 `go build -ldflags "-X main.revision=<完整提交号>" -o agency-queue-indexes ./cmd/agency-queue-indexes`。受保护环境提供 `SQL_DSN`（直连、独占会话）和 `OPS_GATEWAY_ID`。在本服务切流或替换前执行 `agency-queue-indexes -site <网关> -database <库名> -expect-live full -action check`。仅已验收活动布局时显式改为 `-expect-live active`。每次以当前目录核对名称、完整定义、有效性、所有者、OID 和文件号，逐项留存回执。必须退出 0、`stage=verified`、`ready=true` 且新旧两组的实际状态与发布单相符；备用组可以仅部分存在，不能据此认定能即时回退。缺正式项、混用两套正式定义、无效或未知索引均停止。常规发布不执行其他动作。

**单独维护窗口**：先核准本机整库备份及恢复、OPS 同版就绪回执、所有真实发送器及可接班版本（含 Hub 后台、网关和回退）与 `6f96df3a1` 查询等价、普通/通用计划和业务回执。旧发送器在只有部分索引时可能顺扫；禁止只看容器名。外部发布锁、维护观察与故障撤销先就位，排除并发 DDL。Linux 数据库宿主机以低优先级运行，校验直连主库、宿主整机视图、库和目录归属，设置 `AGENCY_INDEX_PGDATA` 为宿主机实际目录，`AGENCY_INDEX_MOUNTS` 显式列出 `/`、该目录、表空间、临时目录及其他受影响挂载（冒号分隔）；工具另查 pg_wal、控制文件集群号、启动秒和端口。外部按最大临时文件、WAL、回退补建预算检查可用空间，监测 API 错误、延迟、锁、IO 和 WAL；75% CPU 不增载，85% 或任一盘 90% 撤销维护。工具内置采样仅作附加防护。

预览 `prepare`、`prepare-rollback` 和 `retire` 有实际变更时，`scanEstimate` 按主表两遍冷读、128 MiB/s 估算整秒（退役时估算回退补建），预算秒数变化须重新预览。`noColdScanHeadroom=true` 会拒绝实际执行。默认预算仍为 120 秒。仅单项 `prepare` 或 `prepare-rollback` 可在新预览中绑定 `-observer-permit /run/<受保护的本次目录>/<单项文件>`，按两遍冷读秒数的 1.5 倍向上取整加 30 秒（最少 120 秒，超过 600 秒拒绝），同一预算也约束客户端取消。锁等待仍为 80ms。外部监控每次完成新一轮业务 API、锁、CPU、挂载、WAL 和磁盘延迟检查后才可在独占目录以 0600 原子替换文件，正文只含本次 planHash 和一个 LF，不能空转续期；缺失、错误、时间超前或满 3 秒未刷新即拒绝或取消。现场保护必须另行验收，未具备真实监控时禁止使用。取消后不得直接重试，必须重新检查目录和无效项。此选项不适用切换。单项 `retire` 若需按受监控的窗口估算回退补建，须同时绑定 `-observer-permit`、`-evidence` 及独立的 `-rollback-rehearsal <本项回退演练记录 SHA-256>`；缺项或两份证据相同即拒绝。退役语句仍限 120 秒，锁等待仍限 80ms。演练须覆盖当前表规模、对应全量索引及监控取消；工具只绑定证据摘要，执行人必须另核验内容与退役授权。该字段是给维护人员的预警，不是实际限速或耗时保证；未计排序、并发变动、锁等待、索引写入和 WAL。不能因有缓存或 `false` 就放行，仍须执行外部保护和独立核准。

中断后先只读 `check`。已识别且定义吻合的异常项在 `before.invalidIndexes` 中列出名称、OID、文件号、有效性、写入就绪和存活标志；`valid=false` 但 `readyForWrites=true` 且 `live=true` 时仍可能承担写入开销。查清原构建是否结束、目标身份和正式组完整性后另行评估。定义冲突或归属不明也会阻断，不保证能列出异常项。不得凭失败回执推断没有残留。

1. 保持上述目标参数，改 `-action prepare -lane due`（另两项为 priority、lease），带 `-evidence <审核材料SHA256>` 预览。摘要只绑定材料，不能代替外部核准。核对 `planned` 和 `skipped` 后，以完全相同参数加 `-apply-plan <本次planHash>`。每项单独预览、执行、重新只读核验。维护锁 72432027；正确已有项跳过，每次最多并发方式建一个缺项，不开启平行维护。超时或取消可能留下无效项，必须重查并单独评估，禁止自动删除或盲重试。
2. 三项齐备才可 `-action promote`（不带 lane，仍须预览和审核）。有界事务内借 `idx_agency_ops_queue_transition` 成组交换，保留 ORM 正式名，复核交换前后的实物对应。旧全量组仍在备用名下，仍会写入；观察期可 `-expect-live active -action rollback` 反向交换。交换后用目标布局重新 check，验证持续投递、重试、过期租约、金额与顺序、实际收件和复核。未知结果先查实物，不能凭进程退出推断是否提交。
3. 只有另行验收通过、证明全部依赖支持新布局并批准失去即时回退后，才按 `-expect-live active -action retire -lane <单项>` 逐个并发退役备用全量索引。若需要回退，先同布局 `-action prepare-rollback -lane <单项>` 补齐旧组，重新验证，再 rollback。每步使用新预览，核实目标盘实际可用空间；旧组退役前不得计入回收。

本机验收：`go test -count=1 ./service/agencyopspush ./cmd/agency-queue-indexes`，启用隔离外部库测试，SQLite 3.50.4、MySQL 8.4.8、PostgreSQL 16.16；在线工具仅对隔离 PostgreSQL 演练。覆盖重复初始化/升级、混合队列、错定义、锁冲突整组回滚、切换与退役后补回。持续写入命令行验收 66,980 条，含 6,980 条新增，无错漏。生产运行和物理收益须另留现场证据。

## 钱包与资金批次报告快照合并（2026-12-09，本地开发，未部署）

- 归属：同区域聚合 Agency 主库，SQLite/MySQL/PostgreSQL；OPS 库及日志库不适用。`model/agency_ops_state.go` 新增 `agency_hub_ops_state_checkpoints`，复合主键 `(kind,object_id)`；非唯一 B-tree `idx_agency_ops_state_due(due_at_ms,kind,object_id)`，无表达式/过滤条件，用于每页最多10个到期报告对象。
- `cmd/agency-stats-prepare --states` 只补齐统计/报告标记表及缺失索引；`MigrateAgency`、Hub readiness 和启用合并的 Sender 校验定义，正确则跳过、错误则阻断，不重建正确索引。候选需使用本版本工具并记录目标库真实 ready 回执。
- `OPS_DISTRIBUTOR_STATE_COALESCE` 默认关闭，仅合并钱包/资金批次更新的报告快照；创建、逐笔资金流水、消费、退款、账务 journal、分销关系、价格和佣金保持原即时捕获。30秒是首个合并期限，发送器按最近到期唤醒，负载降载和队列延迟仍可能延后，不能承诺30秒送达。该报告副本不参与权威钱包扣款/准入，充值资金批次展示允许短暂延后。
- 标记与原业务更新同事务，刷新原对象后以相同锁序读取标记，快照及删除标记原子提交。坏标记保留非敏感失败码/次数并延后重试，正常标记继续处理。关闭开关后新版仍能刷新待发送标记；回滚到不识别标记的旧版本前须明确排空，不能删除标记。
- `agency-stats-prepare -flush-states-for=<OPS_GATEWAY_ID>` 只连接指定站点的已有主库，要求事件捕获启用和索引定义正确。每次仅刷新一页到期标记（最多 10 条，总时限 1 秒），不迁移、不启动 HTTP 或其它后台任务。原发送者继续发送普通同步事件，桥接、绑定、邮件、财务 worker 不交接。开启写入前先验证排空路径和回退；回退先关闭捕获开关，保留排空任务直到标记归零且接收投影完成。本地三库混合写入回归确认，排空重新读取当前状态，旧写入即时快照不会被过期余额覆盖。实际 CLI 通过 PostgreSQL 错误站点拒绝、出队一次和空队列重复执行，以及 MySQL、SQLite 空队列验证。
- 隔离测试：真实 SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16，`go test ./service/agencyopspush -run TestDistributorEventsAcrossDatabases -count=1 -v` 通过（56.148秒），包含新建/旧库升级两次、坏标记及正常快照、并发刷新、丢失回执、重启、关闭开关后排空、资金流水保留及冲突索引阻断。三库实际执行准备CLI两次通过，PG错误定义拒绝、缺失补建通过；`pkg/agencyhub`、`service/opsfees`、`service/opspush` 回归、相关包vet和后端全量构建通过。构建复用既有本地前端嵌入资产，未改UI。线上未执行此结构、没有目标ready回执，开关未启用。

## 每日统计待发送标记（2026-12-08，产品独立开发分支，未部署）

- `cmd/agency-stats-prepare` 是本版本独立准备入口：只处理标记表及其缺失索引，校验已有定义，PostgreSQL 使用事务级维护锁和 500ms 锁超时；不迁移其他业务表、不启动后台服务。缺失才创建，连续运行校验并跳过。正式发布仍需保存目标目录核验回执。

- 归属：聚合同区域 Agency 数据库；SQLite、MySQL、PostgreSQL。日志库及 OPS 数据库不适用。`model/agency_ops_stats.go` 的 ORM 模型创建 `agency_hub_ops_stat_checkpoints`，主键 `stat_id`；非唯一索引 `idx_agency_ops_stat_due(due_at_ms,stat_id)`，无过滤条件，用于每批最多 10 条到期标记的有序读取。
- 通过显式 `MigrateAgency` 准备，已有同名错误定义立即失败，正确索引只校验并跳过，不 DROP/CREATE。`ValidateAgencyOpsStatIndex` 校验列顺序及唯一性；PostgreSQL 直接核对真实目录的 valid/ready、表达式和谓词。Hub readiness 与启用合并的发送器均接入检查；原健康服务不因准备失败下线。
- 本地验证：SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16，`go test ./service/agencyopspush -count=1 -v`，外部连接显式指向隔离测试库。覆盖新建、升级、重复准备、冲突阻断及并发正确性。仅本地数据库实际创建/删除夹具索引；线上未执行，无线上 ready 回执。发布时仍须记录目标库标识、源码/定义哈希、检查时间、新建/跳过和复核结果，不能使用本地结果替代。

本规则覆盖聚合产品 codex/seedance-cn-adapter、聚合项目 codex/project-integration-uac-20261029、OPS 产品 main 和 OPS 新项目 codex/project-uac-go-migration-20261114。四条分支的根 AGENTS.md 均要求执行本规则；通过 Git 交付，不依赖某个聊天的记忆。

## 新增索引必须一起交付

1. 在拥有该表的仓库提交结构定义/迁移或专用准备工具；记录稳定名称、数据库归属、引擎、表/字段/表达式/过滤条件、用途及引入版本。
2. 把该索引加入所属服务的必需索引校验清单，并在对应操作记录登记。迁移创建的索引按原迁移版本管理；独立在线索引必须由专用工具管理，不能只有服务器手工 SQL。
3. 在真实支持的数据库中验证初次创建、既有库升级、连续执行、查询结果/金额不变及错误定义处理。聚合保持既有多引擎验证要求；OPS Go 使用 PostgreSQL。
4. 公共索引能力按已有分支同步方向传递；保留各分支的认证、钱包和运行配置差异。不能为了同步索引而合并整条项目分支。

## 每次部署都检查，缺失才创建

1. 确认环境、服务、数据库/引擎、主库/日志库、表 owner 和维护权限，按已有规则处理备份与资源保障。
2. 新数据库先初始化正确的基础表结构。对本版本要求的索引逐一读取数据库实际目录；同名、同定义且有效就绪的直接跳过。历史执行记录不能证明数据库当前仍有索引。
3. 缺少时创建并复核。禁止每次发布重建已有索引，禁止因为切换容器或分支重复 DROP/CREATE 或 REINDEX。同库的多实例发布串行执行或取得维护锁。
4. 冲突、无效、权限不足、超时、执行失败、缺少回执或未就绪时，停止切流/实例替换。保留旧服务，不自动删除索引，也不绕过流程继续发布。
5. 每次保留回执：目标环境和非敏感数据库标识、源码版本、工具/定义哈希、检查时间、新建/跳过列表、有效/就绪/定义匹配状态。不得记录 DSN、密码、密钥。

## 聚合和 OPS 的职责

- 聚合只处理所属主库、日志库及同区域共享代理商库；使用现有 ORM/迁移与数据库引擎兼容机制。OPS 索引不属于聚合数据库。
- OPS Go 当前四项在线索引由 internal/db/feeindexes/ 的 SQL、注册清单和 cmd/fee-indexes 管理。部署前从本次 OPS 版本构建工具，通过 scripts/release/prepare_fee_indexes.py 生成 ready=true 的当次回执；详见 OPS 仓库 docs/operations/FEE_INDEX_RELEASE_GATE.md。
- 聚合与 OPS 一起发布时，先通过 OPS 门禁；仅发布聚合时核对对应 OPS 的依赖及就绪证据。不能将另一个环境执行成功当作本环境完成，不能在聚合数据库执行 OPS SQL。
- 对不受该变更影响的数据库，记录明确的“不适用”依据；不能把产品或联通假定为同库。共享 OPS 数据库遵守项目扩展准备规则，禁止项目全量迁移前移产品结构注册表。
- 在线索引准备独立于 HTTP 容器启动和普通迁移事务。正常镜像更新/服务重启不会删除数据库索引；换库、重建表或部分备份恢复后，以新的目录校验为准。

## 蓝绿发布后的旧容器退役（强制）

- 每次发布必须盘点实际路由池和所有旧版本容器。国内先核对 `/opt/new-api/deploy/releases/gateway-routing-mode.json`、私有 DNS hosts/weights、Caddy 实际配置及 worker owner，不能只看 Compose 的旧 Blue/Green 名称。
- 稳态只保留当前经验证的蓝、绿服务实例及明确需要的独立 worker。额外的历史候选/旧实例不应长期运行；如因未排空不能退役，记录容器、连接/任务数量、保留原因、负责人及后续核查时间。
- 必须先确认旧实例不再接收任何新流量，等待优雅退出窗口，并连续核对活动 HTTP/SSE/WebSocket、异步任务和结算/轮询所有权。固定等待或权重为0不等于排空，不能为回收而中断用户请求。
- 新双槽、静态资源、依赖和受影响业务验证完成且观察期通过后，才可逐个停止、移除已排空的多余旧容器。worker 交接须保持单一 owner，未完成或需旧登录 owner 的服务不得误删。
- 保留可回滚的不可变镜像、发布配置、日志证据和历史静态资源归档。停止多余容器不等于删除镜像/数据卷；禁止 `prune`、删除数据库卷或在发布时清理历史静态资源。
- 发布报告必须列出当前蓝绿/worker、已退役旧容器、仍保留及原因。没有明确部署授权时只检查/记录，不能因本规则自行下线服务。

## 自动校验与约束范围

### 2026-12-10 国内产品代理商佣金逐笔归属（本地演练）

- 国内聚合同区域共享代理商主库新增 `agency_hub_domestic_commission_claims`，主键为 `event_id`（PostgreSQL `agency_hub_domestic_commission_claims_pkey`、MySQL `PRIMARY`、SQLite 表主键）。一笔已提交的人民币 v2 原结算事件只能绑定一次归属；日志库、OPS 库不执行此结构。
- 定义见 `model/agency_domestic_commission_claim.go` 和 `model/agency_domestic_commission_schema.go`。`MigrateAgency` 补建缺失的表与三个保护触发器，Hub readiness 验证主键和触发器；冲突阻断，不能重建或降级来绕过旧 Hub 的账本写入保护。此准备只增结构；创建归属仍要求独立启用判断与逐笔证据。本地演练没有公开 API、自动认领或付款入口。
- 真实 SQLite 3.50.4、MySQL 8.4.8、PostgreSQL 16.16 上以 `go test -p 2 ./pkg/agencyhub -run TestDomesticCommissionClaimPreservesSinglePayerAcrossDialects -v -count=1` 验证旧结构升级、重复准备、归属回滚与旧式写入阻断。MySQL/PostgreSQL 另外核对原结算及后续退款的持久化版本；SQLite 的普通业务功能不变，缺少行锁时明确拒绝源端锁定核对。
- 验证仅在本机隔离测试库，未向正式分支提交、未推送、未部署、未开启接管；目标数据库无新增、跳过或索引就绪回执。将来发布需验证完整触发器定义、旧 writer 与候选共存，并单独核对资金、在途付款与余额快照读取方。

#### 2026-12-11 首笔结算前选定与旧程序共库（本地修复）

- 取代结算后的可写认领命令：`cmd/agency-commission-claim` 默认只读预检，显式 apply 只允许登记尚处于 reserved/submitted 的准确 charge、user、冻结单层 agency、租户/收款分销商绑定的复核哈希、版本和最多24小时有效窗。已结算事件只能诊断，不能事后改归属；关闭登记开关不撤销已提交计划。
- 新增 `agency_hub_domestic_commission_plans`，主键 `charge_id`；归属表新增唯一 B-tree `uidx_agency_dcc_charge(charge_id)`，无前缀、表达式、过滤条件。两表均归国内共享代理商主库，支持 SQLite/MySQL/PostgreSQL，OPS 库和日志库不执行。索引由模型和 `PrepareDomesticCommissionClaims` 定义、补建并读取实际目录校验；冲突定义阻断，重复准备只校验跳过。
- `agency_dcp_assign_source` 在原始 billing_outbox 插入的同一个结算事务中，核对已提交计划、原 journal/operation、CNY/v2/success/正佣金/单层及有效窗后写唯一归属。因此旧版 producer 也不能绕过已登记选择。原结算失败或回滚，归属、outbox、delivery 一起回滚；未选、过期、不合资格业务保留原路径。原始事件正文、哈希、资金分摊和普通扣款计算未变。
- 共8项触发器：claims 与 plans 各自禁止 UPDATE/DELETE（4项），原 outbox 结算归属（1项），旧佣金 ledger INSERT 防重复（1项），delivery INSERT 路由与 UPDATE 防降级（2项）。定义全文、所属表、执行时机及启用状态均在 readiness 校验。已选原结算及退款进入 commission_pending/retry/claimed；兼容消费者完成真实事实回执，旧消费者只继续原 pending/retry/claimed，不伪造成功、不删除原事件。
- 启用顺序：先在零流量候选核验实际运行角色的原表权限及 claims INSERT/SELECT、plans SELECT、触发器执行权限，再串行准备结构和索引，验收兼容消费者职责及原账接口，最后开放受保护操作端的逐笔登记。不能让普通HTTP启动反复建触发器/索引，也不能让无权限的角色先承接流量。`AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED` 默认不启用，且限 `OPS_GATEWAY_ID=gateway-production`。
- 回退先停止新增登记；已选业务必须保留至少一个已验收兼容消费者和原账查单/凭证补录入口，直至原单及后续退款处理完成。旧HTTP/普通worker可以继续运行；不能删除触发器、计划/归属、原账和旧快照来全退到不识别归属的金融worker。本地证明旧程序能继续普通佣金，不代表可以停掉兼容任务。
- 本地实测：SQLite3.50.4、MySQL8.4.8、PostgreSQL16.16 的新建/旧结构升级/连续准备、错误触发器和同名错误索引拒绝、原事务回滚、幂等登记与结算、部分退款和兼容重试通过。另从正式聚合基线 `8a2cb62e2673b00950c879f56f9813a565afeedb` 构建未改生产代码的旧结算/退款/worker，与候选共用隔离PG，验证旧事务先建立读取快照、登记锁超时后无残留、关闭登记后旧结算/退款仍保留归属、旧worker不领取选中事件且正常完成普通佣金及同用户后续业务。源码、命令和完整日志保留在本机受保护交接目录；尚无线上角色权限/索引/触发器就绪证明，未部署、未启用、未真实汇款。

#### 2026-12-12 版本化发布准备

- 从本次提交构建 `cmd/agency-hub`，使用受保护的国内主库配置运行 `agency-hub prepare-domestic-commission`。命令拒绝非 `gateway-production`，仅准备并校验上述两表、唯一索引与8项触发器；不运行全量代理商迁移、不登记计划、不启动消费任务。PostgreSQL 持有独立维护锁 `72432027`，事务锁等待500毫秒、语句8秒、命令上下文10秒；超时应先查实际目录，不能删除结构或暂停客户请求。
- 本地真实 PostgreSQL16.16 连续准备两次、旧业务表全行哈希保持、计划和归属为空及竞争DDL锁短超时已验证。发布时仍须独立读取目标库索引与完整触发器定义、运行角色权限，并保存实际创建与跳过项；本地记录不替代生产回执。
- 一期发布仅国内单级CNY单笔原结算，不包含普通多级佣金component key或多级退款排序变更。结算前登记、OPS新受理保持默认关闭；旧佣金快照、原始金融事实及已有同步继续。能力部署不代表历史财务差额已经核销、全量接管或磁盘回收。

### 2026-12-08 历史充值来源关联（国内已发布，历史关联逐笔执行）

- 国内同区域共享主库新增 `agency_hub_recharge_provenance`，只关联已核验充值和旧期初资金批次，不改余额、原资金桶、扣费流水、佣金或付款事件；日志库和 OPS 库不适用。
- 主键 `lot_id` 保证一个批次只关联一次；唯一索引 `uidx_agency_recharge_provenance_topup(top_up_id)` 防止同一充值重复计入；普通索引 `idx_agency_recharge_provenance_user(user_id)` 服务用户账单查询。定义位于 `model/agency_recharge_provenance.go`，采用 ORM 支持 SQLite/MySQL/PostgreSQL。
- `MigrateAgency` 及 `cmd/recharge-provenance -prepare` 校验实际索引名称、唯一性和字段，正确则保留、缺失才补建，冲突定义立即停止。部署时须记录目标库、源码与工具哈希、新建/跳过项，并在 PostgreSQL 额外核对实际索引 `indisvalid/indisready`。不得在常规 HTTP 启动中全量迁移代理商库。
- 修复先 dry-run，再用完全相同的 evidence hash 显式执行；持有正常用户/资金行锁，拒绝混合来源、重复来源、凭据缺失和并发变更。只追加关联与审计；当前资金桶驱动后续消费、退款及开票，不冻结修复时金额，不重放历史佣金。修复前保存目标行证据，既有财务行不可覆盖。
- 本地测试入口 `go test ./model -run TestOpeningRechargeProvenanceAcrossDialects -count=1 -v`，外部测试库使用既有 `AGENCY_HUB_RUN_EXTERNAL_DB_TESTS`、`AGENCY_HUB_TEST_MYSQL_DSN`、`AGENCY_HUB_TEST_POSTGRES_DSN`。覆盖真实 SQLite 3.50.4/MySQL 8.0.43/PostgreSQL 16.16、旧结构升级、重复迁移、部分/全部消费、幂等修复、退款与冲突拒绝。另通过 `go test ./model ./service/modelhealth ./pkg/agencyhub ./cmd/recharge-provenance`、变更包 vet、前端构建和 `go build ./...`。
- 用户随后授权蓝绿发布并逐笔修复。2026-12-08 国内发布源码 `f682183642bc18d3d2c7d8c2ab462f13ee08ffee`，来自 fetch 后核定的远端 `origin/codex/seedance-cn-adapter` 固定归档，不读取其他工作区未提交代码；隔离构建后上传，生产未构建。主程序 SHA-256 `5bcecff82dacedd5c0db51dcfded12a6fb27aa26e83e50f66d7c1add8d8c633a`，修复工具 SHA-256 `7dcc0aa6c2973705f8496b67e12b985767b2c96ea187a778659cc7a9aa868261`。代理商前端源与基线相同，保留基线已验证嵌入资源，未修改代理商服务。
- 目标库 `cn/newapi`（国内共享主库 PostgreSQL）：独立准备新增关联表及主键、两个索引，连续准备两次通过；后续蓝绿门禁跳过正确结构，无 DROP/REINDEX。实际目录确认三项索引定义、唯一性及 `indisvalid/indisready=true`；原 Gateway/发票索引及依赖 OPS 索引核验后跳过，未修改 OPS、日志库或其他环境。按用户明确要求未做数据库全量备份，仅保存本次目标行的受保护核验快照与审计证据。
- 发布根目录 `/opt/new-api/releases/cn-f68218364-20261208` 保存结构、索引、产物、静态资源、canary 和完成回执。使用私有 DNS 进行5%/20%/50%/100%渐进切流，再形成新双槽50/50；同一次前端构建的255项静态资源逐项核对哈希与MIME，保留历史静态归档，Caddy未替换或重启。
- 全量只读核查发现三笔待关联。用户279的充值116/批次42（实付7.30元）、用户175的充值61/批次6（实付146元）分别完成dry-run、精确hash显式执行及幂等重放。每笔仅新增一条来源关联和一条审计；修复前后余额、累计扣款、资金账户/批次/分摊、充值、原账本及计费journal完全一致，无补充值、补扣或佣金重算。`repair-ready-279.json`、`repair-ready-175.json`留存回执，受保护行快照不入Git。
- 用户206的充值91/批次38仍待核对：原充值500000额度，混合期初955582额度，不能将整个批次关联该充值，本次未修改。后续须补齐来源证据并单独设计分拆关联，不能按比例猜测或放宽一对一校验。历史修复不是启动时自动执行。
- `business-ready.json`记录公网及双槽充值详情、CSV/Excel综合汇总核验通过：279消费/剩余按现有分币截断口径显示0.11/7.18元；175该笔146元全部消费。未借用客户凭据、创建客户发票；两笔无既有申请行，开票金额通过同源读取逻辑核对，未作真实开票测试。model-mock前缀已从监测展示、调度和手动准入排除，渠道24/25及模型调用路由未改。
- 新双槽 `cn-gateway-f68218364-blue/green` 健康且零重启；监测worker优雅交接到 `cn-model-health-f68218364`，保留专用用户273/令牌291。旧 `cn-gateway-8b8360cd8-blue/green` 确认无活动入站连接和后台任务后优雅停止，旧监测worker正常退出；保留回滚镜像、数据卷、已验证应急fallback及无关服务。2026-12-08 10:56（北京时间）完成观察：349次连续公网探测全部200，最大75.4ms；所查窗口Gateway/Caddy无新增502/503，Gateway/worker无崩溃。这不承诺所有外部模型上游永不失败。

- scripts/release/check_index_policy.py 验证本规则和根 AGENTS.md 均受版本管理，并检查四分支共用规则完整；OPS 还核对独立索引 SQL、工具注册和索引说明是否一一对应。
- .github/workflows/index-policy.yml 对提交/拉取请求运行上述源码检查。远程分支保护是否要求该检查，由仓库实际配置决定；没有设置的不能声称已强制保护。
- OPS 发布包装器会在数据库准备失败时阻断后续部署命令。它只有在发布者使用规定入口时才生效；有权限手工绕过脚本的人或智能体，不能仅靠 Markdown 从技术上绝对禁止。
- 后续智能体必须先读根 AGENTS.md、使用规定发布入口、报告真实状态。源码检查通过不替代数据库就绪、蓝绿切流和业务接口验收；不得为文档更新重启业务服务。

## 钱包预占开发记录（2026-11-25，尚未发布）

- 通用能力先在产品基础开发：OPS 持久化原子占款，聚合仅维护独立 API Key 额度及恢复凭据，不重复扣用户钱包。默认关闭；启用须同时设置 `OPS_WALLET_RESERVATIONS=true`、`OPS_WALLET_AUTHORITY=ops` 并安装已验证的钱包归属适配器。产品默认没有该适配器，不能仅靠设置开关切换钱包。
- 聚合主库新增 `ops_wallet_hold_intents`，复合主键 `(gateway,request)`；`idx_ops_hold_release(gateway,cancel_pending,reconciled,updated)` 用于按凭证分批恢复。定义在 `model/ops_hold_token.go`，使用 ORM 支持 SQLite/MySQL/PostgreSQL。日志库不存预占凭据。准备使用相同模型 AutoMigrate；实际目录必须确认索引存在、字段顺序正确后才可启用候选实例。
- 本地真实 SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16 覆盖新表、原 token 表升级、连续迁移两次、同 Key 并发、重放、释放失败重启、过期未派发释放、已派发保留、异步终态及人工证据恢复。测试入口：`go test ./service/opsreserve -run TestDurableReservationRecoveryAcrossDatabases -count=1`；两个外部数据库用 `OPS_HOLD_TEST_MYSQL_DSN`、`OPS_HOLD_TEST_POSTGRES_DSN` 指向独立可销毁测试库。
- `cmd/ops-hold-operator` 仅读取显式 SQL_DSN 的既有主库，不迁移。默认列出最多100条未核对记录；变更必须显式提供 request、decision、evidence、reviewer。`confirmed_no_charge` 仍须远端确认 released 才退 Key；`posted_charge` 须远端已 settled，并传经复核的 Key quota。证据引用及复核人保留在原记录，不能用超时或年龄代替上游终态凭据。成功任务崩溃后持久化 quota 可能仍为估计值，禁止自动把该值当最终费用。
- 当前预占按估计值及 OPS 报价保底，不能声称覆盖所有上游实际费用上限。实际费用超过可用资金时保留待结算责任，不能生成负钱包或把未过账显示为已扣款。异步项目映射、端到端、容量、滚动启用及联通发布仍需独立验证。
- 本记录仅源码和本地测试交付；联通供应商配置另有已执行操作，不能把配置完成等同钱包部署。尚无联通预占索引门禁回执、应用发布或性能结论。

- 续测：新增四列恢复索引定义验证，同名错误字段顺序立即拒绝；真实三库均验证缺失补建、重复准备和冲突定义。任务408/409/5xx或丢失响应停止再次付费派发，保留占款；400明确拒绝释放。Midjourney占款关联、不可变用量/退款outbox及旧轮询结果不覆盖退款额度。Responses WebSocket非终态断开保留占款，不把不完整用量当最终结算。
- 2026-11-25本地继续验证：service/relay/controller完整套件通过（controller须从包目录执行以加载既有测试夹具），产品前端Bun构建与go build ./...通过。容量、所有模态和滚动启用尚未完成，当前提交为开发检查点，禁止据此直接启用生产。


## 2026-11-25 原子钱包预占：本机验收与发布准备（未部署）

- 最新用户范围：产品基础先实现并本地提交，产品两分支暂不推送、不部署；只推送项目两分支并发布联通测试119.39.149.67。国内、海外、联通正式服务器不操作。供应商2条/模型绑定4条已独立配置；不等于钱包上线。
- OPS持久预占及实际扣款同事务；调额不能花掉在途占款；关闭准入开关仍保护、查询、释放和结算原占款。费用超出估计且余额不足时保留待结算责任、阻止后续准入，回执不得假称已扣款，充值后幂等补扣。预占不是所有模态的费用上限承诺；不限制输出、工具、动态价格等仍可能产生超估计消费。
- Gateway独立Key额度及不可变用量日志在主库同事务，独立显示日志库故障不丢结算凭据。受限异步队列与批量上报共用Redis发送预算；保留扫描补漏和重放去重。任务未知响应不自动重发付费调用；已派发占款不按年龄释放。WS不完整用量、派发后进程崩溃但没有最终凭据等仍需人工核对，不能把留置占款冒充全部自动恢复。
- Gateway真实SQLite3.50.4/MySQL8.4.6/PostgreSQL16.16验证预占意图、并发Key预算、迁移重复准备、错误索引定义拒绝、恢复、任务及显式owner交接。最新project-reserve40全三库通过；project-service35全套、project-push31全套/三库、project-push37真实Redis预算、project-e2e31真实签名journal到OPS项目套件通过。OPS project-station37全套、project-billing2、真实PG索引维护及构建/vet通过。首次验证中发现的夹具隔离、CRLF及脚本问题已修复，原失败日志保留。
- OPS本地两个服务实例、32并发共256次占款，精确核对占款3840微元，约59.5次/秒、p95约618ms；不代表模型总延迟、任意并发1秒或CPU上限保证。现有全局数据库写锁仍限制容量。并发限流验证独立reservation预算，不挤占GET读取配额。
- Gateway新增ops_wallet_hold_intents及idx_ops_hold_release(gateway,cancel_pending,reconciled,updated)，主库专属。ops-hold-operator -prepare实际本地CLI连续执行两次通过；-handoff-from/-handoff-to保留游标和原待发送批次，拒绝活动任务和错误owner。OPS发布必须用本版本fee-indexes及prepare_fee_indexes.py准备第7项ops_wallet_reservations_open_user并独立验证；现网尚未执行，不得声称已完成。
- 上线必须先升级全部OPS资金writer和唯一后台worker，保留旧登录owner；Gateway扫描owner和async/MJ结算owner经排空显式交接后才能开启预占。回退只用兼容占款版本，不能让旧writer忽略占款；不停止现有调用、不强制注销会话、不设维护拦截。
- 临时UAC发布适配仅项目分支：显式SID摘要到旧owner映射，仅本地family缺失且为切换前会话时请求owner正常鉴权；本地撤销/过期不回退，不复制UAC凭证。真实旧版b8be256a7与候选middleware/controller两进程验证会话、刷新轮换和撤销通过，原owner登出路由须保留。依据OWASP Authentication/Session Management Cheat Sheets与ASVS5.0.0校验服务端会话、撤销、时限、拒绝和无敏感日志；不是全面合规认证。
- 当前仅源码本机验收；未启用联通预占、未部署wallet镜像、未推送项目。本记录需在实际发布后追加目标库索引、版本、切流和接口/分销同步实测结果，不能把本地结果写成线上通过。

- 2026-11-26候选验收补充：财务journal在createLog之前生成，必须在不可变事实持久化前附加OPS_PROJECT_SCOPE；关闭显示日志也必须保留。新增回归覆盖原public model及scope，产品基础先改、项目合入。本地Linux测试通过。联通候选发现缺运行角色DML及scope遗漏，仍未对公众启用Gateway候选，修复后复验。


- 2026-11-26状态补充：通用预占、scope journal及本地费用回执唤醒已在产品任务分支本地提交并验证，按用户最后指示产品不推送、不部署。项目对应实现已在联通测试发布；产品不能因单一预占开关自动接管钱包，仍须受已安装authority adapter/既有模式约束。实际发布版本、目标索引/权限和线上验收见项目2026-11-26发布节；不能用项目发布代替产品上线证明。

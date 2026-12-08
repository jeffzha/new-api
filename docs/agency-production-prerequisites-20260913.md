# 代理商正式发布前置修复与演练记录

## 四步计划衔接状态（2026-12-08，继续本地，不推送部署）

同日早先只读诊断后，新增代理商故障已在单独授权下修复：国内管理下发 worker 绑定当前 Hub，保留原业务版本并增加只读绑定监测；三个新增代理商及原任务已核对。下面记录的旧目标是当时快照，不再代表管理下发 worker 的修复后状态。历史 review worker 仍未切换，timer 未恢复；生产历史复核、存储能力发布、全量资格核验及正文归档均未执行。普通事实投影保持原职责，不能将管理恢复等同历史已追平。

本批继续核对本地 OPS 发布模板：最终 EnvironmentFile 必须显式包含 installed-only 开关，未来升级应同步更新已装旧 guard/watch 的版本清单，不能叠加矛盾的 ExecStartPre。新增镜像核对及实际运行进程只读检查，避免旧文件覆盖和“文件更新但进程未切换”。候选运行环境必须执行真实桥接请求，systemd 合并配置/实际启动仍需未来候选验收，本机无 systemd。详见 OPS 同名操作记录“ 四步计划进度与发布衔接”章节。

当前只完成本地开发/验证；本批不提交、不推送、不部署，不补跑生产任务，不执行归档，不变更佣金、提现或同事 OPS 全局写锁。

## 国内 worker 修复与限速复核准备（2026-12-08，仅本地）

本批在独立产品工作树完成 OPS 端 `binding-check`、只读发布绑定检查器、固定容器 ID/二进制 SHA 的部署模板与有界复核参数。聚合业务代码未改；本文件仅记录配套关系。未推送、部署、修正生产目标、启用 timer、补生产复核或执行归档；项目分支未改。操作细节在 OPS 现有 `docs/operations/AGENCY_SYNC_REPAIR_20261121.md` 的同日“固定 worker 绑定与限速补复核”章节。

后续配置必须指向已只读核对的同区域 Hub 完整容器 ID 和已安装版本桥接，人工审阅 manifest 的 tenant/gateway、源/目标数据库身份及版本 SHA。检查器验证 OPS 来源连接、容器状态和源 gateway，再通过一页只读预览确认协议；不会自动选择站点、安装桥接、启动旧 Hub 或证明所有后台职责唯一。`OPS_AGENCY_BRIDGE_INSTALLED_ONLY=true` 确保缺失桥接直接失败，不自动复制宿主机备用旧文件。

本地有界复核建议一次最多 10 页、每页最多 100 条、间隔 5 秒、上下文 2 分钟；CPU 忙则退让、批次结束保留未完成进度。重复 ACK 不重复收件；内容冲突不再凭旧 applied 回执自动 resolved；原 dead/conflict 不重置，不触发价格 reconcile，也不增加扣款、佣金或提现流水。本地真实 PostgreSQL/真实聚合桥接通过，Docker 边界由隔离适配器模拟，本机无真实 systemd 启动验收，发布候选仍需校验合并配置。

先完成国内 worker 职责/租约/版本核对，再按批恢复复核；之后所有读取者兼容、索引门禁通过才发布统计标记能力和降频。归档资格仍逐页核验，需原文持久落盘读回和额外授权后应用。不能把本地工具完成写成线上历史已追平或数据库已减容。

## 国内产品同步容量只读核查（2026-12-08，未发布/未整理）

北京时间 11:24—11:37 在国内产品 47.97.97.89 核查；仅经 SSH 在主机执行带 READ ONLY、2.5 秒 statement_timeout 和 250 毫秒 lock_timeout 的短查询。未安装预览二进制、申请 worker 租约/OPS 全局写锁、修改配置或生产数据；没有全表 COUNT/GROUP BY、正文导出、重启、切流或清理。两库实测 PostgreSQL 16.14。

`newapi.agency_hub_ops_events` 整表含索引 24,832,573,440 字节（23.13 GiB），`pg_stat_user_tables` 估计约 1,418.6 万存活行，不是精确行数。OPS 接收事件与客户历史两表分别 20.81/9.87 GiB，三表合计 53.80 GiB；OPS 两表还包含同一服务器接收的海外租户，不能把整表容量全部算给国内单租户。此数值含页空闲/死元组及索引，不是可删除正文或磁盘可释放量。

发送表从五个主键位置各取 100 条，500 条全部找到同作用域 OPS applied 回执；其中 400 条缺复核记录、300 条发送端 reviewed_at_ms=0。最早的 100 条中另有 38 条发送端 dead/delivery_needs_review，不能只因接收端 applied 就改成功。额外三个旧主键区间共 300 条（10 月 29 日、11 月 3/6 日附近）均 delivered、接收 applied 且复核 resolved；仍未做逐正文哈希/当前投影/归档读回核验，不能宣称已经可归档，也不能把非随机样本比例外推整表。

主要发布前阻塞：国内 `ops-agency-review.timer` 为 disabled/inactive；`agency_nightly_reviews` 最新营业日 11 月 14 日停在 running，最早未复核事件为北京时间 11 月 14 日 00:30:34。普通发送与 OPS 投影仍持续，最新事件在本轮检查期间产生。旧国内下发/复核配置仍指向 `new-api-seedance-agency-hub-1`，该容器已在 12 月 7 日 16:59 退出，新 `cn-agency-8b8360cd8-worker` 运行。不能只启用旧定时器，须先核对并更新版本匹配的国内桥接目标，验证新旧 worker 职责和租约，再分批补复核；本轮未改变上述状态，也未归因于具体人员或会话。

`agency_hub_ops_stat_checkpoints` 在线不存在，已开发 dailyStats 合并尚未上线。OPS 旧统计中 dailyStats 约占接收事件行数 6.2%，funding/journals/wallets/allocations/fundingLots 更占主要比例；统计有时效且是行数而非字节比例。因此降频可控制派生快照增长，不能承诺解决全部容量；逐笔资金来源仍保留，后续逐项验证读取改接/复用后再精简。国内待下发队列有两条历史 dead（凭据基线、客户身份需复核），本轮未改状态。单次 OPS 锁快照未见等待者，不等于历史/持续无竞争。

后续顺序：先准备同版本桥接与限速复核恢复，再按索引门禁发布兼容读取/预览与统计标记能力，全部 writer 升级后才启用降频；之后运行逐页投影核验预览，另行批准才应用正文归档。保持客户 API、财务规则与现有单向/双向同步可用。脱敏证据位于本机 `D:/DevCache/product-sync-capacity-20261208-readonly/`；`summary.json` 记录容量、样本和限制，本节不是部署/清理回执。

## 同步存储只读预览（2026-12-08，本地开发，未上线）

本地桥接新增 `events-storage-preview`，输入 `retentionBeforeMs`（至少 30 天前）及 `retentionAfterId`（初始 0）。在只读事务内按事件主键读取最多 100 条元数据，并多读一条判断 `page.more`；`page.next` 为本页最后 ID，空页保持输入游标。各状态均保留在统计中，不先过滤失败/排队记录。字节数由数据库按 UTF-8 正文计数，不把字符数当字节数。

发送未完成、保留期未满、缺复核、已归档、正文不节省空间、内容哈希不一致、核验字节预算不足分别返回原因。只有本地条件通过的正文才随私有桥接返回，累计不超过 500 KiB；它们仍是 `needs_ops_verification`，必须由 OPS 再核对作用域内接收回执、已解决复核及当前投影后，才能计入最终可归档估算。桥接原文/哈希不能复制进报告、日志或工单。

聚合桥接本身不创建归档、变更队列状态、发送回执、处理钱包或运行迁移；OPS `storage-preview` 命令输出脱敏的两端页级统计，使用方法见 OPS 既有 `docs/operations/AGENCY_SYNC_REPAIR_20261121.md` 同日章节。不存在公网新接口或自动全表扫描。必须显式指定同区域桥接目标；预览发现桥接未安装时直接失败，不自动安装。

`reducibleBodyBytes` 仅表示经过本页核验后，原正文减固定引用正文的差额；不含归档包占用、索引、数据库页、TOAST 或磁盘释放量。分页时分别保存 OPS/聚合游标，CPU/数据库压力高则停止下一页；每轮重新从头检查，不能把游标当业务 ACK 或一致性快照。项目端、线上整理、发布及佣金/提现接管均未执行。

本地使用 SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16 实例运行 `go test ./service/agencyopspush -count=1 -v`，验证 UTF-8 字节、各阻塞类、100/1/空页游标及预览前后行内容/归档目录不变。`pkg/agencyhub` 回归、受影响包 vet、全后端 build 及索引规则源码检查通过。OPS 本地真实桥接和两端数据库强制只读 CLI 通过；证据目录 `D:/DevCache/product-sync-preview-20261208-verification/`。此轮未新增结构/索引，不产生线上索引执行回执；没有生产连接、推送或部署。

## 每日累计统计合并发送（2026-12-08，本地开发，未上线）

`OPS_DISTRIBUTOR_STATS_COALESCE=true` 才启用，默认保持原来逐次快照。仅合并 `dailyStats` 的累计统计事件；逐笔 usage、退款、资金分摊、佣金和提现事实不变。每个统计行在业务事务内登记一个持久待发送标记，第一次更新后 30 秒到期，后续更新不推迟原期限。发送时从数据库读取最新完整累计值，写入原不可变事件队列后才删除标记；标记、统计及 outbox 的事务回滚/重启恢复均受保护。已发送或待重试事件不会被改写。

发送租约 owner 每次最多整理 10 行，HTTP 仍在事务外。兼容发送器在关闭合并开关后继续排空已有标记。单条统计整理失败保留标记并记录脱敏错误，不阻塞原逐笔事件的发送；需人工检查持续失败原因，不自动丢弃。30 秒是合并窗口，并非交付时限：恢复轮询、队列积压和既有 CPU 保护会进一步延迟汇总；关系、价格、逐笔费用的原同步逻辑不改。

部署准备须确认同区域 Agency 数据库，并通过原 `agency-hub migrate` 显式准备新表及下列索引，普通 HTTP 启动不建表。先升级该区域全部统计 writer/发送器和桥接，确认 Hub readiness、索引定义、原逐笔发送正常，最后按区域启用开关；不得让未升级程序无法识别待发送标记。此流程未在生产执行。

回退旧程序前先关闭合并但保留 `OPS_DISTRIBUTOR_EVENTS_ENABLED=true` 和兼容发送器。本机桥接 stdin 分页执行 `action=events-stats-flush, statsForce=true`，每页最多 10 条，直到 `emitted=0`；复核标记数量为零、原 outbox 正常送达及 OPS 累计值一致，再回退。默认 `statsForce=false` 只处理到期标记。桥接输入为 JSON、无公网入口，不新增账号，不修改钱包。

本地三库专项覆盖新库/代表性旧库升级、连续准备、错误索引拒绝、业务与 outbox 回滚、重启恢复、多连接并发、丢失 ACK 重试及关闭后排空。OPS 真实 PostgreSQL 使用本版本 Gateway 桥接验证累计字段、信封版本递增、记录内部 revision 跳号、新版先到旧版后到、幂等和财务流水不变。生产数据量、汇总延迟和节省比例尚未测定，不把这项结果等同整个同步精简计划完成。

发送器先在独立短事务取得持久租约，释放租约行锁后逐条提交统计；每次自动整理另有 1 秒上下文上限，失败标记保留，正常逐笔队列继续处理。避免一个整理页同时持有多个统计桶锁；不持锁等待 HTTP。MySQL 同 owner 同毫秒续租的零 changed-rows 另核对实际 ownership，防止误判丢租。最终三库均重测通过，包含非 owner 不整理/不发送。

最终基线已刷新至产品远程 `f682183642bc18d3d2c7d8c2ab462f13ee08ffee`，并保留其充值来源迁移与索引校验；OPS 基线为 `49ec202baaacbdd8b6ad66a6756a61c1e0f7b769`。合并后重跑真实 SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16 的 `service/agencyopspush`、聚合 `pkg/agencyhub` 和 OPS `internal/agencysource ./internal/agency ./internal/agencymig`（含真实桥接）均通过；两后端 `go build ./...`、受影响包 `go vet` 与索引规则源码检查通过。测试使用隔离夹具、没有生产连接。证据保存于本机 `D:/DevCache/product-sync-stats-20261208-verification/`；本节仅源码/本地验证，不是发布回执。

## 产品同步正文归档（2026-12-07，尚未上线）

此节覆盖新增的本地桥接动作 `events-retention-read`、`events-retention-compact`、`events-retention-restore`，不改变下方历史发布记录。产品聚合和产品 OPS 使用同批兼容读取版本；未在联通/项目分支交付，也未整理线上数据。

- 聚合的 `OPS_DISTRIBUTOR_ARCHIVE_DIR` 必须是该区域独立持久卷中的绝对路径，目录 0700、归档文件 0600，不能使用容器临时层。桥接和所有复核程序均需共享可读挂载。数据库备份/恢复必须一并包含归档。
- 先发布具备归档读取能力的 OPS HTTP/投影/复核 worker 和聚合桥接，完成零流量候选验证及原 API 可用性核查，所有读取者兼容后再执行整理。现有健康服务继续接流量；本工具不执行迁移、不新增索引、不暂停同步或用户调用。部署仍须执行目标环境索引门禁。
- 默认只预览，由产品 OPS 显式指定 tenant/gateway 和至少 30 天前的截止时间；按主键每次扫描最多 100 条。已送达、逐事件复核且 OPS 当前投影一致的正文才可压缩归档。包/条目哈希、持久落盘和读回通过后用原值 CAS 替换正文；ID、哈希、版本和财务表不变。不能归档的原记录继续保留。
- `events-retention-read` 输入 `retentionBeforeMs`、`retentionAfterId`，输出 `items/next`；OPS 验证持久接收和投影后，以原 `reviews:[{id,hash}]` 和同截止时间调用 `events-retention-compact`。不向公网新增管理接口，不允许仅凭历史 HTTP 200 自动整理。
- 回退不支持引用的旧桥接前，先保持新服务正常运行，逐页调用 `events-retention-restore`，传 `retentionAfterId`，默认只预览；明确 `retentionApply:true` 才还原正文。核实 `restored/next/applied`、完整哈希和原复核接口，所有引用还原后才回退旧程序。不删除归档或改变交付状态。
- 不安装默认定时器。应用整理必须限速分批，记录环境/版本/截止时间/游标/计数/失败原因，不记录正文或密钥。禁止为回收文件空间执行长时间锁表、VACUUM FULL 或生产大表重建。

对应 OPS 的完整命令、独立游标和回退说明见产品 OPS 既有 `docs/operations/AGENCY_SYNC_REPAIR_20261121.md` 的 2026-12-07 节。本批只治理事件正文及经过逐字段核实的普通用量复用，未将佣金、提现或整套来源账务替换为 OPS 计算。

本地验证基于远程产品提交 `8b8360cd801bd6691844a8b52c44bbc5b2468f38` 的独立工作树。设置 `AGENCY_HUB_RUN_EXTERNAL_DB_TESTS=1` 及本地隔离 MySQL/PostgreSQL DSN 后运行 `go test ./service/agencyopspush -count=1 -v`，真实 SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16 均通过，包含初始化/重复迁移、归档、哈希拒绝、幂等、复核读取、还原和损坏拒绝。`go test ./pkg/agencyhub ./cmd/agency-price-bridge ./pkg/syncarchive -count=1`、受影响包 `go vet` 通过；OPS 本地 PostgreSQL 测试实际调用本版本桥接完成双方预览、归档、复核和还原。没有连接生产或创建线上测试账号。

构建使用 Go 1.26.6、Bun 1.4.2：`bun install --frozen-lockfile`、`bun run build`、`GOFLAGS=-buildvcs=false go build ./...` 均通过，未修改前端源码、依赖声明或锁文件。WSL 构建前临时将本工作树的 `node_modules` 移至同一隔离工作区外层，避免 Go 包发现遍历依赖，构建后放回；`web/dist` 来自本工作树实际前端构建。

日期：2026-09-13，维护后复核于 2026-09-14 完成（Asia/Shanghai）。目标：修复会话限流串扰、补齐生产 SSO 密钥配置、验证原 PostgreSQL 的增量升级。

## 邀请注册开通（2026-09-14 最新状态）

用户将本轮范围明确收敛为：先开放邀请注册，佣金处理与提现继续关闭并排查。北京时间 **2026-09-14 00:33** 已完成：

- Blue、Green 和 Agency Hub 的 `AGENCY_ONBOARDING_ENABLED` 均为 `true`，三个应用容器已逐个重建并通过健康检查；镜像保持 `f94e09465002` 对应版本。
- Hub 的 `AGENCY_HUB_COMMISSION_PROCESSING_ENABLED=false`、`AGENCY_HUB_WITHDRAWALS_ENABLED=false` 保持不变；两套主站 `AGENCY_COMPONENT_BILLING_ENABLED=false` 保持不变。
- 合并 Compose 前后做完整结构比较，唯一配置变化为三个服务的 onboarding 值。更新前确认没有待执行的旧用户 provisioning job。
- 公网 `/agency/readyz` 返回 `onboarding=true`、`commission_worker=false`、`withdrawals=false`；指定邀请预览接口返回 `success=true`、`can_register=true`。
- 邀请注册控制器专项回归通过：`go test ./controller -run '^(TestAgencyInviteRegistration|TestAgencyOnboardingPause)' -count=1`，测试文件及缓存均在 E 盘。没有为验证在生产创建测试账号，也没有进行真实充值或付款。
- PostgreSQL 容器 ID、数据卷和 Caddy 文件指纹保持不变；没有重建数据库、重跑 Agency 迁移、清理数据或改变流量权重。

开通前新增完整数据库备份和原配置备份：

```text
/opt/new-api/deploy/backups/agency-onboarding-20260914-nb8vnkjs
newapi.dump: 10,205,833 bytes
SHA256: b4e18eefd34e5e4fceb46322b011efbc5b5430410770d3f6b73bb31dd4f699b3
```

备份目录私有，包含配置中的认证信息，不应公开。`pg_restore --list` 已验证；结果保存在该目录的 `onboarding-verification.json`。

开通检查时，定时当前状态对账已产生 **8 条未解决记录**（1 条 funding_account、3 条 billing_operation、4 条 billing_outbox），另有 4 条 pending delivery。邀请注册开通不代表这些异常已修复，也不代表佣金或提现可放行；未修改账面余额、重写历史事件或关闭异常。后文“三开关关闭”描述的是此前维护完成时状态，应以本节最新值为准。

## 正式执行结果（2026-09-13 维护完成时）

用户已明确授权短时维护。三项修复已于北京时间 **2026-09-13 23:49** 正式生效；后文保留的准备、演练记录不代表当前仍待部署。

| 项目 | 正式执行结果 | 验收边界 |
| --- | --- | --- |
| 登录限流 | 新版本已运行；刷新、退出、代理身份验证与登录密码尝试分开计数 | 内存及 Miniredis 的真实路由回归通过；生产同源无凭证刷新返回预期 401、退出返回 200、非可信 Origin 返回 403；未向生产连续提交错误密码或清空原限流记录 |
| SSO | Blue、Green 已重建，既有签名密钥及公钥只读挂载实际生效；容器 UID 10001 可读，密钥未重新生成 | SSO 起始 Cookie、主站桥接页和 Origin 限制通过；无效票据被 Hub 以 `invalid_ticket` 拒绝，不再是密钥未配置错误；真实 Root 浏览器签票及登录仍需用户确认 |
| 数据库 | 停止旧写入器后完成新备份、核心前置列增量升级、`agency-hub migrate` 和主站正常迁移 | PostgreSQL 原容器与原数据卷保留；Hub readiness 为 true，缺表、缺列、缺索引列表均为空；没有新建空库、清库或覆盖余额 |

### 发布版本及流量

Blue、Green、Agency Hub 三个运行容器使用相同镜像及 image ID，健康状态均为 `healthy`，维护后复核时重启计数均为 0：

```text
image: new-api-seedance:v1.0.0-rc.22.gateway.20260913T152836Z.gf94e09465002
image ID: sha256:1649b94e16c12aa94052be456acdc96aea17becfa773a9c001704e5bedaf880f
source commit: f94e09465002
```

限流修复提交为 `ce49e4eda4879a0f9383a9d142fcfe1d4decfb6c`。构建时发现 Agency 前端 lockfile v2 与原 Bun 1.3.11 不兼容，首次构建在替换生产容器之前失败。后续提交 `f94e09465002` 将三个 Dockerfile 的 **Agency 前端构建阶段** 固定为官方 Bun 1.4.2，保留 `--frozen-lockfile` 和主站前端原有 Bun 版本，没有修改锁文件；新镜像随后完整构建成功。

Bun 1.4.2 固定摘要：`sha256:9114c058aeae42162ee16dd5084b95fe9473970bb6bcb5b232ab1630f0546895`。

公网仍为 **Blue 100% / Green 0%**，但两个槽位均已更新，无需再执行切流命令。Caddy 配置未改动，前后 SHA256 均为：

```text
c5b47272678546287236e5c682039d67c76cd4ba9331d82e8b8dd96922035c99
```

网关发布清单 `releases/gateway-blue.json` 和 `releases/gateway-green.json` 已同步为实际运行版本。主站原 `SESSION_SECRET` 保持不变；未修改管理员密码。

### 本次维护备份（最新恢复参考点）

本次实际停写后的备份不同于后文较早的演练备份，应优先以此目录追溯本次变更：

```text
/opt/new-api/deploy/backups/agency-maintenance-20260913-Dx3y5N
```

其中包括原 Compose 三文件、Caddyfile、私有 `.env`、密钥归档、私有容器快照、`newapi.dump`、`restore-list.txt`、校验和、迁移日志与生产验证 JSON。`pg_restore --list` 和校验和验证通过。数据库文件为 **10,172,658 bytes**，SHA256：

```text
9fdb9962dfb3adf2edecdbba8432ef65f5567a7b38eaa3fcdf5cfab28d266ecb
```

数据库异机副本已下载至：

```text
E:/new-api-test-cache/agency-release-prep/backup-maintenance-20260913-Dx3y5N/newapi.dump
```

下载后 SHA256 与服务器一致，目录仅当前 Windows 用户和 SYSTEM 可访问。备份含业务数据和认证材料，不要提交到 Git 或公开发送。

原 PostgreSQL 容器 `new-api-seedance-postgres-1` 创建时间仍为 `2026-09-01T03:59:29.458644817Z`，数据库仍为 `newapi`，挂载卷仍为 `new-api-seedance_postgres_data`。没有执行 `down -v` 或 `--remove-orphans`。

### 实际执行顺序与验证

1. 在生产旧服务在线期间完成镜像构建；用确切发布镜像对隔离恢复库启动主站 master，验证正常核心迁移及版本接口。
2. 获取蓝绿发布锁，核对配置、数据卷和 Caddy 指纹，准备三个服务的同版本配置。
3. 停止旧 Hub 和两套旧主站写入器，制作本次停写备份。
4. 执行 `postgres-core-prerequisites.sql`，仅增量添加缺失核心列；然后以 `/agency-hub` 为入口执行 `migrate`。
5. 启动新 Blue master，完成其余核心迁移并确认内部 HTTP 恢复，再启动新 Green 和 Hub。
6. 核对镜像、健康状态、实际挂载、公开页面和静态资源、认证拒绝路径，以及原数据库和 Caddy 未变。

记录时间均为 UTC：维护开始 `2026-09-13T15:45:54Z`；Blue 内部 HTTP 恢复 `2026-09-13T15:49:02Z`；三个服务恢复完成 `2026-09-13T15:49:09Z`。未单独测量公网精确停机时间，不把内部探针恢复时间等同于所有客户端恢复时间。

执行期间，Compose 一次性迁移命令消费了 SSH 脚本标准输入，导致迁移成功后后续启动步骤未继续执行；确认迁移完成后，通过恢复脚本启动服务。相关 `compose run/up` 已改用 `< /dev/null`，避免相同输入问题；**不要为此重新执行完整维护脚本**。

以下公网检查已通过：

- `GET /api/status`：200，返回准确发布版本。
- `GET /agency/readyz`：200，`ready=true`，schema 缺失列表全部为空。
- 主站 `/`、代理商 `/agency/` 及各自抽查的 JavaScript 静态资源：200，资源类型正确。
- 同源无凭证刷新：预期 401；无凭证退出：200；非可信 Origin 刷新：403 `AUTH_ORIGIN_FORBIDDEN`。
- `/agency/sso/start`：200，设置 state/nonce Cookie；携对应 state 提交无效票据：401 `invalid_ticket`。
- 可信 Origin 的主站 SSO 桥接页：200、`no-store`、正确 `frame-ancestors`；非可信 Origin：403；未登录签票请求：401。

证据保存于最新备份目录的 `production-verification.json`；其中明确记录 `authenticated_root_sso_tested=false`。维护后日志检查未发现 panic、启动迁移失败、缺表缺列、密钥加载或数据库连接错误。

### 当前未开放的功能与真实登录验收

本次先开放邀请注册，不等同于代理业务所有能力已开放：

- 两套主站：`AGENCY_ONBOARDING_ENABLED=true`、`AGENCY_COMPONENT_BILLING_ENABLED=false`。
- Hub：邀请开通已允许，佣金消费者和提现仍关闭，`AGENCY_HUB_AUTO_MIGRATE=false`。
- 生产原本已有 1 名 `agency-durable-v1` 用户；关闭开通开关不会取消其持久化计费模式，不得据此声称“所有代理计费已关闭”。
- readiness 检查时有 4 条待处理 delivery，佣金消费者关闭，未手动重放或处理。
- 日志包含现有的历史日结对账不支持提示：历史截止时点需要不可变快照，不能用当前状态检查冒充历史对账完成。此项未在本次修复，不纳入通过范围。
- 未执行付费模型调用、新代理开户、佣金发放或提现验收。

真实 Root 登录由用户在浏览器确认：

1. 在同一浏览器打开 `https://gateway.nexus-reach.com/`，使用现有正式环境超级管理员（Root）账号登录。
2. 打开 `https://gateway.nexus-reach.com/agency/`，点击 **“使用平台登录状态继续”**。
3. 确认进入超级管理员页面。下方账号密码表单用于独立代理商操作员，不能用它验证主站 Root 密码。

必须是启用中的 Root（role 100），普通管理员（role 10）或 API Token 不满足此入口条件。若浏览器原本已登录代理商操作员，先退出代理商中心再使用平台登录按钮；主站旧会话无效时重新登录原账号即可，不需要重置密码。正式开放新代理归属、佣金处理或提现前，还需另外授权并完成相应小规模业务验收。

## 准备阶段完成边界（维护前历史记录）

本节及后续演练细节描述维护授权前状态；“尚未生效”不适用于上文已完成的正式发布。

| 项目 | 已完成 | 尚未生效的部分 |
| --- | --- | --- |
| 登录限流 | 源码修复；内存和 Redis 路由回归通过 | 需提交并发布新主站版本；没有替换当前正式主站镜像 |
| SSO | 校验原 Ed25519 密钥对匹配；正式 Compose 基础服务补充两份只读挂载，Green 继承后也具备挂载；应用 UID 10001 读取测试通过 | 现有主站容器未重建，旧运行容器不会自动获得新增挂载 |
| 数据库 | 完整备份和异机副本；隔离恢复、连续两次迁移、原数据指纹与新 Hub readiness 验证通过 | 正式数据库未执行本次 DDL，仍需维护窗口停旧 Hub 写入器并协调新 Hub 上线 |

未切换公网流量，未开启新客户代理归属、佣金消费者或提现；未修改主站管理员密码。没有把准备和演练描述为生产功能已上线。

## 限流行为

- 登录、注册、2FA 等原 CT 密码尝试额度保持不变。
- `POST /api/user/auth/refresh` 和 `POST /api/user/auth/logout` 改用各自独立的 IP 桶，默认各 120 次/60 秒。
- 新配置为 `AUTH_SESSION_RATE_LIMIT` 和 `AUTH_SESSION_RATE_LIMIT_DURATION`；非正数回退默认值，时间窗口不超过现有内存桶保留期。
- 代理商 SSO 签票在 Root 鉴权后按用户限流，不再消耗 IP 的登录额度。
- 代理商 verify 与 command-proof 都验证 Root 密码，因此共用一个用户级验证额度，避免交替调用或换 IP 增加猜测次数。
- 不清空 Redis 现有 CT 记录；原限流状态按 TTL 到期。此次修改不重置任何密码或登录会话。

回归使用真实路由、隔离 SQLite、有效 JWT 和刷新 Cookie；覆盖内存/Miniredis、Origin 拒绝、刷新轮换、退出撤销、各桶隔离，以及不同 Root 与不同 IP 的边界。

## 正式配置修改

服务器：`47.97.97.89`；Compose 项目：`new-api-seedance`。

`/opt/new-api/deploy/compose.yml` 的 `new-api` 服务增加：

```yaml
volumes:
  - /opt/new-api/deploy/agency-secrets/agency_sso_private.pem:/run/secrets/agency_sso_private_key:ro
  - /opt/new-api/deploy/agency-secrets/agency_sso_public.pem:/run/secrets/agency_sso_public_key:ro
```

这是对原 `volumes` 列表的追加，不是替换原日志、数据、Workbench 密钥挂载。完整合并链为基础配置、Blue 覆盖文件和 Green 覆盖文件；已经验证两服务的有效配置均包含上述挂载。既有 SSO 环境变量不变。

原 SSO 私钥、临时密码交付加密密钥、提现加密密钥原为 `root:root 0600`，已调整为 `root:10001 0640`，以便实际运行用户读取。密钥内容未修改，未重新生成或轮换。公钥不变。

读取探针使用原主站镜像、UID/GID `10001:10001`、`--network none`、只读根文件系统和只读 bind mount；仅检查文件可读，没有请求生产 SSO 接口或创建登录会话。

## 备份与恢复演练

服务器备份目录：

```text
/opt/new-api/deploy/backups/agency-prereq-20260913-LxEPR3
```

包含原 Compose 三文件、Caddyfile、私有 `.env`、代理商密钥归档、私有容器配置快照、PostgreSQL custom-format dump 和 SHA256。目录由受限 `umask 077` 创建；其中包含秘密，不要上传到 Git、工单或公开聊天。

数据库备份为 10,157,303 bytes，SHA256：

```text
d409b7a371e5a4c5dccb7591bac0045a4f0154f999a4a586cfe87eda637ea88b
```

数据库另有本机 E 盘副本：`E:/new-api-test-cache/agency-release-prep/backup-20260913/newapi.dump`。该目录已移除继承权限，仅当前 Windows 用户和 SYSTEM 可访问；下载后的 SHA256 与服务器一致。

隔离容器 `agency-prereq-rehearsal-20260913` 使用当前生产 PostgreSQL 镜像的精确 image ID，`--network none`，无宿主端口，限制 512 MiB 和 1 CPU。只恢复到独立的 `agency_restore` 数据库和独立卷，未挂载生产数据卷。测试后容器已停止，保留恢复数据便于复核，没有删除生产或演练数据。

备份恢复出的快照包含 138 个用户、13 个渠道、24 个充值记录、1 个代理商；这是备份时点，不代表生产实时计数。

执行顺序：

1. `pg_restore --exit-on-error --no-owner --no-privileges` 恢复到隔离数据库。
2. 对原有 97 张表，保存原始列集合的行数和有序数据指纹。
3. 执行 PostgreSQL 专用的 nullable 核心列增量 SQL，再执行本次源码构建的 Linux `agency-hub migrate`。
4. 完整重复第 3 步，验证幂等。
5. 再次使用原列集合计算指纹：97 张表全部保持一致。新列回填不混入原字段比较。
6. 在同一隔离容器中以 UID 10001 启动新 Hub，保持开通/佣金/提现关闭，验证 `/agency/readyz`。

结果：两次迁移成功；Agency 表为 44 张；`missing_tables`、`missing_columns`、`missing_indexes` 均为空；`ready=true`。不把未开启的佣金处理及真实 SSO 登录计入这项 readiness 验收。

本次 Linux Hub 二进制 SHA256：`79f4521a92adf8e3ac31ce269daf509b62359ae08c2e34f032ce37cf183b2690`。这是演练构建，不是已部署的新正式镜像。

具体证据在服务器备份目录的 `rehearsal-result.json`、`rehearsal-ready.json`、两次迁移日志和前后指纹文件中。

## 正式执行前确认清单（历史记录，已按上文执行）

1. 安排维护窗口。主站新增挂载需重建容器；不能假定配置写入后已生效。新限流逻辑还必须随新镜像发布。
2. 正式执行前再做新备份，避免把早先演练快照当成最新回退点。
3. 暂停旧 Hub、独立 worker 和对账任务；新旧 Hub 写入器不能跨 schema 回填混跑。
4. 用演练过的核心字段 SQL和新版本 `agency-hub migrate` 执行增量升级。核心 SQL不替代主站其他认证、业务表的正常版本迁移。
5. 以新 Hub、原有持久密钥和正确挂载启动并验证 readiness；与所有主站槽位及后台执行节点兼容后才能开放新代理用户。
6. 有 durable 用户后，不得简单切回不支持该计费语义的旧镜像。禁止 `down -v`、`--remove-orphans`、重建数据库或直接覆盖真实余额。

准备阶段收尾检查：Blue、Green、旧 Hub、PostgreSQL 均保持健康，容器创建时间未变；Caddy SHA256 与备份前相同，Blue 100% / Green 0% 未改动。此处指正式维护前；维护后的容器替换结果以上文为准。

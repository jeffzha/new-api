# 国内网关蓝绿与备用生命周期

用户要求，2026-12-10。适用于国内产品 Gateway；其他环境必须分别确认入口、角色、数据库与授权，不能直接套用国内地址。

## 常态目标

1. 网关入口仅保留本次正式蓝、绿和一台已验收备用。发布期间允许临时零流量候选和排空实例，但验收完成必须逐台收尾，不能把历次蓝绿、canary 都常驻运行。
2. 旧版本保留不可变镜像、受保护配置和回退凭据即可作为冷备；不因此长期运行额外整套网关。备用也须验证当前认证、账务与结构兼容，不能仅凭健康接口返回 200 认定可回退。
3. 三台指网关应用入口，不包含数据库、Redis、Caddy/DNS、独立代理商及模型健康 worker。不能为减少实例数而停止其他服务或把不同账务角色强行混成同一进程。

## 内部连接随正式蓝绿切换

- Model Mock、OPS 与其他同区域内部调用方必须使用经过验证的固定内网服务入口，不得依赖带提交号、容器 ID 或旧版本名的网关。保持现有鉴权、请求头、区域与网络边界；只切换目的地，不把接口公开到公网。
- 固定入口只选择当前发布记录中已准备、健康的蓝绿。不得依赖 Docker 对同名 alias 的不确定解析，不得以 DNS 变更已经落盘代替实际连接验证；检查连接复用及消费者 DNS 缓存。
- 先比较既有 Caddy 的实际运行配置与部署源；存在差异时不得盲目 reload 源文件覆盖线上路由。可以使用仅连接同区域容器网络、不发布宿主机端口的轻量内网代理，或已验证的私网监听。复用经过校验的蓝绿代理配置，保持 SSE，不重试已派发的付费 POST，不新增认证绕过。
- 独立代理必须显式配置当前私有 DNS 解析器。`gateway_private_dns.internal_listener(..., resolver=<私有DNS地址>)` 可生成该配置；不能让 Docker 的旧 `new-api` alias 决定代理上游。验证健康检查、实际管理读接口及签名接口，至少跨两个健康检查周期，旧节点停止后再次确认。
- 内网入口须交付固定服务名、独立 Compose/不可变重建配置、网络 alias、owner 挂载及回执；备用入口同样持久化。旧消费者尚未重建时，以不冲突的兼容网络提供旧 hostname 解析，并校验绕过 hosts 文件的实际 DNS。运行中 hosts 覆盖仅是过渡手段，不能替代重启/重建路径。新增网络不能断开现有网络或重启持有内存会话的服务。
- 先准备零流量候选，验证关键管理读接口、Mock 的内部签名/会话接口、长连接与异步任务，再渐进切换调用方。旧实例仍有请求、流或任务时继续排空，不能强杀。

### 共享公网入口解析巡检（国内产品，发布运维）

- 特例：旧脚本 `docker cp` 覆盖已挂载的临时解析文件后，旧 inode 链接数为零，重新 bind 可能报 ENOENT。不得反复挂载、卸载或重启入口。仅限已授权的国内旧入口，发布控制器可一次性调用 `scripts/release/gateway_orphan_resolver.py` 的 `repair(pid=..., identity=(设备号, inode), previous=..., target=..., before=..., observe=..., restored=...)`。不是常驻或自动恢复入口，无页面和按钮。先取得共同维护锁和索引回执，核验运行配置与原始备份、进程、镜像、旧巡检、两台解析器的实际服务目标、hosts 及 Docker 备用解析，保证权重、真实目的地、证书和路由不变。禁止把此操作当成正式入口交接。
- 只允许同网段、等宽末两位地址的原位修复，不截断或替换文件。`before` 在最后写入前再次核实上述条件；`observe` 连续覆盖至少两个入口健康周期，复验全部实际目标、原 PID、原地址可回退、上游错误、TLS、CPU、磁盘和原巡检不再报错。均须返回布尔真。观测失败按原描述符恢复并执行 `restored` 回读，若有外部改动则拒绝覆盖。结果与三次回调证据写入发布回执，未通过不再放量。此操作不修改持久启动源；后续仍须按下面要求升级巡检并独立验收重建。

- 沿用原 `gateway-private-dns.service`。首次迁移前逐一核对在运行脚本、启动命令及正式提交的文件哈希。旧脚本无条件覆盖解析配置，不能随原生入口继续使用。先用同版 `python3 scripts/release/ensure_gateway_private_dns.py <完整路由标记路径> --check` 只读检查；从标准输出和退出码查看结果，常驻模式查看原单元 journal。没有业务菜单或按钮。脚本入库不等于宿主服务已升级。
- 仅限 `private-dns`、`gateway-production` 及指定国内网络。`legacy-verified` 表示原单文件 Caddyfile 入口的固定私有 DNS 在前、Docker 内置 DNS 在后。`legacy-drift` 不能当作通过；`--once` 与常驻模式对旧入口**可能写入**，须先确认原始解析、固定 IP、受保护目录、发布互斥及回退条件，不能用来试探。身份、PID、网络或标记变化时停止本轮修复。仅在维护所有者确认后安装，禁止为解决巡检失败重启公网服务。
- `native-verified` 表示原生 `entry.json` 使用只读目录、三个网络、Docker 内置解析及固定转发，未配置显式 `ndots:0`。原生入口在所有模式下只核验，不覆盖文件、不挂载；漂移从已验证的创建配置修复。两侧都要另验所有上游解析及实际地址（包括 hosts、备用网关、Model Mock）、冷启、证书续期、长流、财务单写与反向切换。运行标记和启动配置须重新签核，旧摘要不一致不得直接沿用。

### 国内佣金候选静态文件预置（不接流）

- 仅供发布负责人在互斥锁内使用 `scripts/release/gateway_commission_assets.py` 的 `stage(root, manifest, pin=..., additions=..., guard=..., verify=...)`。无页面、按钮或常驻程序。只用于复用原镜像、只读挂载独立 `new-api` 的候选。不能覆盖同镜像旧版本的回退清单或用此步骤代替实际三槽验收。
- 先核实同版本索引、原站点健康、当前正式分支固定包与冷启动候选的镜像 ID、二进制摘要、HTML 入口及其实际下载内容。`root` 为现用归档根目录，`manifest` 取该包的 `manifest.json`。单独核对 `pin` 为按键排序、紧凑分隔、默认 ASCII 编码 JSON 的 SHA-256。`additions` 仅传预审缺失的带哈希 JS/CSS 路径与原字节，最多 16 项。已有文件全部核对，依赖文件先于入口发布，只新建不覆盖。
- `guard()` 持续复核配置、权重、进程、唯一职责、负载及客户请求，`verify(原路径, 期望摘要)` 串行经过实际 HTTPS 入口，核实 200、无重定向、非 HTML、正确 MIME 和完整内容，两个回调仅在通过时返回真。拒绝或中断后保留已发布的不可变文件，重新清点缺项；不删历史文件、不重启入口、不调权重。全部路径一致后将结果和对应镜像、二进制、构建版本、发布工具版本及现场证据写入独立发布记录。返回值不是接流许可。各正式槽确认时必须重验收到的完整静态资源、容器身份与原有职责。

- 仅国内 `9a7d999d1`：`stage_retail(root, manifest, additions=..., guard=..., verify=...)` 专用于固定清单 `d486d4f7ec9c…`。从已封存构建包取原审的 52 项（排序路径摘要 `99286e1ebb56…`），包括配套许可证和异步 CSS。须先核验实际只读候选镜像、程序、页面入口及入口字节，复核上文全部保护与索引门禁；不开放任意补件路径。中断后仍提交完整 52 项，已存在文件须逐字节核对，只补缺失项，按同样要求全部回读 261 项。不覆盖旧资源、路由或原清单。只在新控制器显式调用，无后台或页面入口，旧 `stage` 限制不变。

### 国内佣金候选按实际程序核验静态文件

- 发布负责人在五把互斥锁、同版本索引检查和持续负载保护下，调用 `scripts/release/gateway_commission_assets.py` 的 `verify_bound(root, manifest, slot, inspect=..., landing=..., direct=..., public=..., guard=...)`。限 Linux 宿主、可信发布目录下只读挂载 `/new-api` 的候选。无页面、按钮或新服务。`root` 为本次仅属发布方的程序目录，程序须不可写、单链接。`manifest` 为固定构建包的清单。`slot` 只含事先核准的 `containerId`、`imageId`、`binarySha256`、`revision`、`manifest`（同上节清单摘要）。必须独立核对创建凭据、镜像及启动参数，不能用待验进程自报的哈希代替核准值。
- `inspect` 按完整 ID 获取真实容器，`landing` 对当前候选直连 GET 首页并用同版本 `gateway-static-assets.py` 的 `entries` 解析，`direct` 对同一容器下载入口文件，`public` 从现用 HTTPS 入口下载全部文件。两种下载与上节一样验证状态、类型和内容，`guard` 检查原服务、锁、实时负载及变更中止条件。任一异常停止推进。首次和末次检查核对容器、启动时间、init 的唯一子进程、实际执行文件和挂载同源。容器重建后重新核验。
- 仅把 `scope=domestic-static-assets-only` 的回执附到本次对应容器的独立记录。不可覆盖基镜像清单，不替代未挂载程序的镜像验收或索引、健康、职责、退路和正式入口审查；只读预演的回执不得用于放量。未通过正式接流验收时不得写入路由标记。保留原版本回退材料。

### 国内佣金退款生产者：三槽核验与受限回退

仅发布运维使用，无页面、按钮或新增服务。`python3 -B scripts/release/gateway_private_dns.py --marker /opt/new-api/deploy/releases/gateway-routing-mode.json check-refund` 在原网关锁内只读核验，结果看标准输出 `scope=domestic-refund-routing-only`、`verifiedSlots=3` 和退出状态。命令不自动登记、不启动服务，不表示公网、后台、财务单写、数据库或原单恢复已获准。外层编排负责其余互斥锁和持续保护，不能先单独占住子命令要取的网关锁。

1. 首次登记前，按本文下方单笔恢复流程从独立可信构建及三份审批材料执行 `refund_fleet_ldflag`，取得包含修复的三槽固定清单。不能从现场自报版本拼出许可。核实候选经过生产级可写、回退、签名访问、职责及同版本索引验收，版本均支持分层退款；独立审核 Caddy 运行与重建配置、两个解析路径、备用别名、长连接、真实目标与备用职责。不能以只读预演替代，不能沿用旧版三个标签。此流程只支持 `NODE_TYPE=slave`、`release.scope=cn-refund-gateway`、只读绑定独立可执行文件的正式槽。先保留原服务，未满足上述条件不得启用。
2. 由可信发布控制器保管同版本 `gateway_private_dns.py`、`gateway_refund_fleet.py`、`gateway_commission_assets.py`。互斥内提供独立受保护的 `releases/domestic-refund-fleet.json` 和路由标记的 `refundFleetSha256`（文件原字节）。记录包含 `site=gateway-production`、`network=new-api-seedance_edge`、`dnsConfig`、`dnsId`、`corefileSha256`、`caddyId`、`caddyConfigSha256`、`refundFix` 完整提交、`approvedRefundFleet`（上述 `-X main.approvedRefundFleet=` 右侧完整值）和 `slots`。其键 `blue/green/fallback` 依次对应 Hub 的 `blue/green/standby`。每槽包含 `verify_bound` 的五项固定字段、`container`、`address`、`releaseDir`、`readyForTraffic=true`、`argsSha256`（预审 Docker Args，空为 `[]`，紧凑 JSON、默认 ASCII 编码）、`assetsSha256` 和 `indexesSha256`。后两项对应 `prepared[槽]` 或当前 `preparedBlue/Green/Fallback` 下的独立回执原字节。静态回执来自 `verify_bound`，索引回执须有 `ready=true`、同一 `site` 和完整 `revision`，另留原始索引报告。每次换版、重建或重启都需重新验收。保护记录与标记由发布方独立保管，不能同时撤除、回滚到旧脚本或改用另一目录规避核验。
3. 已登记后 `split --green-percent <比例>` 在改文件前重新核实正权重槽和备用，`rollback` 只要求已核准的热备可用，不再依赖故障主槽在线。两者均检查入口实际 `getent hosts new-api-pricing-reserve`、静态覆盖及受保护程序和回执。未登记的旧环境保持原紧急回退行为，`check-refund` 拒绝；仅有记录或仅有标记摘要也拒绝切换。新旧交接前后检查两次真实入口健康周期、实际连接和持久源；二文件顺序发布不等于跨文件事务。任何结果不明先复核实际解析与流量，禁止重放财务 POST。不得删除回执、改路由记录强行复用不兼容回退包。

#### 仅国内产品：从 7266dc24c 保留原监听的受限验证

- 两个备选目标是独立的整组，**不能串接、混用或互相沿用批准**。原 `da1308232` 组合沿用无 `candidateRevision` 的既有方案。含直营定价的 `9a7d999d1` 组合必须在外部摘要绑定的批准中显式传 `candidateRevision=9a7d999d1a792ead371c2dc8a14746d39d32ff67`；调用 `gateway_refund_fleet.outbox_entry_proposal` 正向和逆向均要传同一 `revision`。新组合还要逐槽核对专属程序、261 份资源、6 个入口、清单及索引工具摘要和 `4895c5616be2…` 完整旁路配置。仅靠更改容器名、传旧摘要或单份索引报告均不能准入。
- `9a7d999d1` 对应的离线三槽核对仅使用 `scripts/domestic_commission/retail_refund_pair.py` 的 `refund_fleet_ldflag(repo, slots, scope=..., review=..., hub=..., bridge=..., indexes=..., manifest=...)`。`slots` 沿用下文的三项固定格式，作用域为 `tenant_37d7eee224105e97/gateway-production`。传入封存的 `scripts/domestic_commission/refund-compat-review.json`（按 Git 原始 LF 字节读取，Windows 检出如有换行转换，使用 `git show HEAD:scripts/domestic_commission/refund-compat-review.json` 的原始字节）（SHA-256 `e3e3923aea0d65ced32ddfb402dd501769014b58eb0921ab34dac0a353313417`）、普通 Hub、价格桥接、队列索引工具与静态清单的原文件路径。返回单次恢复构建输入，绝不自动注册、路由或授予恢复权限。旧组合继续用 `tier_recovery.py`；不得混配，两个三槽并存时禁止执行单笔恢复。
- `9a7d999d1` 私有入口只用无自动签发的只读证书配置。`gateway_joint_canary` 从当前已登记原入口重读配置，先校验 `4895c5616be2…` 路由及其反变换，再按 OPS `ops_entry_passive._static_tls` 的固定规则推导私网配置，逐项相等且摘要为 `4c9f7c2ebe90…` 才继续。另验只读根、14 个只读单文件绑定、原入口独占证书卷。监督程序仍须独立核验每站证书、私钥来源、剩余续期窗口和实际握手、挂载、持久化、原入口稳定性。私网回执不得用于公网监听或证书交权。
- 提前核对生产价格政策的版本和旧程序可读性。旧版拒绝非零且不等于默认售价的直营系数，禁止在回退依赖它的期间发布不兼容策略。核实站点连接来源一致；出现配置变化、已写新格式、签名不一致或旧账回读不一致时，不得据此工具宣布可回退。先完成独立退款三槽、真实库兼容、受保护入口登记和业务验收，再运行下述流程。此处记录为发布工具适配，不是已登记、已放量或已交权。

- 仅供发布进程在既有五锁和持续监控下调用 `scripts/release/gateway_joint_canary.py` 的 `exercise`，无页面或常驻服务。继续使用 `gateway_private_dns` 原子更新；旧清单保持原路径、新清单绑定未发布端口的独立入口和解析器。两组各自执行上述完整登记和热备检查，不得混拼三槽、只凭临时验证标记就绪或将旁路清单替换到原入口。
- 发布人独立固定原件与新清单的摘要，在新清单同目录封存 `domestic-dns-canary.json` 和外部摘要。限定 `scope=cn-http-5-percent-return`、站点、原标记及两文件摘要 `baseline`、原文 `weights/hosts`、目标标记摘要 `candidateMarker`、目标蓝槽地址 `candidateAddress`、签发秒 `issuedAt`、`writerGeneration=5`、`backgroundTransfer/d1/recovery=false`。每次只准一个受监督往返。上线前另验真实启动和重建、两组热备和 Hub、索引、静态资源、退款兼容、旧账可读、无新格式写入、无后台争抢和现网完整依赖。不可调用单笔恢复。
- `guard(old,new)` 须在两次前进前核实这些证据及实时负载、原业务职责；`resolve(阶段)` 须验证实际重载、直连和容器解析及备用路径；`observe()` 限时核对公网唯一请求号和实际槽位、模型接口成功率和延迟、流与任务。钩子须显式返回 True；独立看护异常应立即触发回退。先发 95:95:10 权重，再加一个地址；只限制新蓝的选择权重，不能保证请求比例，内网同入口也会受到影响。撤回先撤地址，再恢复权重。保持监控及两组实例直到证实真实连接和异步任务排空。
- 日志及回执留存至本次受保护发布目录。写入回执丢失或监督进程退出，在五锁下以原文件和原摘要调用 `recover`，仅从已知中间态退至原态，不依赖新组健康。漂移、锁丢失或旧组不健康时保留现场，走原已核准紧急回退流程。往返成功不等于后台租约、四项桥接、公网备用、财务写权或正式全量交接。

#### 国内产品主地址池分级切换（发布进程专用）

- 交接前由国内产品发布进程在五锁内调用 `scripts/release/gateway_primary_recovery.py` 的 `inventory`，无页面或常驻进程。按当前入口、完整 ID、镜像、两张网络、挂载及配置摘要核对原三槽、两个 Hub 状态实例和唯一 worker；后台以 owner 文件、扫描器以数据库和定价交接回执、桥接以实际四份 manifest 及运行回执为准。历史 `agencyWorker`、`agencyBlue/Green`、`ordinaryScannerOwner` 和 `recreation` 可能滞后，不能据此启动旧容器。另用 `candidate=True` 验证新版三槽，禁止动态分配地址或关闭自动重启的短时实例成为常态主池。
- `seal` 仅在本机受保护发布目录（0700）首次写入 `recreation.private.json`（0400），核对前后实况和原文摘要；配置含凭据，不得输出、传出或入库。对外回执只保留摘要、验证结果和运行身份。此文件是重建输入，不是投产授权。使用前须独立确认原镜像、具名卷、挂载源、两个地址未被其他实例占用、原执行者已安全交接且后台不重入；重建后按新 ID/PID 重新执行索引、资源、路由、租约、四项绑定和原账验收，不能复用旧进程的准入记录。

- 长期保留主池使用 `scripts/release/gateway_primary_accept.py` 的 `accept(path,digest,snapshot,handles=...,observe=...)`，作为上述控制器的末步回调。由发布监督进程独立取证；禁止直接传常量模拟通过。要求两槽各有真实成功的模型流式调用、无异常或重复消费记录，并按站点、租户确认选流后普通批次的真实收件时间、范围及游标。观察至少 22 秒，结束后 15 秒内核验，原入口、四处热备、Hub、扫描器和五代写权保持原归属。`model` 按蓝绿记录成功 POST 数、成功结束的流数、未完成数、错误数、重复消费日志数及未验证流数；`priorReceipt/freshReceipt` 为游标、批次号、事件数、收件毫秒。不得包含单笔用户信息。`domestic-primary-stages.primary-proof.json` 为过程证据，仅当同一次的 `.accepted` 匹配、`.returned` 不存在且实际解析、各槽及职责重新核实后，才视为主池保留。`recover` 仍使用先前封存的原件和五锁恢复；不能用此回执越过新旧备用、桥接或财务交接。
- `scripts/release/gateway_primary_stages.py` 仅在已演练上述回退、双组三槽独立登记及全部真实准入检查通过后使用，无菜单、定时任务或常驻进程。保留原公网监听、证书、四处版本化备用、Hub 与五代写权。**只迁移 `new-api`、`new-api-green`，不能据此退役旧组或宣布完整交接。** 直连备用、版本化 Hub、快照、租约、后台、四项桥接、财务需分别验收。原 5% 批准不能复用。
- 在受保护的新组标记目录保存 `domestic-primary-stages.json`，独立封存原始字节 SHA-256。沿用 `site/baseline/weights/hosts/candidateRevision/candidateMarker/issuedAt/writerGeneration/backgroundTransfer/d1/recovery`，另需 `scope=cn-retail-primary-stages-v1`、`entry`（原公开入口完整规范化摘要）、`review`（独立验收摘要）、`candidateAddresses`（新蓝、绿私网地址）、`shares=[0,0,5,25,50,100,100]`、`reload=false`、布尔 `retainPrimary`。60 秒内启用，300 秒内完成。仅限 `7266dc24c` 至 `9a7d999d1` 及固定双组，先预载权重，逐档确认，最后撤旧地址再收敛权重。百分比为选择权重，不保证精确请求比例。内部消费者也受影响。
- 五锁下 `run(path,digest,handles=...,guard=...,resolve=...,observe=...,rollback_ready=...,accept=...)`。监督进程须独立持续监测，异常撤回。`rollback_ready(old,grant)` 实测旧组可回退、原职责和财务代次，`guard(step,old,new,grant)` 核对独立批准、鲜活索引、价格、退款、桥接、原账与资源。`resolve(step,(weights,hosts))` 验证原文件、两条解析链及备用；`observe(step,share)` 实测外部请求号与双组归属、在途流、接口错误及延迟、OPS 上报。仅返回 True 可继续。`retainPrimary=false` 必须省略 accept 并自动退回。保留新版主池必须独立批准、保证所有进程重建后仍使用新组并保留原组、完成外部监督与异常回退准备；`accept(digest,(weights,hosts))` 持久化并独立读回主池交接回执，不能直接把私网标记复制到公网。
- `.started / .accepted / .returned` 为单次生命周期凭据，须核对实际文件、解析及入口，已回退以 `.returned` 为准。中途退出按原文件与独立摘要在同一套五锁内调用 `recover(path,digest,handles=...,resolve=...,rollback_ready=...)`，不依赖新组。已变更入口、财务或职责时不能按此单独退回。漂移、旧组不可用或回执不明时保留两组，禁止跳过门禁、重放请求或停节点。

#### 国内产品：旧备用网络保留时独立验证新版热备

- 版本专属热备须显式设置 `AGENCY_COMMAND_WORKER_MODE=standby`，两正式槽设 `owner`，均为 `NODE_TYPE=slave`、`OPS_GATEWAY_ID=gateway-production`，`NODE_NAME` 与完整容器名一致。仅限发布人员配置，无页面按钮。待命模式不领取或回扫代理商命令；HTTP 回备不自动赋予此职责。无显式配置的历史普通节点仍逐实例轮询，不得把它们算作已交接。仅版本专属国内备用名缺配置即拒绝启动。
- 两正式槽只读挂入同一个 `/opt/new-api/deploy/gateway-background` 到 `/run/gateway-background`，`GATEWAY_BACKGROUND_OWNER_FILE=/run/gateway-background/owner`。经共同发布互斥预先准备普通文件 `agency-commands.lock`（与既有锁同权限；不替换、不删），切换期间只按既有流程交接 owner。每轮持锁到原回执完成，逐笔领取前检查 owner 和停领，已领取则完成后释放。`check-refund` 对版本专属槽复核实际进程角色和锁挂载；另验 owner 内容、在途清零、命令终态及冲回事实。超时日志 `agency command drain not confirmed` 表示排空未证实，按原命令查证，不重放、不强停。旧网关、旧 Hub 及其他租约均不受本锁保护，须独立排空。未核准前保留原执行者，禁止直接转移普通后台或财务写权。

- 旧入口仍解析 `new-api-pricing-reserve`，Docker 兼容网络上的别名可能遮蔽私有 DNS。旧入口、旧热备及其已有连接保持原样，不断开兼容网，不在生产 hosts 写死动态地址。此流程只供国内产品发布运维使用，没有前端菜单或按钮。
- 在受保护的发布进程内，核实正式配置、静态资源、退款版本和真实启动来源；`gateway_refund_fleet.reserve_proposal(source, pin)` 仅对已核验的原配置生成内存候选，限定替换四处独立备用代理地址，两处保留 10 秒主动检查。其余路由、证书、普通上报、财务写权不变；源摘要变化立即重新评审。命名 `cn-gateway-<完整提交的前9位>-reserve`，使用 Docker 实际容器名，和入口只共享国内 edge 网络。先验收热备，在已有蓝绿持续服务的前提下再启动无公开端口的独立候选入口，跨两个健康检查周期实测所有备用路径、旧连接和依赖。先启入口可能缓存热备不可用状态，不能只看 `getent`。
- 使用新名时，独立审核的 `domestic-refund-fleet.json` 须含 `reserveRoute`（必须等于该热备完整容器名），并按原流程绑定新入口与核准清单摘要。`check-refund`、`split`、`rollback` 均要求原生配置目录为只读挂载且启动文件、运行和自动保存内容一致、明示容器身份及仅有一个正确地址，拒绝静态覆盖或降回旧名。保留旧清单的原检查。入口和控制器须配套交付；配置生成或检查成功不等于登记、核准接流或授权接管。全站依赖、两端实际解析、独立证书管理和公网双协议交接另验，回退必须使用含退款修复的版本。


## 后台职责与数据库迁移分离

- 两台正常 HTTP 网关继续使用 `NODE_TYPE=slave`。仅搬迁后台职责不能把候选改成 master；master 启动会执行数据库迁移及角色初始化，属于另一项受门禁约束的工作。
- 两槽挂载同一个国内专用目录，以 `GATEWAY_BACKGROUND_OWNER_FILE` 指定原子更新的 owner 文件；内容是唯一、已验收实例的 `NODE_NAME`。配置后文件缺失、读取失败或不匹配均不启动下一轮后台任务，不回退成 master。未配置时保留旧部署行为。
- 目录预置 `subscription-reset.lock`、`credential-refresh.lock`、`redemption-expiry.lock`、`auth-cleanup.lock`、`system-scheduler.lock`、`ops-retention.lock`。Linux 文件锁对同机蓝绿互斥；锁文件不能替换、删除或挂成彼此不同的文件。其他平台配置此模式时必须拒绝无锁执行。
- 切换 owner 前，候选必须通过接口、结构和后台配置验收。原子写入新 owner 后，旧轮次持锁运行至结束，新执行者等待后续 tick；系统任务沿用数据库 per-type 租约，已认领的任务继续完成，不能为交接取消客户任务。记录旧/新 owner、活动租约、运行锁和执行证据。
- 首次迁移旧 master 时它不识别 owner 文件，必须先迁走 HTTP 依赖、核对并排空原有任务，再进行受控交接，不能仅写文件就宣称它已失去职责。无法证明安全交接就保留旧健康路径，报告阻塞原因。

## 普通用量上报必须单独交接

- 切流前盘点普通用量扫描器（`ops_push_states`）、用户同步、目录及代理商发送等各自的租约和在途操作；HTTP 权重、系统任务 owner、定时器和进程健康都不能代替这些检查。严格核对网关、数据库和状态行，其他站点或旧行不得纳入操作。
- 记录完整旧实例身份、旧扫描 owner、游标、已确认计数和待发批次状态。旧槽零流量、工作已排空且新版就绪后，使用经隔离测试的租约交接。若只能在旧进程停止后由新槽续租，先保留可重启的旧容器及恢复材料；移除必须等接收方回执核实。运行中的扫描器只有在能证明没有待发或在飞批次、并原子复核旧 owner 及原进度时才允许改租约。使用普通选举时保留自动恢复期限；使用显式 owner 时先验证选举及回退路径。
- 不重置游标、失败状态或持久批次。持久批次按原编号和内容恢复，不能因交接清空或改编号。核对当前正式蓝或绿实际取得并续租，游标延续单调推进，确认计数增长，OPS 以同站点 `gateway_id + batch_id` 查到交接后新普通批次。快车道 `gw-committed-*` 回执不能单独证明扫描器接续成功。
- 证据未齐时不能删除旧容器。若备用抢先获得普通租约，继续核对正式槽接管，不能用备用成功冒充新版正式槽接管。最终保留两台正式槽与一台已验收热备，记录独立租约实际执行者、首个新普通批次及回退配置。

## 快照排空随发布记录切换

- `cn-gateway-report-checkpoints.timer` 不再绑定某个旧 canary、旧镜像或旧 receipt。每轮从 `/opt/new-api/deploy/releases/gateway-routing-mode.json` 选择当前已验收蓝绿之一，核对完整容器 ID、镜像、准备回执、健康和对应区域；没有合格实例则拒绝执行并告警。
- 使用该实例镜像里的 `/agency-stats-prepare -log-dir= -flush-states-for=gateway-production`，单页最多 10 条、既有超时和维护互斥不变。只排报表快照，不改变充值/消费/退款原始事实、扣款、资金分摊、佣金或提现。
- 验证重复写入保留最新快照、事实即时入队、关闭合并后待处理标记仍能排空。核对同一 event ID 从本地队列送达 OPS 并完成投影。共享队列无可靠写入者归因时，不宣称某进程的减量百分比。
- 受版本控制的执行入口为 scripts/release/gateway_snapshot_drain.py；传入 --marker 和原维护锁路径。发布记录须显式包含 snapshotSite=gateway-production、当前两槽准备回执及其 revision；每轮允许从不可用蓝槽回退到已核验绿槽，不允许回退到旧 canary 或其他站点。

## 独立代理商后台与 OPS 桥接交接

- 内网 HTTP 固定入口和宿主机 Docker 桥接是两条独立依赖。后者执行代理商同步命令，使用独立国内 Agency Hub worker 的完整容器 ID、镜像和桥接哈希；主网关蓝绿的持久内网入口不能替代它。
- 更换或退役 Hub worker 前，按 OPS 仓库 `scripts/agency_worker_binding/README.md` 核对管理下发、夜间复核和绑定巡检共享的实际 systemd 配置。先用已安装桥接完成同区域、同源库和 OPS 作用域的只读检查及一页预览；保持原单实例锁，确认无在途租约后交接管理下发，并核对运行进程实际绑定。
- 退役旧 worker 的验收至少提供三份新证据：管理下发使用新目标，巡检由原 timer 触发并成功，夜间复核实际推进游标或明确返回无待复核项。`timer active`、进程返回 0 或健康接口 200 都不能代替这些证据。限时结束但完成零页仍须报告原因；不能为追进度扩大锁等待或重置冲突、死信。

## 每次发布必须收尾

1. 从远端最新已提交版本固定 SHA 构建；不能打包其他会话的本地修改。核对必需索引、确切镜像静态资源、候选配置与完整角色清单。
2. 整机 CPU 75% 不增加维护负载/流量份额，85% 取消本轮自身可选工作；任一受影响文件系统达到 90% 停止耗空间操作。正常客户请求、账务与同步不能停。
3. 渐进切流并保留已验收回退路径，同时更新固定内部入口、后台 owner、快照执行目标及部署源配置，禁止下次 Compose 重建恢复旧依赖。
4. 对所有旧网关逐台核对入口权重、内网消费者、活动连接、任务/发送租约、定时器和主节点职责；同批替换 Agency Hub 时同时通过 OPS 桥接交接验收。至少经过适用的排空窗口，且实际活动已清空，才可优雅停止。保留镜像、配置、财务历史和独立静态资源归档，不在发布中 prune。
5. 结束报告列出实际运行蓝、绿、备用完整身份，后台 owner、定时器实际执行目标、冷备与仍排空实例；确认旧节点已停止心跳而非仅隐藏 UI。
6. 新增 502/503、排空/投影异常、账务不一致或健康回归时停止推进并恢复兼容健康路径，保留首次异常证据，不重设基线掩盖失败。

这份文档是发布要求，不表示线上已完成迁移。每次执行必须另留实际版本、时间、检查与交接回执。

## OPS 发布范围

- OPS 部署也先获取对应远端分支最新提交，固定 SHA，隔离构建并完成所属索引门禁，再蓝绿发布；不能使用其他会话的本地修改。
- 本次仅迁移国内 Gateway、内部目的地和排空执行者，不升级或重启 OPS。不变更其他地区、计费钱包、资金分摊、佣金和提现。

## 国内产品佣金：已有进程承载，独立职责交接（2026-12-13）

这是交付规范，不是现场已完成的迁移。未经明确授权不得新增或退役常驻组件。原 `scripts/domestic_commission/prepare.py`、`financial_entry.py`、独立 source 和 `consume-domestic-commission` 只保留旧版兼容和已批准回退用途；常规发布不执行旧安装流程。聚合与 OPS 需分别固定正式提交，先通过 OPS 本版费用索引门禁，记录受影响盘及 CPU、流量、租约和异常回退证据。

| 原常驻职责 | 整合位置 | 退役前的实证 |
| --- | --- | --- |
| `domestic-commission-source-blue/green` | 两台正式聚合进程已有的独立 mTLS 监听 | 两槽逐一从 OPS 网络通过原账探针、错证书拒绝、源库绑定和在途排空验证 |
| `domestic-commission-source-entry` | OPS 每次核账读同一内网路由记录，直连选定槽 | 两个普通 OPS 和登记命令均已改用新路径，无旧地址调用，原双工会话已排空 |
| `domestic-commission-selected` | 现有国内 Agency Hub worker 同一轮消费、同一逐笔租约 | 完整 worker 的选中单据、退款、普通队列均有对应回执，无旧租约，选中单不入旧佣金账 |
| 两台 `tokenops-finance-*` | 普通 OPS 蓝绿，同一时刻仅一台受理新财务决策 | 核实精确租户、写入者代次、操作台、API、原单补录与回退，旧连接排空 |

### 发布操作

1. 复用 `scripts/domestic_commission/integrated.py` 的 `gateway_settings`、`ops_settings` 生成**增量**环境配置；保留原有职责，不继承旧独立进程的全套环境，不改普通用户、资金、价格或同步开关。Gateway 必须是 `OPS_GATEWAY_ID=gateway-production`，`AGENCY_COMMISSION_SOURCE_NETWORK` 为已核准容器网络（私网 IPv4 /16 或更窄，恰好一个匹配地址），`AGENCY_COMMISSION_SOURCE_PORT=18443`；与 `AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS` 互斥。仅将服务端证书、服务端私钥及客户端 CA 只读挂到指定文件。不得发布端口、使用 host 网络、加入公网路由、借用普通 HTTP 反代或关闭证书验证。
2. 从候选 OPS 所在网络以实际客户端证书运行 `agency-commission-operator -mode source-check -tenant <国内租户>`，仅设置一个原账地址。检查真实证书、`GET /internal/domestic-commission/v1/check/ready`、源库约束、容器重建和失败场景。旧版没有探针，不能以健康 200 代替。`switch_source` 需要发布锁、实际 inspect、已验收完整 ID、相同网络、原记录字节及**实时执行上述命令**的 `probe(id, endpoint)`，禁止用常量通过。默认预览；仅经授权方可 `apply=True`。首次建空目录 root:OPS组 0750；路由目录单独只读挂载，不能混放证书。切换前复查两槽来源，切后逐个检查消费方。回退选择仍兼容的槽并递增代次；无论失败还是超时，都不自动重放已发出的财务 POST。
3. Hub 只替换现有后台执行者，`AGENCY_HUB_BACKGROUND_DISABLED` 不得为 true，`AGENCY_HUB_FACT_PROJECTION_ENABLED=true`，实例标识唯一；未选单的旧计佣开关原样保留。正式切换前核实原库和归属触发器。领取后最多 5 秒确认、45 秒完成选中交易，租约 60 秒，退出等待所有已启动的后台职责；先单独排空、核验，再关闭进程，禁止用固定时长代替排空回执。只收到退出信号、队列为空都不是已交接证据。核对原 Hub 桥接完整 ID、哈希、管理下发、夜间复核和巡检，不另起一套邮件、扫描或导出服务。
4. 按 OPS `docs/operations/AGENCY_DOMESTIC_WITHDRAWAL_RECONCILIATION.md` 的首次合并条件执行。`ops_route.paired_routes` 仅在原匹配规则和持久源都吻合时生成候选，需先核验普通槽完整 ID 和实际角色、运行配置摘要及 Caddy 语法，再核验写入权、同址页面与精确租户 API。数据库写入权、Caddy 与原账路由不是同一次切换。不能保证无中断就保留旧健康路径。不要对已受理的业务使用空账交接。
5. 各项分别验收、排空、按授权退役。发生异常立即停止增加流量并切回健康兼容路径，核对原单号和账务；不可复用已退休 writer，不可重置游标、丢弃快照、重复登记或推断银行结果。没有安全的已登记财务身份时仅做本地夹具验收，不借客户账号试单。记录实际保留和退役数量，不能把目标数量记成已完成。

### 国内旧 Hub 单笔分层冲突核验（仅 PostgreSQL，只读）

仅国内发布运维使用，无页面、无常驻任务。先核实发布互斥、版本、旧进程和主库身份、负载、挂载和本版索引。使用受保护的国内 `SQL_DSN`（设置 `default_transaction_read_only=on`）和 `OPS_GATEWAY_ID=gateway-production`，在核准主机执行 `agency-hub review-tier-delivery <预期数据库名> <投递ID> <用户ID> <资金序号>`，不接受其他参数，不加载应用 `.env`。只取一次可重复读快照，执行期 3 秒、每条语句 650ms、锁等待 60ms。成功只在标准输出显示 `readOnly`、投递号、序号、前序回执数、旧尝试次数、下次重试时间（Unix 秒）和 `evidenceSha256`。保存回执及执行版本；非零退出逐项查证，不可自动重试或删除历史记录。

仅检查 `cn-agency-d8ace7402-worker` 的普通重试，原错误必须是分层组件唯一键冲突。限资金序号 1–1200，每序号单事件，人民币 v1、两层正佣金、全实付、未退款且未分配 OPS；要求原始结算、操作、投递、前序回执、原文哈希和归属保护一致。先前正文已归档、缺证、混合资金、同序冲回、存在任务或投影时拒绝。摘要会随旧版再次领取而变化；成功只说明该次快照符合核验条件，**没有停领、锁单、授权、重投或入账功能**。不得据此发停机指令、跳过前序或开放多级财务接管。

### 分层冲突单笔恢复（国内产品、一次性，仅限发布运维）

`agency-hub recover-tier-delivery` 是原普通佣金消费者的受限入口，不是 OPS 接管开关。无菜单、HTTP 接口、定时任务、迁移、独立发件器和批量模式。普通构建没有三槽固定清单，不能执行。**不得用测试覆盖层、测试构建、只读核验摘要或仅有版本号直接操作生产账。**

1. 先在可信构建机逐槽核对真实来源、不可变镜像、版本、退款用例和回退物。调用 `scripts/domestic_commission/tier_recovery.py` 的 `refund_fleet_ldflag(repo, slots)`，`repo` 是完整可信产品 Git 库；`slots` 的 `blue`、`green`、`standby` 分别为 `(完整提交, 从正式镜像提取的 new-api 路径, 核准构建清单 SHA256)`。要求全部包含 `10ea48854`，退款生成文件及契约和该提交一致；将返回值整体作为 `go build -trimpath -ldflags` 的参数构建 `./cmd/agency-hub`，留存输入和产物摘要。清单来自独立发布验收，不能用现场自报摘要代替。不得再回退到无修复版本；若有额外退款生成者或旧版仍可能生成退款，停止。原 Hub 不支持新分层键冲回，必须另有通过验收的退款消费和提现保护路径，才能放行真实入账。
2. 满足同版本索引、外部发布互斥、上文负载与可用性门禁；核对同一主库、国内租户、旧后台唯一完整 ID 和启动身份、三网关完整 ID 与主进程、受益人、原账、资金来源和提现状态。单独审核一笔原单，执行上文只读命令。**一笔完成会让旧后台自行领取后面符合条件的单据**，必须预先核清后续顺序、兼容性及副作用。轮到该笔正常重试且核准证据仍新鲜时，才可执行一次；不可改到期时间或占用前任租约。
3. 在宿主 PID 命名空间，以受保护的主库连接 `SQL_DSN` 显式设置 `OPS_GATEWAY_ID=gateway-production`、`AGENCY_COMMISSION_OPS_TENANT=tenant_37d7eee224105e97`、`AGENCY_HUB_BACKGROUND_DISABLED=true`、`AGENCY_HUB_AUTO_MIGRATE=false`、`AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED=false`、`OPS_DISTRIBUTOR_EVENTS_ENABLED=true`、`OPS_DISTRIBUTOR_STATS_COALESCE=true`、`OPS_DISTRIBUTOR_STATE_COALESCE=true` 和本命令独用的 `AGENCY_HUB_TIER_RECOVERY=one-reviewed-delivery`。不加载 `.env`，不得把这些临时变量写入常驻服务。`agency-hub recover-tier-delivery "$approved_sha256" < "$approval_file"`，只从重定向的本机私有普通文件读取（受限目录，0600，最多 4096 字节）。文件是 `cmd/agency-hub/tier_recovery.go` 的 `tierApproval` 紧凑 JSON，UTF-8 无 BOM、无换行；字段顺序如下：
   - `scope`：`database`、`userId`、`deliveryId`、`moneySeq`、`evidenceSha256`、`approvedAt`（Unix 秒，30 秒内，摘要绑定投递原租约、尝试、原文及结算版本）。
   - `refundFix`：完整 `10ea488541f2e268270984638ea3ad911f72dbca`；`producers`：按 blue、green、standby 排列的三项，每项依次 `role`、`pid`（宿主实际进程数字）、`start`（`/proc/PID/stat` 第 22 字段字符串）、`sha256`、`revision`。现场校验进程、启动标识和实际文件哈希；更新或重启须重验。摘要防漂移，不代替审批或访问控制。
4. PostgreSQL 串行化事务，2 秒上限，语句 450ms、锁等待 60ms。依次锁原结算、原投递，复核证据，按现有租约机制领取、投影、记回执和发件，提交前核对两层流水、单次用量和三槽进程。输出投递、资金序号、原摘要、尝试次数与佣金微元。无回执、响应丢失或非零退出**先按原单查证，绝不自动重试**。查原租约、两层流水及余额、用量、日报、发件、OPS 同租户网关实际收件与投影，确认下一笔顺序；成功不是 OPS 收件或旧后台排空证明。撤回工具无需改表或常驻配置，已提交事实只能经正常核对及冲回处理。

### 原单分层冲回（国内产品、一次性，仅限发布运维）

上述单笔恢复与本节冲回均在核验和提交前复查宿主 `/proc`。零流量网关仍可轮询 `agency_hub_commands` 并领取 `funding.reverse`，不能只核对三台新程序而保留旧版候选、在途或备用。发现三台核准进程之外的 `new-api`、程序已删除、核准进程缺失或身份不清时拒绝。仅对另行核实的 `new-api model-health-worker` 专用命令按精确参数排除；不得将其列作网关、停止或转移其职责。此检查不是停领措施，不能识别改名程序、不可见 PID、其他主机或阻止复起。继续要求发布锁、完整宿主可见性、全部容器和其他退款来源核实、核准三槽及兼容退路；不满足则保留原单。禁止在容器私有 PID 空间内执行恢复命令。

仅消费上述恢复命令已经记入原聚合账的双层正佣金对应的**既存退款事件**，不生成退款，不向银行发指令，不改 OPS 财务归属。没有页面或定时入口。不得把一个层级的成功冲回当作另一层的冲回凭据。

1. 沿用上述三槽构建、互斥、原单、环境、索引、主库及负载要求。只读执行 `agency-hub review-tier-reversal <预期数据库名> <冲回投递ID> <用户ID> <原资金序号>`。投递必须是上述旧后台未持租约的 `record not found` 重试。冲回沿用原资金序号，按原账版本逐次核验，最多 32 个冲回版本。核对前序全部完成、原收入回执、原流水归属、逐次金额、最终累计和待冻结单。中间版本只证明两个层级的累计金额能来自同一递增退款额度，不能从舍入值反推出唯一的单次实退额度，仍需用原财务记录对账。
2. 独立审核本次冲回，使用新摘要、实际冲回投递号和原资金序号；临时模式改为 `AGENCY_HUB_TIER_RECOVERY=one-reviewed-reversal`。只在正常到期时执行一次 `agency-hub recover-tier-reversal "$approved_sha256" < "$approval_file"`。核验原文、版本、余额或待冻结单变化时重新审查；与收入命令不可混用。遇到同序多事件后，后续收入单笔工具仍按严格单事件前序拒绝，不可手工跳序。
3. 标准输出 `commissionMicros` 为本次冲回的负数（舍入无佣金时为零）。按投递号核对两层原收入链接、可用和冲回余额、锁定及已付金额不变、原日报和 OPS 入站/投影，不能另增一次用量。核查受影响的未付单暂停办理，已付、办理中及未知结果保留原凭证和人工核对流程。超时、回执不明或账不符时保留原件，不重放、不解冻、不向旧程序发排空信号。此路径不表示已完成后台交接或可以放开 OPS 自动接管。

### 单笔恢复的可选到期校验（国内产品，聚合发布运维）

仅适用于上述 `recover-tier-delivery` 和 `recover-tier-reversal`，无页面、定时器或新服务。仍须先满足全部三槽、原单、索引、负载、回退及外部监控条件。原格式不变；需要提前校验三份较大的网关执行文件时，在 `scope.approvedAt` 后附加 `retryAt`（原只读回执的 Unix 秒整数），重新核准文件摘要。不得预测回执、用本机当前时间替代原重试时间或修改数据库到期时间。

核准时距原重试时间须为 0–3 秒。命令先核验三进程文件，若未到期在连接数据库之前等待；过期、进程启动身份或实际运行文件改变时拒绝。只在目标秒发起一次恢复，按原 PG 事务核实到期、未占用、证据和原重试秒；不预占租约，不持事务等待，不跟随新重试。提交前再次校验进程和执行文件身份。失败或输出丢失时先核对原单，禁止自动重试。原后台仍可能先领取；此选项不能作为旧程序已停领、已交接、可批量处理或可启用全站接管的证明。

### 同机 Agency Hub 完整后台交接

只适用于已验证支持 `AGENCY_HUB_HANDOFF_DIR` 的国内产品 Linux Hub。此配置是同机互斥和排空手段，不授权开单或切流。不能用它给不识别该协议的旧进程补发回执；旧进程未能证明排空时保留原执行者及兼容消费者。**禁止向未配置或不支持该协议的进程发送 SIGUSR1。**

1. 先核对正式提交、镜像和两个二进制哈希、国内源库、网关、所有相关容器和宿主桥接。无流量预检用 `AGENCY_HUB_BACKGROUND_DISABLED=true`，关闭自动迁移和首笔准入；旧后台仍正常工作。检查新旧队列、重试、死信、在途和历史对账失败基线，不能重置、重投或将旧错误计为成功。
2. 完整后台显式指定唯一 `AGENCY_HUB_INSTANCE_ID`，`OPS_GATEWAY_ID=gateway-production`，启用事实投影、保持未选佣金和分销发件配置。`AGENCY_HUB_HANDOFF_DIR` 为只读绑定的同一受保护本地目录，宿主预建目录 0750、`worker.lock` 和 `owner` 普通文件 0640，属主为发布管理员，容器仅可读。各实例必须验证同一设备与 inode，禁止更换、删除锁文件或复制到另一台主机。`owner` 精确一行 `v1 gateway-production <实例标识>` 加 LF；仅在发布锁内原子替换。标记只在启动时校验，改文件不会让运行中实例自动交接。缺少目录配置属于旧模式，不能计作通过；配置错误、旧锁未释放、佣金归属保护触发器缺失或已配置的发件服务启动失败均应阻止启用。
3. 对照完整容器 ID、启动时间、PID、启动日志 `agency worker started instance=... run=...` 确认版本与本次运行，核实已禁止旧容器自动拉起。仅对已支持该协议且持锁的实例请求 `SIGUSR1`。必须按本次运行编号顺序看到 `agency worker drain requested`、`agency worker drained`，复核进程未重启。后台不再领取后继单，等待在途投递、佣金、分销回执、授信邮件、导出、开通和对账返回；HTTP 与锁继续保留。检查失败、超时、桥接子进程、发送状态、外部副作用及剩余租约；排空日志只证明本进程循环已结束，不证明业务处理成功。缺证时不得强停或并启完整后台。
4. 核实无客户流量和在途、桥接已自然交接后才按授权正常结束原进程，核实退出、无残留进程及释放锁。启动已验收的下一任并确认新的运行编号、真实普通事件回执，核对宿主桥接完整 ID、哈希及实际下发/夜间复核/巡检结果。回退也按同一顺序，不能仅切 HTTP、恢复旧配置或取消已归属单的兼容处理。
5. 首笔按批准的专用身份和冻结映射核验：原单与退款的投递 `status=done`、`lease_owner` 属于对应受验的完整后台、`lease_token` 非零、`lease_until=0`，来源回执与原事件哈希一致；原计划、唯一归属、退款关联和 OPS 精确租户/网关/原单/版本、税后金额与提现占用一一核对，旧佣金流水与旧佣金任务均不得有该组事件。未关账不得试提，未知付款先按原单人工查证，严禁以真实转账做验证。独立消费者抢到该单时不能计作完整 Hub 通过；缺任何生产证据不退役。

### 已更新程序但沿用无锁配置的国内后台

Linux `serve` 仅在国内 `OPS_GATEWAY_ID=gateway-production`、显式 `AGENCY_HUB_INSTANCE_ID` 与实例一致、后台启用且未设置交接目录时，提供单向停领。核准完整 ID、实际可执行文件、PID、启动时间和本次同号 `agency worker drain-only ready` 与 `agency worker started` 两条日志后，才可在上述交接前提下对本次运行请求 `SIGUSR1`。等同号 `drain requested`、`drained`，确认在途结果、HTTP 和桥接职责。该进程不能再次接令，重启后是全新运行并可能自动领单，必须独立防复起。它没有取得任何交接锁，不能以此授权后继并行。正式候选仍使用带锁配置。

**禁止给未声明该能力的无锁旧进程发信号。** 例如 `d8ace7402` 不能通过更新仓库、改环境变量或把镜像放到宿主获得此能力。不能用重启未排空的旧后台来安装停领协议。

交接程序调用 [hub_drain.drain](../../scripts/domestic_commission/hub_drain.py)，Linux Python 3.11+，仅限已重建的无锁国内专用 worker。始终持有发布互斥锁，核准独立的构建摘要、Docker `--init`、容器完整 ID、启动时间与两个 PID。先防止自动拉起并确认没有其他启动来源，`LegacyHubRun.check` 要求重启策略为 `no`。`inspect(name)` 读实时 Docker 状态；`logs(run)` 只返回本次启动的完整原始标准输出，不能汇总其他代次或截尾；`guard(run)` 须持续核实流量、四项桥接、恢复能力、互斥、资源和 API 状态，全部满足才返回 `True`。先只读取证，缺声明、运行号不符、桥接仍在执行等情况保留旧服务。

核准后才可 `request=True`，指定所有发布进程共用的固定本地持久 `journal`（绝对路径，root 0700，父目录 root 所有且组和其他用户不可写，禁止软链接及临时目录）。工具先为本次容器与运行号独占写入意向并同步文件及目录，再次检查后只向 Hub 的 pidfd 发一次请求。意向存在、超时、进程漂移、日志丢失或异常退出，**只能按相同运行号只读核对**，不得删意向、改目录或重发。`loopsDrained=true` 仅表示该运行的后台循环已返回；仍须独立核实原事件回执、外部未决、在途请求、四项桥接和 PostgreSQL 退出。`successorAuthorized` 始终为假。未决时不可重启、复原自动拉起策略或给第二实例发放执行权。

### 国内首次交接：同一 Hub 先验收桥接，再受控启用完整后台

仅供原完整后台没有排空协议、国内没有授信合同和账单、已确认无未决任务且有人值守的首次交接。此模式解决先验收后重建导致桥接 ID 改变的问题，**不具备停止旧进程或阻止旧进程复起的能力**。授权文件和信号仍须外部发布锁串行控制；不能读取到空队列就发授权。原执行者不支持新锁时，必须另有真实的停止领取、排空、无外部副作用、不会再启动及进程已退出的证据。条件不齐，保留原健康服务，候选不得激活。

1. 用同一正式提交的 Hub 和桥接，按 OPS 仓库绑定规范及索引门禁准备零流量候选。仅 `serve` 配置 `AGENCY_HUB_STANDBY_HANDOFF_DIR` 指向上节同一设备、同一 `worker.lock` 的只读目录。必须显式 `AGENCY_HUB_BACKGROUND_DISABLED=true`（旧版也不自动启动）、`AGENCY_HUB_AUTO_MIGRATE=false`、`AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED=false`、`OPS_GATEWAY_ID=gateway-production`，唯一实例名，事实投影开启。不得同时设置普通或选单交接目录、前任恢复标识。核对原计佣、开通、发件、导出共享卷、对账周期及只读 `AGENCY_HUB_RECONCILE_MOUNTS`、内网、数据库、证书与原职责相符；保留旧处理者。此配置只禁止自动领单，HTTP 保持原权限，不能接入客户流量或执行测试写入。
2. 核对完整容器 ID、镜像、启动时间、PID、`agency full-once armed instance="..." run=...`、`/agency/readyz`，从真实 OPS 侧核验安装路径、桥接哈希、源库、权限及一页只读预览。交接宿主管理、巡检和夜间复核并核验新进程与实际回执，未齐不得退旧。确认原选单消费者也已受控交出职责，不能与完整后台并跑。禁止向未确认本次运行号的进程发信号。
3. **仅全部前置条件已满足并获准后**，原子写 `owner` 一行 `v3 gateway-production full-once <实例名> <本次run>` 加 LF。复核同一进程后发送一次 `SIGUSR2`，等待同次 `agency full-once started`。旧 v1、选单 v2、其他进程或其他运行号均不授权。持锁限时只读复查整机负载、受影响盘、授信、普通和选单投递、佣金、开通、导出、分销发件与特权指令，再核对授权和锁文件。任一条件不符、锁忙、校验失败均不领取，保留 HTTP；不循环发信号，核实失败原因和旧职责能否恢复，重新验收新运行号。待处理、尚未领取的普通投递继续按原规则处理。正常启动后核验实际回执及唯一处理者，网页可读不代表领取成功。
4. `SIGUSR1` 在未启动时仅解除待命；已启动后须见同次 `drain requested`、`drained`，核实真实业务回执、无未决外部副作用、锁释放和在途完成。排空后 HTTP、桥接仍可用，不能再次激活同一次运行。重启后原授权无效，禁止无人值守长期依赖一次性授权。完成首次迁移后用上节常规持锁完整后台交接，重新核实绑定和回退。冲突、死信及结果不明原件保持原状，不自动恢复旧租约、重放 POST 或停写客户请求。

首次交接的 `full-once` 进程在原账保护、分销发件配置和表结构检查之后、启动发送器和其他后台之前，再核实负载、队列、授权文件、锁和待处理信号。出现 `preflight refused` 或 `readiness refused` 时本次运行不再接令。该检查只负责否决，不能阻止未受控的旧程序在检查后领单。发布锁要保持到同次启动或拒绝回执；最后核验之后的撤回应按在运行实例的排空流程处理，不能只改文件。

- `full-once` 接令要求 `OPS_DISTRIBUTOR_EVENTS_ENABLED=true`（精确小写）。漏配时拒绝整个首次交接，避免原单处理完成却没有登记分销事件。事先核对发件目标、合并配置及凭据；拒绝后 HTTP 仍在线，须重新验收新运行号，不能靠重发信号接班。
- 旧版 `docker --init` 的容器 PID 是 `docker-init`，另有实际 `agency-hub` 子进程。仅在宿主 Linux、Python 3.11+、私有 PID 命名空间、发布锁内使用 `scripts/domestic_commission/integrated.py` 的 `with observe_legacy_exit(run, inspect_name) as verify:`。`run` 为独立核准的 `LegacyHubRun`（容器名与实例名相同、完整 ID、镜像 ID、原始 StartedAt、重启次数、宿主两个 PID、两个可执行文件 SHA-256）。`inspect_name` 必须每次按原名实时读取本机 Docker inspect 单条记录，不得传缓存。另核实真实进程树、cgroup、运行及持久启动源、自动重建已排除、无其他领取者；Docker 重启策略须已为 `no`。在旧进程仍活着时进入上下文，绑定两个 pidfd，保持到核验结束。不得把检查通过作为通知旧进程退出的依据。
- **退出前新增必做步骤**：`docker exec` 启动的桥接不一定是 `docker-init` 的子进程。先交接所有桥接调用方并核对最后一次请求和回执，确保旧目标不会再接到命令。另行证明安全停领、排空且获准正常退出后，紧邻退出操作，在上述上下文内调用 `verify.before_exit()`。进入观察和最终复查均从宿主核对 `ExecIDs`（必须有该字段且为空）、容器私有 `/proc` 只剩已核准的 init 和 Hub 两个进程；不在旧容器内运行检查命令。有额外进程或信息不完整，保留原服务，等待命令自然完成并重新核实。禁止跳过复查、强行结束桥接或拿两次采样代替外部停领。
- 退出后在同一上下文内调用 `verify()` 并核对原运行仍为退出状态。复查重建来源及全量进程，核实没有遗留租约、未决外发或桥接子进程。缺证、重启、PID/镜像漂移、异常退出或观察中断均不交权。`physicalExitOnly` 只证明观察到两个进程实际退出，不证明已安全排空、整个期间策略不曾改变或以后不会拉起。工具不操作 Docker、不发信号、不写 owner。

#### 退出前的 Docker 自动复起保护（可选，国内旧 Hub）

`observe_legacy_exit` 默认仍只读且要求策略事先为 `no`。只在已满足独立停领、在途完成、桥接交接、无外部重建和可回退的有人值守窗口内，允许针对原策略为 `unless-stopped` 的旧 Hub 传入 `restart_guard=LegacyRestartGuard(update_policy, still_sole_owner)`。必须同时提供上文的真实 PostgreSQL 观察器；两项宿主适配缺一不可。不要在等待资金、候选验证或等待排空期间提前禁用故障自恢复。此保护**不能停止领取**，也不阻止手工启动、其他编排器或同名重建。

- 适配器由持发布锁的宿主传入。`update_policy(完整ID, 策略)` 只能按完整容器 ID 同步改变该 Hub 的重启策略，禁止按名称操作、替换容器、重启或停止服务；`still_sole_owner(run)` 必须在重新核实本次身份、发布互斥、启动源、旧服务唯一负责、尚未发起退出及候选未交权后返回 `True`，不能用常量或空队列代替。Docker 不提供进程代次比较交换，无法独占操作时不要使用。
- 进入前固定 init 和 Hub 的原始 PID、可执行文件、命名空间、运行号和原策略，再请求 `no` 并复读。尚未成功执行 `verify.before_exit()` 就取消，包括策略写入响应丢失，只在仍为同一次运行且独占复核通过时恢复 `unless-stopped` 并复读。身份不匹配或回读失败时停止交接，人工核对原容器实际状态，不重试启动。
- `verify.before_exit()` 成功后可能已发出退出指令。即使还看到旧 PID，也不能推断取消成功。此后未获得 `verify()` 的退出证据时明确报错，不自动恢复原策略。已证实正常退出则保持 `no`。单独保存原策略、变更和复读回执；宿主工具被中断也须人工重查。不得靠退出观察结果授予新业务权限。

#### 国内 PostgreSQL 直连的旧版 Hub：退出与回退

宿主进程退出后，数据库仍可能在等锁或继续执行语句。**交接必须另见 `postgresExitObserved=true`**；仅有进程退出结果不合格。仅适用于 Linux 小端、专属 IPv4、无代理直连同一台主库。先核实旧容器网络独占、真实数据库端点、无其他接入路径和启动源。`hub_ips` 列出旧容器所有网络的已核准地址，包括没有当前连接的网络。检查时以实时 Docker 清单复核。不适用时保留原服务，另行验证，不能按共享数据库账号判断或踢连接。

```python
from legacy_postgres import PostgresExit

db = PostgresExit(query, sources=hub_ips, server=pg_ip, port=pg_port, database=pg_db)
with observe_legacy_exit(run, inspect_name, postgres=db) as verify:
    # 必须已经独立证明停止领取、在途结束、无自动复起且具备回退条件。
    verify.before_exit()
    # 仅观察另外获准的正常退出；工具自身不执行退出操作。
    proof = verify()
```

- 每次 `query(sql)` 必须从旧容器外直连原主库，使用独立新连接、短超时、只读事务、可信 `search_path=pg_catalog`，只返回这一列 JSON 文本；须具备完整活动视图与 `pg_control_system()` 的读取权限。不能复用连接池、缓存或在缺权限时返回空结果。每个进程观察新建一个 `PostgresExit`。
- 退出前核对宿主进程的 PostgreSQL 套接字、来源、端口、数据库和空闲状态。退出后复核同一集群、主库启动时间和库标识，同时排除原后端 PID 与原地址的任何残留或新连接。拒绝时不启动后继；保留原件，等待自然完成并复核原账和实际回执。该检查无法阻止最后一次采样后又产生工作，不能充当停领手段。不得在生产用触发器阻塞旧任务、断库或锁表模拟交接。
- **不要将 `d8ace7402` 当作延后计佣的兼容后台回退版本**。本地两单各 200 微元，其中一单先投影后计佣，该版流水与余额 400、两端日报却均为 200。仅核对两端日报相等会漏检。按事件逐笔核实流水、余额及同口径日报，等过合并窗口核实 OPS 最新修订。仅允许已验收的兼容后台按新运行号恢复，原单仍须可查。页面回退不得顺带恢复旧版后台。

- 在发布锁内复用 `scripts/domestic_commission/integrated.py` 的 `check_bridge_receipts` 做只读交叉检查。四个键为 `deliver`、`review`、`project`、`binding-watch`。按每个生效单元独立取清单、实际可执行文件及检查器，另核对常驻进程的 `/proc`，逐个用所对应的 OPS 检查器新生成回执。巡检必须检查实际运行的管理下发进程；两者用同一管理程序，复核与投影则可以是不同版本。禁止用同一份 workerRevision、旧部署目录、同一回执或相同二进制替代四份核查。
- 国内交接用 OPS `scripts/release/check_agency_worker_binding.py --handoff-role <角色>`，按该仓库 `scripts/agency_worker_binding/README.md` 另存四份回执。只有 `binding-watch` 必须同时传 `--service ops-agency-deliver.service`；其余三项检查核准的单元环境。常规检查回执、缺少角色的旧回执、同程序的另一次配置检查均不能代替巡检。保留原启动检查和定时巡检。
- 交接前在发布锁内用产品 OPS `scripts/release/check_agency_worker_binding.py` 的 `domestic_bridge_profile` 读取在服原 Hub，独立保留返回的摘要 `original_profile`。不能用候选或回执反推原值。四份回执均须带同一 `bridgeProfileSha256` 和布尔值 `previewOnly=false`。旧格式、只读预演目标及提现配置漂移均拒绝；检查动作本身仍是 `mode=read-only`，不能据此推断写入成功。发布运维将返回的摘要及核对数量与 OPS `verify_runtime`、实际业务回执一起留存。
- 在同一宿主调用 `check_bridge_receipts(container_id, bridge_hash, workers, paths, started=started, checked=checked, inspect_hub=inspect_hub, original_profile=original_profile)`。`inspect_hub(完整ID)` 每次从本机 Docker 实时读取并返回唯一容器对象，不能用缓存。验收前后核实容器本次 `StartedAt`、PID 及实际管理下发的 systemd 运行编号和 PID；有重启、待重载、过期、缺失或混用即停止交接，复核现场后重新取证。只执行一次检查，不自动切换职责。
- 输入为核准的候选完整 ID、桥接 SHA-256、各角色事先核准的程序 SHA-256 字典，以及各角色对应的回执绝对路径字典。从受保护的发布目录读取 root 所有、0600 的普通文件，拒绝链接和读取中变动。`started` 取本次发布核验起点与当前容器启动时刻较晚者，`checked` 为本轮核验截止时刻，均含时区。核实前后容器、PID、进程运行号、清单和回执来源不变。旧进程退出、索引、单写、停领排空和真实业务处理必须单独验收；检查只读取回执，不生成回执、不操作服务或授权。
- 同时核对 `agency_hub_reconciliation_runs` 中所有 `running` 的 `daily`、旧版 `scheduled` 全量核对，以及 `agency_hub_worker_leases` 中持有者非空、未过期的 `agency-current-reconciliation-v1`。未完成日结或在用的分页租约直接否决。没有在用租约、仅保留可续扫的 `scheduled-pages-v1-` 进度或页间退避，不当作旧版全量核对。
- `AGENCY_HUB_REVIEWED_LEGACY_RUNS` 默认留空。有历史全量核对遗留时，先以旧容器完整 ID、启动时刻、旧进程和库内活动核实每条确实早于当前旧进程且已无执行者，逐条留存核对依据。仅本次待命容器可显式列出已核记录，按 ID 升序，以英文逗号分隔 `id:started_at_ms:scheduled-YYYYMMDDhhmm`，最多 32 条。不允许自动采纳现场列表、使用时间范围、通配或把本次新出现的运行加进去。遗漏、多出、改键、改时间或完成任一记录都须重新核查；不改写原记录、不以此证明旧后台已退出。

### 保留现有独立选单服务时，只交接普通后台（国内 Linux Hub）

只用于国内首次交接的过渡期。原独立 `consume-domestic-commission` 继续处理已经归属 OPS 的原单与退款；新版 Hub 处理普通投递、原有未选单计佣及延后任务、开通、导出、日结、分销发件和分批定时对账。**仍须先按上节证明旧完整后台已安全停领、排空、退出且不会复起**。不能与旧完整后台、v1、v2 或 v3 并启，不另起服务。此配置不开放财务接管或自动选单。

1. 沿用首次交接的所有准备、发布锁、负载、桥接和退出检查，但保留且仅保留已核实的一个独立选单消费者。核实它的进程身份、国内源库、事实投影、旧计佣关闭、`OPS_DISTRIBUTOR_EVENTS_ENABLED=true` 及两项快照合并配置。独立服务不受目录锁约束；无法确认唯一执行者、已有未决领取或选单缺少事件登记时不得交接。
2. 待命 Hub 使用 `AGENCY_HUB_STANDBY_HANDOFF_DIR`，另显式指定 `AGENCY_HUB_STANDBY_SCOPE=ordinary-only`，原普通计佣必须开启。确认镜像支持 v4，核对 `agency ordinary-only armed`、实例和运行号。沿用首次交接的授权与排空流程，唯一有效的 `owner` 是 `v4 gateway-production ordinary-only <实例名> <本次run>` 加 LF。省略 scope 是 v3，**不是**保留原独立消费者；旧程序可能忽略新环境变量。不要给普通候选写 v3 标记。误授权、拒绝或排空后必须用新的运行号重新验收。
3. 必须核对同次 `agency ordinary-only started`、真实普通事件及延后佣金与日报、分批进度和 OPS 收件摘要。普通后台不得领取或恢复任何 `commission_*`，同客户后续资金序列等待前序；核实选中原单和退款只由原独立消费者完成、没有旧佣金流水或任务。没有真实选单不能算完成首笔。检查服务失败、停滞或无回执时停止放量，禁止通过改租约、重放或再开执行者恢复。
4. 回退按 `SIGUSR1`、同次 `drain requested` 和 `drained`、锁释放及业务凭据逐项复查，再交给经验证的兼容 v4，原独立消费者保持唯一。存在延后佣金时不可退到 `d8ace7402`（可能漏计日报）。以后转为完整后台，仍须先满足独立消费者退役条件，并分别证明普通后台与独立消费者已安全交出职责，再验收完整后台的实际回执。一次性模式重启不自动重新领取，需要值守。

### 交接锁被替换时的处置（国内 Linux Hub）

- v1 完整后台、v2 选单、v3 首迁和 v4 普通后台在同一宿主、同一只读挂载上，依次对**交接目录本身**及 `worker.lock` 取得非阻塞排他锁。两把锁都要保留到在途任务完成。发布流程的串行锁必须另用文件，不能占用交接目录锁。四个角色的授权各自独立；禁止重建目录或锁文件，只有 `owner` 可按规定原子替换。
- v2/v3/v4 在 `armed` 前固定目录和文件身份。`not armed` 表示控制目录或文件无法校验；HTTP 仍可用，此次运行不能接班。待命后取得的锁若与原件不符，记录 `lock identity changed`，解除待命，保留现有执行者，不得重复发信号。核准每台候选容器内外的目录和文件设备号、inode、只读挂载及最新运行号后重新验收。检查实际执行者及持锁情况，不用健康检查或 `owner` 内容代替。
- 目录锁只能约束使用同一目录的新版进程。兼容旧版仍依赖同一个文件；若旧版取得文件锁后原件丢失，**重建后才启动的候选无法还原旧锁身份**。不同挂载、跨主机、旧版不认交接协议或独立消费者也不受目录锁保护。遇到这些情况不得授权第二个执行者；仍须按原流程单独核验停领、排空、无复起、业务回执及回退。

### 国内完整 Hub：前任遗留的独立佣金任务

- `agency_hub_commission_jobs` 与 `agency_hub_event_deliveries` 是不同的任务。即使进程正常退出、普通队列没有积压，也要按原实例、原任务 ID、事件、lease_token、lease_until 核对佣金任务。旧 `d8ace7402` 的失败路径不核对令牌；**租约过期不等于前任已退出**。不能并启新旧完整后台，不能向旧版发排空信号。没有在途或已核实可恢复、前任已安全退出、不会自动复起、外部副作用及桥接已核实才允许后继者开始处理。不能凭此功能认定交接成功。
- 默认关闭。仅在国内已持同机锁的完整 Hub、原佣金处理已启用、前任有确需恢复的任务时，显式设置 `AGENCY_HUB_PREVIOUS_COMMISSION_OWNER` 为已核准的前任唯一实例标识。禁止复用本机新槽名、通配或打开原来关闭的计佣。状态槽、选单服务、未配置交接锁的后台均不运行此恢复。它只读取指定前任已过期的 claimed，单次最多 1 条、2 秒，空批或失败后至少等 1 分钟。不覆盖其他领取者，不重发原请求，不重置租约和死信。交接完成后下次发布移除前任配置。
- 仅接受可核验的单层人民币原结算或对应冲回，原始单一事件、已完成的普通投递、事实回执、原文、操作、原账与哈希须一致；已归 OPS、已存在旧佣金、证据不足或不支持的单保留原状复核。按日志 `agency commission recovered job=` 或 `agency commission recovery blocked` 核对原任务和事件。成功后复查新实例名、令牌递增、任务及来源 done、租约清零、佣金流水和余额、日调用和额度没有重复、退款冲回一致、OPS 未重复计佣。任何待核对项都不得算通过。不重放财务 POST、补造原件或把未知付款视作未付。

### 国内完整 Hub 的定时对账交接

- 只在国内完整后台（`OPS_GATEWAY_ID=gateway-production`）执行分批定时对账，不从状态槽、选单消费者、网关或 OPS 再启动一份。核实监控可见整机 `/proc/stat`，用 `AGENCY_HUB_RECONCILE_MOUNTS` 传入与受影响宿主机文件系统一一核对过的容器内绝对路径（Linux 用冒号分隔，如 `/checks/os:/checks/data`）。只读挂载相应盘上的空目录，核对设备和可用字节；不要挂载数据库内容。遗漏挂载、实际采样失败、整机 CPU 达 75% 或任一盘达 90% 均不得开始新页；页内采样触及 85% CPU 或 90% 磁盘只取消该可选页。外部发布巡检与异常告警仍必须保留，不能只看容器 CPU。
- 复用本区域主库 `agency_hub_worker_leases` 的独立 `agency-current-reconciliation-v1` 行（本租约使用 Unix 毫秒），核实后台角色具有查询、插入及更新权限，确认原有主键、对账运行表和异常去重约束。每页最多 100 条、5 秒，页间至少休息 1 秒；新周期遵循原 `AGENCY_HUB_RECONCILE_INTERVAL_SECONDS`。进程重启、交接或故障后仅从同一 `scheduled-pages-v1-` 运行记录的已提交页继续。确认 `summary_json` 中的 `pages`、各来源 `after/through`、`updated_ms` 实际推进；连续停滞时检查监控、数据库和异常写入，不能重置进度或手改 completed。
- 读取或提交页超时看 `deadline stage=read|publish`、`source`、`after` 和 `limit/next_limit`。原进程仅将该来源的下一页上限折半（最低 1），仍退避 30 秒，重新检查负载、取得租约并读库确认上次实际提交位置。单页在 1 秒内成功提交后该来源上限翻倍，最多 100。页大小只在进程内保留，换槽不继承。单条仍超时、进度不动须核实该来源与锁等待，不能跳过；提交结果未知以数据库实际进度为准，禁止补写。负载取消、排空及丢失租约不触发缩页。
- 只有本轮全部来源达到固定上界才可记为 completed。这是各页当前证据，不是历史时点日结或银行对账。旧版的未完记录和错误保持原样。禁止把旧全量调度与新版完整后台并启；旧程序不遵守新租约。回退保留原页进度，核实交接和历史凭据，不能按健康状态直接停旧后台。
- 国内每日核对沿用上海时间 02:30 和上一自然日截止点。启动补核或到点后在原 Hub 内单独执行，登记读写限时 2 分钟，已开始的核对也要等到结束才算后台排空。同日换槽先核实原 `daily-YYYYMMDD` 的类型与截止时间，保留原结果。缺少历史快照时仍为失败，不得拿分页结果替代；记录缺失、冲突、未完成或超时要复查，排空不等于日结成功。发布前分开验证慢页读取和每日登记等待时的真实普通投递、单笔入账、原任务续页及同日换槽；不得在生产锁表模拟故障。

### 旧 Hub 首迁时仅将已归属投递交给现有状态槽

`d8ace7402` 的完整后台不支持排空；正常退出只等待 HTTP。若无法证明其全部在途已结束，保留原完整后台、桥接和回退能力。下列**可选过渡方案**只替换已归属投递的执行位置，不是完整后台迁移证明，不放宽上面的独立服务退役条件。仅适用于已核实旧完整后台只认普通状态的国内单机环境。不要把它与已经能领 `commission_*` 的完整后台或无锁独立消费者同时投入工作。

`selected-only` 必须保留 `OPS_DISTRIBUTOR_EVENTS_ENABLED=true`（精确小写）。分销用量和日报由处理原单的进程在同一事务登记，原完整后台只负责发送，无法补出未登记的事件。交接前和回退前逐一核对新旧进程的实际开关及原有统计合并配置；缺项时保留原执行者，不能只检查发送端。交接后按原事件核对分销用量、跨过合并窗口的日报、待发标记与 OPS 精确租户和网关回执。不得为验收关闭合并或重放财务请求。

`selected-only` 取得锁后先检查上述事件开关、原账保护，再检查是否有 `commission_claimed`，最后复核同一把锁、v2 负责人及本次运行号和待处理信号。原选单即使租约已过期也必须先核对，由原有执行路径处理完毕，不能直接改状态。普通 `claimed` 仍由原完整后台处理。已取锁后的 `preflight refused` 或 `readiness refused` 使本次运行停止接令，HTTP 保持服务；查清原因后重新验收新运行号。启动前的检查不能约束其他不认锁的程序，启动后仍须按排空流程交接。旧完整后台的导出临时文件与过期交付密文清理也不依赖选单锁，不能根据队列不变推断已停领。

1. 核实版本、国内租户/网关及共享主库，保留现有 `agency-hub serve` 蓝绿状态槽、原有页面与旧单权限。必须显式设置 `AGENCY_HUB_BACKGROUND_DISABLED=true`、`AGENCY_HUB_AUTO_MIGRATE=false`、`AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED=false`、`OPS_GATEWAY_ID=gateway-production`、唯一 `AGENCY_HUB_INSTANCE_ID`，保持事实投影开启。仅增量配置 `AGENCY_HUB_SELECTED_HANDOFF_DIR`（绝对路径；与 `AGENCY_HUB_HANDOFF_DIR` 互斥），只读挂载上面相同的区域目录与同一 `worker.lock` 设备/inode。默认不设置；不得另起容器、命令或常驻进程。旧程序回退仍必须保持完整后台关闭。
2. 正常蓝绿门禁外还要确认真实 GET `/agency/readyz`、完整 ID、版本、启动时间、PID 与同次 `agency selected-only armed instance="..." run=...`。armed 只表示可接令，打开页面、改 owner、重启都不会自动领取。**禁止向任何旧版、完整后台、未确认 armed 或 PID 已变的进程发送下述信号**。不改变普通任务、分销发件、邮件、导出、开通、定时对账和管理桥接的原执行者。
3. 仅在获准且已独立确认原选单处理者自然交出职责、无在途及未知结果、无自动拉起风险后，持发布锁原子写入 `owner`：`v2 gateway-production selected-only <实例标识> <本次run>` 加 LF。两种角色标记不可混用。只向核准的状态槽发一次 `SIGUSR2`，核对同次 `agency selected-only started`、持锁者、逐笔投递状态及原始摘要。锁忙、标记不匹配或归属表保护检查失败时保留 HTTP，不自动重试启用；禁止仅凭进程存活判定成功。轮询错误有独立日志，暂停放量并核实业务进度。
4. 交出职责用 `SIGUSR1`。必须先后看到同次 `agency selected-only drain requested` 和 `agency selected-only drained` 并复查锁释放、无旧租约、在途交易成功、原单结果可查。仅 armed 时收到排空命令只产生 `disarmed`，不是处理回执。已排空进程继续服务 HTTP，但不能再次激活。切换或回退须显式核准另一受验进程的新运行号；若回到原独立消费者，先核实两状态槽都不再领取，且无遗留授权。重启会产生新运行号，原授权失效，必须有值守并监测实际队列，不能无人值守接管。未完成交接保留原健康处理路径，不重发请求或改旧账。

#### 独立选单消费者的 systemd 交接与回退

仅适用于原 `domestic-commission-selected.service`（单一国内 `consume-domestic-commission`，不是旧完整 Hub）。以下是有人值守的交接步骤，不随安装自动执行。仅在原单、退款、提现唯一归属和回退能力等生产验收满足、已获交接授权时执行。首次验收前仍保留原消费者；不能在现有消费者可领取时启用状态槽。

1. 持有发布锁，确认已有健康回退、同区域主库、原单可查、四项桥接正常、两状态槽完整后台关闭且新运行号已验收。核实 unit、可执行文件哈希、真实命令、进程环境和唯一实例，排除其他启动源。记录宿主启动 ID、原 PID、InvocationID、进程身份及原始 `systemctl show`。原件需为 enabled、active/running、on-failure、无额外 drop-in、无在排作业和自动重启记录。未决结果先核清，不暂停客户请求。
2. `scripts/domestic_commission/selected-handoff.conf.template` 只供该单元使用，按 LF 原字节原子发布至 `/etc/systemd/system/domestic-commission-selected.service.d/91-commission-handoff.conf`（root 所有、目录 0755、文件 0644、无链接；拒绝覆盖）。路径是条件的一部分，不能改名或只放 `/run`。先确认目标 systemd 支持 `ExecCondition`，且 `/usr/bin/false` 为受信任的系统程序。`Restart=no` 阻止后续故障重启，文件条件拦截新启动；**重载前已排队的重启可能绕过文件条件**，因此还要用 `ExecCondition=/usr/bin/false` 在执行程序前再次拦截。三者都不会排空运行中的进程。单元重载涉及宿主管理器，先确认无并发发布和其他待加载变更。重载后确认原进程、调用编号、启动时间和状态时间未变，验证唯一覆盖文件、实际加载的 `ExecCondition` 和 `Restart=no`。出现 `auto-restart`、`exec-condition` 或重启计数增长说明交接异常，即使没有运行进程也不能交权。
3. 按原单核对、排空后，只有原消费者支持正常退出，且能证明没有在途和未知结果，才可单独正常停止。等待该次调用成功结束、原进程确已退出、控制组和同命令进程为空。不要强杀、重放或手动解除租约。用同一宿主启动周期内的原始、加载后、停止后三份 `systemctl show` 字符串字典调用 `integrated.check_selected_handoff(original, guarded, stopped, invocation=原调用编号, pid=原整型PID, hold=现场文件字节)`。保留全部空字段，含 `Job`、`TriggeredBy`、`DropInPaths`。正常退出后可能保留原 InvocationID，确认与原件一致；重启、失败、来源不明或记录丢失均须重新核准。`systemdExitOnly` 仅核对服务管理器，不证明任务完成。另核对未决状态、原租约与哈希、两端回执及防复起配置仍有效，全部通过后才按上节交权。生产禁止用尝试启动第二个消费者来验证保护。
4. 回退先让新槽真实排空、其他候选解除待命，核实原单成功、旧授权撤销、锁释放、无未决投递。复查原文件及持久配置，仅撤本次相同内容的覆盖文件并重载；确认原 unit、on-failure 和唯一启动源后，按授权恢复原消费者，核实新调用编号及真实处理回执。不能并行启动两条路径。未交接前若保护步骤失败，同样先排除新槽领取，及时恢复原启动策略。保留旧单、快照和回退材料。

**回退验收记录**：从步骤 1 开始在同一宿主的发布锁内用 `integrated.observe_selected_unit()` 分别留存原运行、保护重载后、退出后、撤销保护前、恢复运行、恢复复查六份独立读数。只采集指定单元状态、宿主启动编号和单调时钟，不导出环境变量。最后两次至少相隔 4 秒（当前消费者两个轮询周期）；期间另核对原进程已退出、新进程的可执行文件、命令、数据库、网关及唯一性。若进程更换、跨宿主重启、采样缺失或时序不符，保留现场并重新核准，不拼接旧读数。仅在允许回退并已执行后验收：

```python
receipt = integrated.check_selected_recovery(
    original, guarded, stopped, before, restored, confirmed,
    invocation=reviewed_invocation, pid=reviewed_pid, hold=verified_hold_bytes,
    boot_id=reviewed_boot_id,
)
```

`systemdRecoveryOnly` 只证明所采集的状态符合本次退出和恢复流程，不授权启停或交权。按原事件号复核已办单的处理人、租约令牌、尝试次数、状态和原文哈希未变；对回退后新到的退款另核对实际处理人、原单冲回、OPS 回执和唯一可提现占用。不得用生产试发退款或重复 POST 代替核对。

### 国内产品首笔聊天原单的资金分项

- 普通聊天在 `AGENCY_COMPONENT_BILLING_ENABLED=false` 且没有显式分项时原本产生 v1；数据库归属触发器只认 v2。**事前计划不是归属回执**。旧实例能处理已带分项的业务，不代表它会为普通聊天补分项。不得在旧生产者仍有可能结算首笔时登记该单，不全站开启组件计费。
- 仅在已验收的国内 Gateway 生产者上按批准的单一范围设置 `AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE=<代理商ID>:<客户ID>:<Token内部ID>`（正整数十进制，无空白，默认空，无通配）。预检核对启动环境精确值、源库和角色权限、冻结绑定、实际资金、Token 限制及原账查询；蓝绿和可承接该笔的回退实例均须兼容。该值不含密钥，不是选择用户全部订单的开关。其他网关、未匹配身份及默认关闭时不查计划。
- `AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED=true` 仅用于受保护的单次登记命令。只对已预扣、未结算且经复核的准确原单预检再登记，核对租户、分销商、版本、证据哈希和时间窗。命令若晚于结算，不追认、不重发付费请求。关闭新登记不改变在途范围。仅普通 `/v1/chat/completions`（无查询串）、单层人民币、正价差、全部为可计佣模型费用且窗口内的成功结算可复用默认单项分摊；冻结异步任务、已有显式分项及未选业务沿用原路径。不要用赠送额度作为实付证明。
- 结算时锁定原 journal 后读取准确计划。归属仍由原 outbox 事务核对 v2、实际正佣金、事件时间和数据库时间等条件后产生。逐一核对已提交的计划、原单、`default` 分项、唯一归属、投递和 OPS 回执；窗口过期、无正佣金、旧实例生成 v1 等无归属的订单不得手工补归属。先停止新增登记，待已选在途结算全部核实再撤范围；原单重试、退款和提现恢复仍需保留兼容消费者、原始凭据和查单能力。禁止通过切换端口或补写旧账来模拟通过。

#### 短请求：原单预扣后、转发前的一次性登记（Linux，默认关闭）

请求号由网关生成。不要让客户端指定原单，也不要等模型响应后再猜测原单。只有已获准的国内单级人民币验收可以使用下述模式，不能用来接管整户或整个站点。原有按已知 `-charge` 复核的方式仍保留。

1. 先验收蓝、绿、热备和原消费者，核实 OPS 原单回执、实际生效的代理商、绑定版本、分销商、受限 Token、来源 IP、模型及系数。专用身份必须只有第一笔成功实付回调（资金序号 1、无赠送、欠款或撤回），初始 Token 未使用、有限、单模型、default、不跨组。核对旧单、财务批准和余额。任何条件未满足都不发起真实请求，不制造充值或凭证。
2. 准备同机独占、无符号链接、同有效 UID 的 0700 目录 `AGENCY_DOMESTIC_FIRST_CHAT_DIR`，仅挂载给审核过的 Gateway（只读）和受保护的宿主命令（可写）。不与其他任务共享。Gateway 保持 PLAN 和全局组件计费关闭，按上文精确设置 `CHAT_SCOPE`。宿主命令还要设置 `OPS_GATEWAY_ID=gateway-production`、同一 `AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE`、`AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED=true`、`AGENCY_COMMISSION_OPS_TENANT` 和受保护的 PostgreSQL `SQL_DSN`。命令在宿主 PID 命名空间运行，`AGENCY_DOMESTIC_FIRST_CHAT_PRODUCERS` 为一至三个已核对二进制和容器的网关实际进程 `宿主PID:/proc/<pid>/stat第22字段`，逗号分隔。重启或换槽重新审核。只读挂载、UID、内核凭据或权限不匹配时不要放宽目录权限。
3. 执行 `agency-commission-claim -first-chat`，带 `-tenant -distributor -agency -user -binding -token-id -model -sales-bps -settlement-bps -funding-hash -body-hash -evidence-hash -review-version -effective-at-ms -expires-at-ms` 各自的值。资金摘要取已核实的首条实付事件 `payload_hash`，请求摘要为非敏感验收 JSON 原始字节的 SHA-256（不超过 64 KiB，内存缓存，禁止加入密钥），另附批准证据摘要。有效窗口已开始且总长不超过 15 分钟，为正常结算留足时间。预检不登记。不得附 `-charge`、`-event`、`-delivery`。
4. 核对预览后原参数加 `-apply -review-hash <review_hash>`。看到 `waiting` 后才允许按批准的相同字节发**一次** POST `/v1/chat/completions`。命令不持事务等候，最多 45 秒、一个连接，使用 0600 本机 Unix socket，核验 UID、PID 和启动时间。网关只交付原单号和摘要，不传正文或凭据，不在资金事务内等待；等待应答预算 750 ms，命令复验与登记使用 500 ms 上下文。仅第 2 个资金事件为该笔纯实付预扣、同批次、冻结价格及绑定一致、仍未结算才可登记。未命中、超时及未收到应答均沿用正常调用路径，不自动重发。
5. `planned` 仅为计划的提交证据。超时、断线、进程退出或未见 `planned` **均不能证明未登记**。先按原单查计划、原始流水、结算归属、旧账和 OPS 回执，保留失败证据；不重复聊天、不重放、不改资金序号、不删除待核的 socket。命令结束即关闭监听，无新增常驻服务。停止新增后仍保留在途原单兼容范围，待核实完成再随蓝绿撤掉临时目录和作用域。只交接选单，不据此停止普通投递、桥接或其他后台。

#### 第二笔及后续聊天的逐笔预选（仅国内专用验收）

- 首笔仍用上节原参数、`first.sock` 和原预览摘要。后续每次只审核一笔，额外使用 `-prior-reviewed 原业务号,原结算事件号,原文SHA256,原审核SHA256,审核版本,生效毫秒` 逐一列出此前所有结算。新审核版本必须高于此前各笔、审核证据不得复用。仅允许同一租户、网关、单层 CNY 分销商、绑定及版本、客户、模型、受限 Token 和首笔纯实付批次。不得新开账号、改历史余额或用授信、赠送、补缴或新增资金拼出条件。
- 先按下文核实所有历史事件已完成 `-delivery`。使用同一受保护目录和 OPS 连接，`-first-chat` 带前序审核时仅查询原回执，未收齐、未决或摘要不符就中止，不代发。命令重读聚合资金分摊、各笔原账、累计冲回与 Token 实际净用量，预览摘要绑定网关进程、前序审核、桥接目标、资金序号和原件摘要。复查同一参数并加 `-apply -review-hash`，等待一次 `next-<预扣资金序号>.sock`。3 个网关进程都要支持新协议。旧网关不能送后续预扣，切勿向旧版补发请求。
- 入账前再次核对同一前序、下一笔预扣、冻结报价及新审批。审批后发生退款、新预扣或旧账冲突时，核实原账及已执行的真实调用，再独立审核；不要重放。此前原件合计最多 64 KiB，整段 64 条中要预留本次预扣和结算以及每笔至少一个冲回位置，整段 256 KiB 中为两条新事件和一次冲回各预留 64 KiB。此保护不覆盖无限次退款。超界只暂停新增审核，保留既有财务凭证与后续退款，超出投递上限须单独对账，不可截断。逐笔预选不能替代真实签收、唯一财务写权、正常关账或全站接管。

#### 首单三槽配置与真实进程身份（仅供显式发布时使用）

使用 [first_chat_slots.py](../../scripts/domestic_commission/first_chat_slots.py) 将同一份已批准的首单范围应用到蓝、绿和热备候选。旧版 `bb60aec7b` 与 `d8ace7402` 不含此首单协议，不能只改环境。先验证三个源版本都支持首单预扣、结算和在途恢复；范围必须取自永久专用身份记录，不使用页面请求参数。该模块不修改在用容器、入口、普通业务开关或持久配置，不启动监听，也不批准登记。

1. 在发布锁内选择尚未承流的三份候选定义，另核实持久部署来源、目标库、角色、共享目录挂载及主备恢复。宿主本地专用目录须绝对路径、0700、与进程同 UID，且为空；出现遗留文件先按原单核查。`prepare(slots, tenant=国内租户, identity=(代理商数字ID, 客户数字ID, Token内部数字ID), directory=目录)` 的 `slots` 精确包含 `blue`、`green`、`standby`，值为 `(已核实且无重名的环境字典, Linux 绑定列表)`。仅将各角色返回的 `environment` 两项增量及 `bind` 追加到对应候选及其重建定义，保留其他字段。在用槽不得原位强挂目录。重复试点、作用域不符、目录重叠、全局计费或生产者登记开关开启时停止。
2. 候选通过真实蓝绿和热备验收后，分别从宿主发布程序传入 `operator_binding(inspect, pins, tenant=同一租户, identity=同一身份, directory=同一目录, guard=实时保护检查)`。`pins` 三个角色的值均为独立核准的 `(完整容器ID, 网关可执行文件SHA256)`，`inspect` 按完整 ID 现场取单个对象。检查实际只读挂载、进程用户、文件身份与重启状态；Docker init 的 PID 不能作为网关 PID。只将返回的三项加入当次受保护命令环境。任何换槽或进程变化均须重新复核、预览和批准，禁止复用上次的进程清单。
3. 必须同时满足上节的财务及技术条件。确认线上 OPS 两个正式槽和回退路径都具备 HTTP 回执能力，单次核账 CLI 的空回执不是批准。未取得资金批准时只做候选验证，不能把测试进程或示例清单用于正式请求。

### 首单限定投递与中断恢复

1. 只用国内单次命令 `agency-commission-claim`，不新增常驻进程或定时器，不开全站 `OPS_BRIDGE_ENABLED`。预检正式版本、国内绑定、资金证明、原单归属、旧账、实际处理者与租约。OPS 两槽和回退入口均须支持 `agency-center/domestic-commission/receipt`。确认入口不自动重试财务 POST。只用本区域 HTTPS `OPS_BRIDGE_URL` 和 `OPS_GATEWAY_KEY`，凭据与 PostgreSQL `SQL_DSN` 原地加载；明文 HTTP 仅本地回环隔离测试。核实 `OPS_GATEWAY_ID`、`AGENCY_COMMISSION_OPS_TENANT`、`AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE` 与原审批一致。
2. `AGENCY_COMMISSION_DELIVERY_DIR` 为该身份唯一的 0700 绝对目录，单机持久、专人控制、禁止软链接，所有执行者使用同一位置和同一发布锁。保留 `selected-commission-v1` 中的互斥锁和发送记录，不清空、不更换路径绕过未决结果，不与普通桥接共用。单次执行 `-delivery`，传原审批的 `-tenant -distributor -agency -user -token-id -charge -event -source-hash -evidence-hash -review-version -effective-at-ms`，不附预选截止参数。默认只核对，输出 `events/confirmed/remaining/batch_hash`，不触发登记或批量发布。
3. 只允许该客户从首条实付回调开始，资金流水、同一原单预扣、单级人民币聊天结算及其关联冲回。每条最多 64 KiB，最多 64 条，共 256 KiB。其他订单、缺实付证明、授信还款、充值撤销、缺序、非单事件、旧佣金账或任务冲突均需人工复核。复核新增内容后，原参数加 `-apply -batch-hash <刚核实的摘要>`；命令重读原账，最多一次发送已确认前缀之外的连续事件，再核对 OPS 整段摘要。变更后重新预览。不写本地账务库或全局发布表。
4. OPS 结果未知、接收进度回退或本地发送记录与远端不符，暂停并核对双方原始证据。只先重做预览，不轮询重发，不删记录。另按原流程核验用量、原账最新版本、登记、正常关账、税后可提金额及唯一占用。投递成功不能用来证明已完成财务接管或退役旧后台。

#### 同一客户多笔已选原单与交错冲回

仅在每笔均已于结算前单独审核、结算时已有不可变归属时使用。首笔仍按上述 `-delivery` 参数提供；其余每笔各附一次 `-also-reviewed 原业务号,原结算事件号,原文SHA256,原审核SHA256,审核版本,生效毫秒`，传原审核摘要而非绑定后的摘要。不能带入 `-first-chat`、预选或追认旧单。默认单笔入口继续拒绝混单。适用同一国内租户、网关、单层分销商、绑定、客户和限定 Token 的 2–31 笔；实付回调必须在首笔预扣之前，64 条和总字节上限仍覆盖**整段历史**。不允许拆段跳过未审核事件，也不能据此开放持续自动选单。

按客户原资金序号核对整段，分别按原业务号核对版本、结算原文、退款关联及上限。第二笔结算后收到第一笔部分退款时，继续列出这两笔原单，使用原目录、原回执和同一把锁。审批清单、顺序或流水变化均要重新预览，不得复用旧 `batch_hash`。发生缺号、旧账冲突、资金或原始绑定不符时整批拒绝。未知结果沿用第 4 步，不能清空发送记录。OPS 仍分别按每个原结算办理登记、核账及提现，不能按批次合并为一笔收入。

## 2026-12-10 实际迁移记录

- 网关发布源码 `8f2f4f711c0eaee440b906a53076a385d0472bab` 来自远端固定归档，不读取其他工作区。当前蓝绿为 `cn-gateway-roles-8f2f4f711-blue/green`，唯一热备为已验收的 `cn-gateway-d8ace7402-blue`；旧 master、旧绿、旧 timer canary 和旧备用已核对排空后停止，镜像和静态资源保留。
- 后台唯一 owner 为新蓝槽，系统轮询及上游日志关联任务已由该执行者成功完成。定时器使用本版本 wrapper 从当前 marker 核验完整容器身份和准备回执，不再固定旧 canary；同一 event ID 的近期钱包和资金批次报告已在 OPS 核实为 applied，投影 revision 不小于事件 revision。共享队列无可靠 writer 归因，不报告独立进程的减量百分比。
- 内网入口为 `gateway-current-internal:3000`，由 `cn-gateway-internal-current` 轻量 Caddy 转发，显式使用私有 DNS `172.19.0.45:53`。它不是额外完整网关，不发布公网端口；管理 socket 仅位于受保护本机目录。OPS 国内连接只改目的地址，OPS 进程、镜像及海外连接保持不变。
- 初次独立内网代理遗漏私有 DNS，上游 Docker 旧别名随旧 master 停止而失效，内部请求出现 503。已保留异常证据，建立零流量正确候选，跨健康周期及签名接口验证后迁移消费者；错误代理排空停止。所查公网发布窗口未观察到新增 502/503，不能把内部异常写成全程零错误。
- 部署源限制旧 `new-api` 为 `legacy-manual-recovery` profile，并移除其默认启动依赖；固定内网入口有独立 Compose，运行消费者通过兼容网络解析旧 hostname，无需重启 Mock/身份代理。受保护发布目录保存完整镜像身份、重建 payload、源配置及回执，不能直接用历史 Compose 或旧 master 回退后台职责。
- 未执行数据库备份、结构变更或历史账务修改。运行期采样 CPU 最高 77.66%，曾触及75%警戒；未触及85%硬线，后续加流量前重新测量，保留原采样证据。数据盘约82%，未触及90%上限。

## 本次本地验证

- 完整后端构建、common/service/opsmonitor/controller 及 relay 回归通过；共享锁以真实 Linux 子进程验证旧轮次未释放时新 owner 不能进入。
- SQLite 3.50.4、MySQL 8.4.6、PostgreSQL 16.16：`go test ./service -run TestBackgroundHandoffPreservesClaimedTaskAcrossDatabases -count=1 -v`，两个外部连接通过 `BACKGROUND_TEST_MYSQL_DSN`、`BACKGROUND_TEST_POSTGRES_DSN` 指向本机隔离库。旧任务交接后仍可续租和完成，新 owner 不重复认领，后续任务正常接续；未修改结构或数据库语句。
- 私有 DNS/快照门禁 11 项测试覆盖版本身份、旧回执拒绝、区域隔离、其他服务记录保留、CPU 75% 延后、85%/磁盘 90% 取消及内部付费 POST 不重放。真实 Caddy 2.11.4 本地演练确认私网监听、鉴权头/请求体透传、reload 前已开始的 SSE 完整结束。
- 会话清理只改变执行者门禁，不改变有效期、撤销、凭据或认证判定。已阅读 OWASP Authentication Cheat Sheet、Session Management Cheat Sheet（2026-12-10），回归验证非 owner 不删除、交接后仅删除既有过期对象并保留有效认证流程；这不是全项目 ASVS 合规认证。

## 国内单级人民币自动计佣试点（默认关闭）

先验收 OPS 对应版本、受保护私网原账双向 TLS、唯一写入权、正式入口和兼容回退。只使用已核准的专用身份和真实入金原件。Hub 与所有相关聚合节点的 `AGENCY_DOMESTIC_AUTO_POLICY` 必须和产品 OPS `OPS_DOMESTIC_AUTO_POLICY` 完全相同，无换行：

```text
v1|gateway-production|租户ID|分销商ID|代理商ID|客户数字ID|Token数字ID|绑定ID|原模型名|销售基点|结算基点|首条入金原文SHA256|起始毫秒|截止毫秒|审核记录SHA256
```

1. 固定 `OPS_GATEWAY_ID=gateway-production`、`AGENCY_COMMISSION_OPS_TENANT`、`AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE=代理商ID:客户ID:TokenID`。仅单一真实回调入金、纯实付、单层 CNY、单模型受限 Token、串行 `POST /v1/chat/completions`、不超过 64 KiB 的内存请求。最长 15 分钟，禁止与手工首单目录、手工选单、全局组件开关并开。策略按账户范围，不是按提示词审批。未入选继续原逻辑，名单不能代替正式归属。
2. 只在已验收的 Hub 后台使用 `AGENCY_DOMESTIC_AUTO_DELIVER=1`，复用 `OPS_BRIDGE_URL`、`OPS_GATEWAY_KEY`，通用 `OPS_BRIDGE_ENABLED` 不得开启。`AGENCY_COMMISSION_DELIVERY_DIR` 为私有绝对路径（0700），`selected-commission-v1` 原目录持久共享，Hub 可写，聚合蓝绿的 `AGENCY_DOMESTIC_CONFIRMED_DIR` 只读挂载该**子目录**。旧 CLI 与 Hub 必须共用原锁和尝试记录。不得删除锁、已确认进度或未知尝试文件，不新增常驻组件。
3. 由 Hub 探测 OPS 当前写入进程及源账，首笔前核对空收件回执。后续核对完整原件序号与摘要。在审批窗口内，核验策略、绑定和资金后，才在生产者上单独配置 `AGENCY_DOMESTIC_AUTO_ADMIT=1`。每次只使用 30 秒内的就绪证明，预扣后独立本地检查，不在客户请求里等待 OPS。逐笔核对计划、结算时生成的归属、旧佣金账为零、OPS 事实回执、登记、净额与退款。入选不等于已登记或可提款。
4. 保留原账连续序列，最多 64 条、256 KiB，给迟到冲回预留空间。按序逐笔验收，禁止混入其他单、并发新单或额外入金。缺失、回执倒退、未知投递、超限、混合资金或未选中流水均应停止扩大并人工核对；不得跳序发送、删除证据或重放金融 POST。停准入后继续保留原策略、兼容结算节点、Hub 投递、OPS 登记、旧快照和订单查询/补录。切回只能使用兼容版本，先验证退款及唯一写入权，不按空账处理已有单据。

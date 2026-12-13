# CN Finance V2 integration slice

Base: `4cbc5d90564238cd6d3464ebedf1015ee9198457`, domestic
`codex/seedance-cn-adapter`. This is a shadow integration slice, not full S4
acceptance or production authorization. No pricing, UI, enforcement, payment
execution or production database is changed by this delivery.

## Read interfaces

All use the dedicated export bearer configured by `OPS_EXPORT_TOKEN_SHA256`,
bound to persistent `OPS_GATEWAY_ID`, with `Cache-Control: no-store`.

- GET `/api/ops-export/v1/catalog`: complete configured metadata, synthetic
  channel/price-only models, disabled/hidden models, vendors and separate pricing.
  Catalog hash is independent from pricing values. Over 10,000 entries or 8 MiB
  fails with 413; no silent truncation. No channel secrets are selected.
- GET `/api/ops-export/v1/inventory`: repeatable identity snapshot shared with
  Bridge `objects/sync`, flat user/api_key/channel objects. Only ID/name/type/status
  columns are selected; soft-deleted users/keys and keys of deleted users are
  excluded. Envelope: gatewayId, sourceSystem=`gateway-cn`, schemaVersion=1,
  content-derived snapshotId, snapshotTypes, objects. More than 10,000 total
  objects or 8 MiB returns 413; unsupported query parameters return 400.
- GET `/api/ops-export/v2/facts?after=...&limit=...`: new source
  `gateway-cn-finance-v2`, schema `2`, persistent epoch, serialized sequence.
  Cursors are unpadded base64url `cnf2:<epoch>:<sequence>`. The old v1 endpoint's
  cursor happens to contain `v2:`; it is unrelated and rejected here.
- GET `/api/ops-export/v2/daily?date=YYYY-MM-DD&through=...`: immutable published
  facts and dependency checkpoint at the requested watermark. Raw cumulative
  version sums differ from economic revision deltas. Monetary totals and
  purchased-value recognition remain distinct.
- GET `/api/ops-export/v2/refund-capabilities`: `status=blocked`,
  `reservationAvailable=false`, `executionAvailable=false`,
  `manualVoucherEvidenceAvailable=false`. No money mutation endpoints exist.

`hasMore` describes published sequence backlog. False never proves source
completeness: inspect `publicationPendingCount` and daily dependencies. Checkpoint
rows can advance the cursor without an item. Waiting predecessors remain pending;
quarantined payloads and missing source evidence remain visible blockers.

New wire timestamps use UTC with exactly six fractional digits,
`YYYY-MM-DDTHH:MM:SS.ffffffZ`. The canonicalization does not change economic
identities or sourcePeriod. Already published historical payloads are immutable.
Dependency `coverageFrom == coverageTo` is legal for gap/pending with no covered
interval; `complete` requires strictly increasing bounds. During the first
five-minute cutoff window a source reports `coverage_window_not_advanced` rather
than claiming a complete empty interval.

## Local capture configuration

Defaults preserve existing business paths. Enable only in a reviewed isolated
environment after migrations and a complete balance-writer inventory:

```dotenv
OPS_GATEWAY_ID=your-stable-domestic-gateway
OPS_EXPORT_TOKEN_SHA256=replace-with-dedicated-random-token-sha256
OPS_CN_FINANCE_V2_ENABLED=false
OPS_CN_DURABLE_WALLET_ENABLED=false
OPS_ENFORCE_CALLS=false
OPS_PRICING_ENABLED=false
```

The ordinary durable session additionally requires batch updates and Redis to be
disabled. It freezes actual `common.QuotaPerUnit`, currency display mode and
runtime USD exchange rate at reservation. Original denomination is USD; only
USD/CNY modes produce nominal money. TOKENS/CUSTOM keep money unknown. These
nominal values do not prove cash or purchased-value revenue; tax remains unknown.
No arbitrary export-only conversion environment variables are used.

The additive `CN_EXPORT_0001` migration runs when the dedicated exporter starts.
Preserve all `cn_finance_*` and `cn_wallet_lifecycles` tables together. Never clear
the singleton or silently regenerate its epoch. Disabling flags does not erase
evidence. Drain in-flight durable sessions before switching binaries or flags.
Restoring an older application binary while durable sessions remain is unsafe;
pause admissions, reconcile them and retain the additive schema. Rebuild/replaced
streams require explicit Ops authority registration and comparison.

## Implemented source boundaries

| Source | Evidence and current scope |
| --- | --- |
| Ordinary billing session | Opt-in same-transaction user debit/lifecycle/outbox; zero delta, trusted zero reserve, supplements, releases, cancellation and image reserve rollback. Tokens retain existing separate transaction behavior. |
| Task adjustment/reconciliation | Hooks inside atomic funding/task CAS transactions; stable public task/request identity; frozen conversion inherited from an existing session chain. Task-only missing money stays unknown. |
| Durable agency final journal | Immutable native outbox scanned without source-row watermark, exact request association required; financial revisions may jump. |
| Agency funding | Forward native paid allocations frozen at financial journal commit; purchase value from `AgencyTopupFact`, never non-accounting `SourceSnapshotJSON`. |
| Payments | Verified top-up snapshot and native agency purchase evidence; missing amount remains unknown; matching native payment references suppress generic duplicates. |
| Commission | Committed `AgencyCommissionLedger.AmountMicros`; no coefficient-derived supplier cost or estimated tax. |
| Ordinary subscription session | Opt-in permanent request receipt, absolute reserve and final actual including zero delta/actual zero; subscription, token and immutable CN final charge commit together. Explicit cancellation intent and atomic recovery survive legacy record cleanup. |
| Ordinary Midjourney | Opt-in persisted MjId/user task and permanent operation receipt; ordinary wallet/token/usage/task quota/final fact/log outbox share a transaction. Failure intents, deleted-token dispositions and recovery are durable. Legacy/agency tasks are excluded. |
| Legacy wallet/batch/subscription | Durable intent where instrumented, `acknowledged_unverified`; other direct writers remain uncovered. Never a settled debit fact from an acknowledgment outside the money transaction. |

Per-source dependency proofs scan actual durable rows and published receipts.
They cover named forward paths only. Historical/uninstrumented wallet writes,
direct/agency subscriptions and approved schedules, bonus/debt allocation
history, cash refunds and safe holds remain explicit gaps. Supplier bills,
provider fees and paid tax/expense evidence are Ops-owned dependencies that S5
must combine by registered authority. Zero rows do not remove required sources.
This slice cannot claim globally complete coverage, close readiness or verified
net operating benefit.

`OPS_CN_DURABLE_SUBSCRIPTION_ENABLED=true` selects the ordinary subscription
BillingSession lane when CN capture is enabled and Redis/batch are disabled.
`CNSubscriptionLifecycle` and `CNSubscriptionCancellation` are permanent financial
receipts, independent of legacy preconsume cleanup. Reservation retries freeze
identity and use absolute targets; final retries require the same actual amount.
The recovery worker drains explicit subscription cancellation intents as well as
wallet intents. Active requests without such intent are never auto-cancelled.
Legacy subscription refunds now mutate quota and their marker in one transaction;
that repair alone does not turn legacy requests into final CN financial receipts.

Subscription requests freeze `UsageGeneration` with explicit `PeriodBound=true`.
Automatic and both admin reset entrances (including no clock advancement) archive
the old total/used projection in `CNSubscriptionPeriod` and increment generation
in the same transaction. Late requests adjust only their frozen period and retain
its total limit. Reset/reserve/cancel lock user before subscription. Upgrade-era
receipts without period identity remain explicit `subscription_period_identity_missing`
gaps, never guessed to be current generation. Retain period archives permanently.
For negative token adjustments, a missing/deleted token is not recreated: frozen
owner is verified when the row remains, subscription quota is released, and the
permanent receipt records disposition plus exact `TokenDisposedQuota`. Positive
debits and owner mismatch fail closed. Raw/direct subscription writes remain
outside this generation-aware request coverage.

Daily adds `ordinary_subscription_durable_session` with version
`durable-subscription-session-v1`. Generic incomplete scopes use
`measured-scope-gap-v2`: observed pending/missing counts may be zero while explicit
`writer_coverage_unproven`, `historical_coverage_not_certified` or
`external_authority_proof_required` keeps status incomplete. Unsupported scopes
have null proofId/sourceCutoff. Empty scans never certify uninstrumented writers.

## Ordinary Midjourney

`OPS_CN_DURABLE_MIDJOURNEY_ENABLED=true` admits only newly prepared ordinary
wallet MJ tasks while CN capture is enabled and Redis/batch are disabled.
Agency pricing/users and subscription funding are fenced; existing legacy tasks
are never adopted or enriched from current prices. Default legacy paths remain
unchanged. Deployments must drain prior buffered/in-flight writers before enabling.
The caller must persist the task and `CNMidjourneyBilling` preparation together
before settlement. Stable identity is MjId plus user; duplicate public identity
cannot create another billable task. No token key is persisted in the receipt.

Wallet, token, user/channel usage, task quota and permanent terminal receipt,
immutable CN outbox and log-effect outbox commit together. Lock order is user,
task, receipt, token, channel, publisher. Prepared is not a debit. Charged zero
is a successful zero debit; cancelled is failure before debit; refunded is a
reversal of a committed debit. Internal states use distinct `cn_midjourney_charged`,
`cn_midjourney_cancelled`, `cn_midjourney_refunded` source evidence. Wire status
stays `settled` or `reversed`; even a zero debit followed by failure has a distinct
zero-delta reversal revision. Quota refunds are charge reversals, not cash refunds.
Original prepared conversion is retained; occurredAt is actual financial commit
time, effectiveAt/sourcePeriod retain original preparation business time.

Poll CAS, notify and bulk task failure updates persist refund intent in their
status transaction. Stale task writers cannot restore financial fields. The
startup/5-second worker retries prepared debits and explicit refund intents,
including after capture flags are turned off. Failure metadata remains durable.
Deleted or missing tokens do not hold user funds indefinitely: negative refunds
verify retained token owner, skip recreating/recrediting the removed token and
record exact `TokenDisposedQuota` plus disposition. Owner mismatch, invalid/missing
user/channel, mode transition to agency or malformed receipts remain explicit
repair states. A new positive debit requires its original active token.

Consume/refund logs use `CNMidjourneyEffect` in the primary transaction. Delivery
uses a `CNMidjourneyLogReceipt` and log row in the same transactional log database
transaction; acknowledgement loss and concurrent workers cannot duplicate logs.
SQLite/MySQL/PostgreSQL log databases are supported. ClickHouse or unavailable
log databases retain pending effects and prevent named-path completion. Email,
telemetry and quota-data analytics exports are outside this batch; no durable
delivery claim is made for them. Retain billing/effect/log-receipt history.

Daily adds `ordinary_midjourney_durable` / `midjourney-terminal-v1`, with actual
prepared/refund/publication/effect pending counts and unknown conversion/error
counts. `midjourney_legacy` / `measured-midjourney-gap-v1` counts actual unmarked
task quota, retains writer_coverage_unproven and null proofId/sourceCutoff. Zero
legacy rows cannot make this unsupported writer complete or not_applicable.
Permanent receipt retention is independent of task retention; deleting a live
task or its channel before finality is unsupported and requires explicit repair.

## Validation

Durable cancellation first commits `CNWalletCancellation` before the session
acknowledges refund. A startup/5-second worker drains explicit pending intents,
including after capture flags are disabled while the exporter remains configured.
Wallet balance, token quota, cancelled lifecycle, zero-charge fact and completion
marker commit together. Failures retain attempts/retry time/sanitized error code
and remain pending in dependency proofs. Intent persistence failure leaves the
session retryable. Active reservations without a terminal intent are never
automatically cancelled. Normal settlement still retains the baseline separate
token transaction; unrelated legacy paths have no new recovery guarantee.

`CNFinanceReceipt` freezes the financial transaction receipt time separately
from legacy usage event time. Corrections/releases use that receipt for occurredAt
and UTC daily deltas; effectiveAt/sourcePeriod retain original business time.
Older audited corrections can use `AgencyBillingCorrection.CreatedAtMS`; a
legacy reversal without a committed receipt stays an explicit gap.

`CNFundingValueLot` and `CNFundingValueAllocation` conserve exact paid value at
lot scope. Each new allocation uses HALF_EVEN_18; the final remaining quota
receives the exact residual. Partial release uses the allocation's frozen actual
value and full release restores it exactly. Upgrades seed immutable allocation
heads without repricing published history; inconsistent prior over-allocation
fails closed. Internal `GetCNFundingValueTx`, `QuoteCNFundingValueTx`,
`ReserveCNFundingValueTx`, `ReleaseCNFundingValueTx`, `RetireCNFundingValueTx`
hooks require a real caller transaction and user/account/native-lot locks.
Callers must update native spendable/held projections in that same transaction.
The exact quote uses the final remaining residual; a stale approval value is
rejected, never changed silently. Operation identity freezes lot/quota/value;
held -> released/retired is mutually exclusive and idempotent. Unknown provider
outcomes cannot be released on a timer. This does not enable cash execution.

Pool invariant: remaining + held + retired + active allocations equals initial
quota/paid value, with nonnegative buckets. Refund reservation moves exact value
from remaining to held, release returns it, and confirmed refund retires it.
These are internal balances, not new exported funding fields or independent
Ops-visible hold proofs. Ops may validate visible allocation totals against paid
or canonical net-paid evidence, but cannot independently verify this hidden pool.
CN outbox/publication and pool tables have no pruning/expiry implementation and
must be retained. Historical cleanup/archive restore needs a separately verified
head checkpoint; an empty pruned history must never become fresh paid value.

`model/cn_finance_v2_test.go` consolidates fixture/revision/cursor/daily, durable
wallet, publisher starvation/poison and catalog regressions. Existing
`service/opsexport/server_test.go` covers v1 compatibility and v2 auth/error
contracts. The nine files in `model/testdata/cn-contract` are unchanged approved
synthetic fixtures, not production evidence.

Native integration tests enter `RecordAgencyTopup`, reserve/finalize the accepted
agency journal and release the original component allocation. They distinguish
payment 80 CNY, nominal charge 42 CNY and purchased value 48 CNY, then verify a
20-quota release reduces purchased value by 16 CNY without fabricating cash
refund evidence. An aborted final transaction leaves no staged financial facts.
`S4_TEST_ARTIFACT_DIR` optionally writes actual Gin response bodies from the HTTP
test using an isolated SQLite database and synthetic inputs. It creates no live
payment executor and leaves no persistent HTTP server.

Run focused tests with Go 1.25.1+:

```text
go test ./model ./service/opsexport -run 'TestCN|TestOpsExport' -v -count=1 -timeout=180s
```

External engine tests require `AGENCY_HUB_RUN_EXTERNAL_DB_TESTS=1` and dedicated
disposable `AGENCY_HUB_TEST_MYSQL_DSN` / `AGENCY_HUB_TEST_POSTGRES_DSN` databases.
The tests drop their listed tables. Never point these variables at shared or
production databases. Exact engine/version results belong in the outer handoff.

Read-only bearer behavior follows the OWASP Authentication and Session Management
Cheat Sheets: server-side dedicated credential comparison, generic rejection,
no credential reflection/logging, no-store responses. Deployment must supply TLS,
network restrictions and token rotation. This is not a full ASVS compliance claim.

## 国内产品逐笔佣金与人工汇款的专用运行通道（2026-12-13）

- `agency-hub consume-domestic-commission` 只处理原结算已明确选中 OPS 归属的 `commission_pending/retry/claimed`。普通 delivery、完整 Hub 的邮件/导出/开通/日结与原同步 worker 继续运行，不把旧后台空闲采样当排空证明。
- 配置必须是 `OPS_GATEWAY_ID=gateway-production`、独立 `AGENCY_HUB_INSTANCE_ID`、`AGENCY_HUB_FACT_PROJECTION_ENABLED=true`、`AGENCY_HUB_COMMISSION_PROCESSING_ENABLED=false`、`AGENCY_HUB_AUTO_MIGRATE=false`。先核对真实共享区域库及已准备的归属结构。停止先 SIGTERM，至少保留 130 秒宽限；已选业务和未来退款必须保留兼容消费者。
- `agency-commission-source` 只打开现有主库的单连接池与专用 mTLS listener，不启动客户 HTTP、迁移或普通后台。显式设置私网固定 `AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS`、`...CERT_FILE`、`...KEY_FILE`、`...CLIENT_CA_FILE`，准确国内 Gateway ID；单次原账锁最多五秒，正常退出等待当前决策。
- `scripts/domestic_commission/financial_entry.py` 是端到端 TLS 透明 TCP 入口，不持有私钥、不解析金融消息、不重试。受保护 policy 明确蓝绿私网 IP/固定端口，route 绑定 policy 哈希及递增代际；`switch` 默认只预览，`--apply` 精确 CAS 后仅新连接换槽，旧连接继续。改变 policy 或重启代理仍须独立排空，不能声称强杀保留连接。systemd 模板须代入版本固定路径并校验后才安装。
- `scripts/domestic_commission/ops_route.py` 只生成精确国内租户逐笔提现 HTTP 路由和持久 Caddyfile 片段；一个已验收 writer，无重试或自动回落。正式切换先完成源服务、索引、认证、零流量候选及 writer 代际交接；保留新旧实例的查单/凭证恢复入口。只 PATCH 目标 host route，不能 reload 旧挂载配置覆盖其他会话。
- CLI 逐笔计划必须在原结算前选择真实预留单，既有已结算佣金不能改写归属。没有计划的业务继续旧规则；本能力不代表历史余额迁移、多级或合并提现已启用。OPS 只管理申请/审核及人工汇款证据，不向银行发交易。未知结果先按原单人工查银行，不自动重付。
- 本地已覆盖三库消费者、精确旧版 producer/worker 共库、实际 mTLS 原账 CLI 与 OPS 全财务流程、固定 TCP 蓝绿在途及 Caddy 定向路由。生产仍须保存当次索引/资源/流量/回退回执。旧快照及金融事实继续保留，不能将此版本记为额外磁盘释放。

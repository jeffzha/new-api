# 查询当前 API Key 名称

GET /v1/api-key/info 用于业务系统配置网关凭据时，自动读取该 Key 在 Token 聚合平台保存的名称。无需调用模型，不产生推理费用。

请求头：Authorization: Bearer <GATEWAY_API_KEY>。必须使用 HTTPS；不要把 Key 放入 URL、日志或前端持久化存储。无需请求体或查询参数，也不支持通过 ID 查询其他 Key。

    {"success":true,"data":{"id":123,"name":"abulin-test"}}

- data.id：当前环境的聚合平台 tokens.id，不是上游 ID 或用户 ID。跨环境识别凭据需结合网关地址。
- data.name：当前 Key 的原始名称，可能为空、可能重名；重命名后重新调用本接口取得最新名称。不要将名称作为鉴权依据。
- 响应不返回 Key 原文、用户资料、余额或模型列表。响应带 Cache-Control: no-store，包括鉴权失败时。

联通测试地址：https://token-test-one.neolink.com:9443/v1/api-key/info

联通正式地址：https://token-one.neolink.com:9443/v1/api-key/info

错误沿用模型 API 的鉴权格式 {"error":{...}}：缺失、无效、禁用、过期或额度耗尽的 Key 返回 401；用户禁用、IP 白名单或分组限制返回 403；请求过于频繁返回 429（可能无 JSON 响应体）；内部依赖异常返回 500。成功查询名称不保证所有模型均可调用，模型调用仍受模型、渠道、用户余额等限制。

建议业务系统后端在新增或修改凭据时调用一次，填入“凭据名称”；无需轮询。请求与响应均不得记录完整 API Key。

发布可使用聚合内置路由，也可构建 cmd/api-key-info 作为仅暴露本接口的监听器，通过精确路径转发增量上线。独立监听器复用当前环境的主库、Redis、分组设置及可信代理配置，不启动模型调用、计费、迁移或后台结算任务。不得使用跨环境数据库或凭据。API_KEY_INFO_ADDR 默认 :3001，仅放在私有网络；公网由既有 HTTPS 入口转发。/healthz 仅检查数据库与缓存依赖。

安全核对参考：OWASP Authentication Cheat Sheet（凭据通过 TLS 传输、通用鉴权失败、限制自动化尝试）及 Session Management Cheat Sheet（敏感响应禁止缓存）。使用既有 TokenAuth 校验 Key 状态、有效期、额度、用户状态、IP 和分组限制；新增处理器仅读取鉴权上下文，无数据库结构、钱包、计价或推理链路变更。

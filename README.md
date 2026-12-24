# CPA Quota Hub

一个面向 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 的原生动态库插件（C ABI），用于**安全、脱敏、标准化地对外提供多渠道额度汇总接口**，方便外部监控系统、看板或多节点 CPA 聚合服务统一汇总所有渠道的配额。

## 核心特性

- **双模式鉴权（最小权限设计）**
  - **管理端路由**（`/v0/management/plugins/cpa-quota-hub/v1/*`）：自动复用 CLIProxyAPI 原生 Management Key 鉴权（同时支持 v8 scoped 路由 `/v8/management/plugin-routes/cpa-quota-hub/...`）。
  - **独立只读外部接口**（`/v0/resource/plugins/cpa-quota-hub/api/v1/*`）：由插件独立校验配置的 `read-only-tokens`（支持明文或 `sha256:<hex>` 摘要，使用常量时间比对；**默认未配置时关闭，Fail-Closed 返回 403**）。外部多 CPA 汇总器无需持有 CPA 管理员密钥，无法修改配置或下载凭证。
- **全渠道覆盖（内置原生渠道 + 第三方插件渠道）**
  - 内置原生直查（通过宿主 `host.auth.*` + `host.http.do` 复用 CPA 凭证与代理）：
    - **Codex** (`chatgpt.com/backend-api/wham/usage`：primary/secondary/code_review/additional 窗口与 credits)
    - **Antigravity** (`fetchAvailableModels`：全模型剩余比例 + 自动按模型族 `claude` / `gemini_pro` / `gemini_flash` 聚合窗口)
    - **OpenCode Go** (`https://opencode.ai/zen/go/v1/usage`：`rolling` / `weekly` / `monthly` 窗口)
    - **Claude OAuth** (`api.anthropic.com/api/oauth/usage`：`five_hour` / `seven_day` / extra_usage)
    - **Gemini CLI** (`retrieveUserQuota`：模型桶配额)
    - **Kimi / Kimi AI** (`coding/v1/usages`)
  - **动态兼容任意 CPA `QuotaProvider` 插件**：自动通过本机 `/v0/management/quota/providers` 与 `/v0/management/quota/fetch` 发现并汇总其他支持标准配额的第三方插件（如 Kiro、MiniMax、Fireworks 等），无需修改插件代码。
- **多节点 CPA 汇总友好**
  - 统一规范的 JSON Schema（`instance.id` / `instance.label`、`summary.by_channel`、`accounts`）。
  - 内置 TTL 缓存、并发 Singleflight 去重、强制刷新冷却保护（`refresh-cooldown`）、自动过滤噪声状态文件（如 `plugin-state.json`）。
  - **严格脱敏**：绝不返回 `access_token`、`refresh_token`、`api_key`、`id_token`、Cookie 或原始邮箱（默认匿名序号标签）。
- **内置零依赖可视化状态页**：`/v0/resource/plugins/cpa-quota-hub/panel`（自动复用同源管理中心密钥或手动输入只读 Token）。

---

## 前置条件

- 支持原生插件的 **CLIProxyAPI**（CGO 构建，管理接口响应头包含 `X-CPA-SUPPORT-PLUGIN: 1`，推荐 `v8.0+`）
- `config.yaml` 中开启 `plugins.enabled: true`

---

## 安装与配置

### 1. 编译或下载动态库

从 GitHub Releases 下载对应平台压缩包并解压，或自行编译：

```bash
# Linux ARM64 / AMD64 / macOS / Windows
make build
```

将生成的动态库放到 CPA 的插件目录：

```text
<cliproxyapi>/plugins/linux/arm64/cpa-quota-hub.so
# 或
<cliproxyapi>/plugins/linux/amd64/cpa-quota-hub.so
<cliproxyapi>/plugins/darwin/arm64/cpa-quota-hub.dylib
<cliproxyapi>/plugins/windows/amd64/cpa-quota-hub.dll
```

### 2. 在 `config.yaml` 中启用与配置

建议先生成一个高熵随机只读 Token（可选计算 SHA-256 存入配置，避免明文落盘）：

```bash
TOKEN=$(openssl rand -hex 24)
echo "Client token: $TOKEN"
echo "Config hash:  sha256:$(printf '%s' "$TOKEN" | shasum -a 256 | awk '{print $1}')"
```

在 CLIProxyAPI 的 `config.yaml` 中添加：

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-quota-hub:
      enabled: true
      instance-id: "oracle-osaka-arm"
      instance-label: "Oracle Osaka ARM"
      # 独立只读 Token（支持明文 >=12 位，或推荐 sha256:<hex>）
      # 留空时，/v0/resource/plugins/cpa-quota-hub/api/v1/* 默认返回 403
      read-only-tokens:
        - "sha256:替换为上面生成的64位hex摘要"
      allow-readonly-refresh: false
      cache-ttl: "5m"
      refresh-cooldown: "30s"
      request-timeout: "20s"
      max-concurrency: 6
      include-disabled: false
      include-models: true
      expose-identity: false
      enable-dynamic-bridge: true
      # management-base-url: "http://127.0.0.1:8317"
      # 如希望只读 Token 也能自动桥接非内置第三方 QuotaProvider 插件，可按需配置：
      # internal-management-key: "<local-cpa-management-key>"
```

重启或热加载 CLIProxyAPI 即可生效。

---

## API 接口说明

### A. 独立只读外部接口（推荐给多节点汇总器使用）

认证头（**禁止通过 URL query 参数传 Token**）：
- `Authorization: Bearer <READ_ONLY_TOKEN>` 或
- `X-Quota-Token: <READ_ONLY_TOKEN>`

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/v0/resource/plugins/cpa-quota-hub/api/v1/quotas` | 完整脱敏额度（`summary` + `accounts`），支持 `?channel=codex,opencode-go`、`?include_models=false`、`?include_disabled=true` |
| `GET` | `/v0/resource/plugins/cpa-quota-hub/api/v1/summary` | 轻量按渠道汇总视图（仅返回 `summary.by_channel`，适合高频轮询聚合） |
| `GET` | `/v0/resource/plugins/cpa-quota-hub/api/v1/status` | 插件运行状态、缓存状态与支持的渠道清单 |

示例：

```bash
curl -H "Authorization: Bearer <READ_ONLY_TOKEN>" \
  "http://127.0.0.1:8317/v0/resource/plugins/cpa-quota-hub/api/v1/quotas"
```

### B. 管理端接口（复用 CPA Management Key）

认证头：`Authorization: Bearer <CPA_MANAGEMENT_KEY>` 或 `X-Management-Key: <CPA_MANAGEMENT_KEY>`

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/v0/management/plugins/cpa-quota-hub/v1/quotas` | 完整脱敏额度（支持 `?refresh=true`、`?channel=...`） |
| `GET` | `/v0/management/plugins/cpa-quota-hub/v1/summary` | 轻量按渠道汇总视图 |
| `GET` | `/v0/management/plugins/cpa-quota-hub/v1/status` | 插件运行状态与配置摘要 |
| `POST` | `/v0/management/plugins/cpa-quota-hub/v1/refresh` | 强制刷新缓存并返回最新全量额度 |

### C. 内嵌状态页面

- `GET /v0/resource/plugins/cpa-quota-hub/panel`

---

## 多节点 CPA 汇总示例

外部汇总服务只需并发 `GET` 各个 CPA 节点的 `/v0/resource/plugins/cpa-quota-hub/api/v1/summary`（或 `/quotas`），即可按 `instance.id` 与 `summary.by_channel.<channel>` 合并所有节点与渠道的剩余额度：

```json
{
  "schema_version": "1.0",
  "plugin": { "id": "cpa-quota-hub", "name": "CPA Quota Hub", "version": "0.1.0" },
  "instance": { "id": "oracle-osaka-arm", "label": "Oracle Osaka ARM" },
  "auth_mode": "read_only_token",
  "fetched_at": "2026-12-24T01:40:00Z",
  "cache": { "hit": false, "ttl_seconds": 300, "expires_at": "2026-12-24T01:45:00Z" },
  "summary": {
    "total_accounts": 3,
    "supported_accounts": 3,
    "available_accounts": 3,
    "exhausted_accounts": 0,
    "error_accounts": 0,
    "disabled_accounts": 1,
    "unsupported_accounts": 0,
    "skipped_records": 1,
    "by_channel": {
      "antigravity": { "channel": "antigravity", "total_accounts": 1, "available_accounts": 1, "min_remaining_percent": 94 },
      "codex": { "channel": "codex", "total_accounts": 1, "available_accounts": 1, "min_remaining_percent": 6 },
      "opencode-go": { "channel": "opencode-go", "total_accounts": 1, "available_accounts": 1, "min_remaining_percent": 0 }
    }
  }
}
```

## License

MIT

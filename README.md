# CPA Quota Hub

一个面向 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 的原生动态库插件（C ABI），用于**安全、脱敏、标准化地提供多渠道配额汇总接口**，方便外部监控系统、看板或多节点 CPA 聚合服务统一汇总所有渠道的额度。

## 核心特性

- **严格遵循 CPA 权限边界（Management API 鉴权 + 可选二次令牌）**
  - 所有动态配额接口均位于 CLIProxyAPI 管理鉴权路由 `/v0/management/plugins/cpa-quota-hub/v1/*` 下，由宿主自动校验 CPA Management Key（亦支持 v8 插件管理路由）。
  - 可选配置 `api-tokens`（支持明文 `>=12` 位或 `sha256:<hex>`，常量时间比对），额外要求请求携带 `X-Quota-Token` 请求头作为二次防线。
  - `/v0/resource/plugins/cpa-quota-hub/panel` 仅返回**纯静态 HTML 页面**，不承载任何动态后端状态或数据接口。
- **全渠道覆盖（内置原生渠道 + 动态桥接第三方插件渠道）**
  - 内置原生直查（通过宿主 `host.auth.*` + `host.http.do` 复用 CPA 凭证与代理）：
    - **Codex** (`chatgpt.com/backend-api/wham/usage`：primary/secondary/code_review/additional 窗口与 credits)
    - **Antigravity** (`fetchAvailableModels`：全模型剩余比例 + 自动按模型族 `claude` / `gemini_pro` / `gemini_flash` 聚合窗口)
    - **OpenCode Go** (`https://opencode.ai/zen/go/v1/usage`：`rolling` / `weekly` / `monthly` 窗口)
    - **Claude OAuth** (`api.anthropic.com/api/oauth/usage`：`five_hour` / `seven_day` / extra_usage)
    - **Gemini CLI** (`retrieveUserQuota`：模型桶配额)
    - **Kimi / Kimi AI** (`coding/v1/usages`)
    - **xAI / Grok**（Grok Build OAuth 的周额度与重置时间，另附 `api.x.ai` 的 API 请求速率窗口）
  - **动态兼容任意 CPA `QuotaProvider` 插件**：自动通过本机 `/v0/management/quota/providers` 与 `/v0/management/quota/fetch` 发现并汇总其他支持标准配额的第三方插件（如 Kiro、MiniMax、Fireworks 等），无需修改插件代码。
- **可配置缓存与高频聚合保护**
  - 通过 `cache-ttl`（支持 `"5m"`、`"15m"`、纯秒数 `300` 或 `"0s"` 关闭）或 `cache-ttl-seconds` 灵活控制缓存有效期；在 TTL 内重复查询直接返回内存快照，**不重复请求上游接口**。
  - 响应 JSON 内置 `cache.hit`、`cache.ttl_seconds`、`cache.age_seconds`、`cache.remaining_seconds`、`cache.expires_at`，同时返回标准响应头 `X-Quota-Cache: HIT|MISS`、`X-Quota-Cache-Age`、`X-Quota-Cache-TTL`。
  - 内置并发 Singleflight 去重、强制刷新冷却保护（`refresh-cooldown`）、默认跳过已禁用凭证（**绝不对禁用凭证发上游请求**）并自动过滤噪声状态文件（如 `plugin-state.json`）。
  - **严格脱敏**：绝不返回 `access_token`、`refresh_token`、`api_key`、`id_token`、Cookie 或原始邮箱（默认匿名序号标签）。
- **全 6 平台预编译发行包**
  - GitHub Releases 提供完整 6 平台预编译归档与 `checksums.txt`：`linux_amd64`、`linux_arm64`、`darwin_amd64`、`darwin_arm64`、`windows_amd64`、`windows_arm64`。

---

## 前置条件

- 支持原生插件的 **CLIProxyAPI**（CGO 构建，管理接口响应头包含 `X-CPA-SUPPORT-PLUGIN: 1`，推荐 `v8.0+`）
- `config.yaml` 中开启 `plugins.enabled: true`

---

## 安装与配置

### 1. 通过商店安装或手动放置动态库

- **插件商店安装**：待官方商店合入后可直接在 CPA 管理面板的 Plugins Store 搜索 `CPA Quota Hub` 一键安装；亦可临时在 `plugins.store-sources` 中追加本仓库单插件源：
  ```yaml
  plugins:
    enabled: true
    store-sources:
      - "https://raw.githubusercontent.com/daizhonggeng/cpa-quota-hub/main/registry.json"
  ```
- **手动安装**：从 [GitHub Releases](https://github.com/daizhonggeng/cpa-quota-hub/releases) 下载对应平台压缩包解压，将动态库放到 CPA 插件目录：
  ```text
  <cliproxyapi>/plugins/linux/amd64/cpa-quota-hub.so
  <cliproxyapi>/plugins/linux/arm64/cpa-quota-hub.so
  <cliproxyapi>/plugins/darwin/amd64/cpa-quota-hub.dylib
  <cliproxyapi>/plugins/darwin/arm64/cpa-quota-hub.dylib
  <cliproxyapi>/plugins/windows/amd64/cpa-quota-hub.dll
  <cliproxyapi>/plugins/windows/arm64/cpa-quota-hub.dll
  ```

### 2. 在 `config.yaml` 中配置

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-quota-hub:
      enabled: true
      instance-id: "oracle-osaka-arm"
      instance-label: "Oracle Osaka ARM"
      # 缓存有效期：支持 Go 时长（如 "5m"、"15m"）或纯秒数（如 300）；设为 "0s" 可禁用缓存
      cache-ttl: "5m"
      refresh-cooldown: "30s"
      request-timeout: "20s"
      max-concurrency: 6
      include-disabled: false
      include-models: true
      expose-identity: false
      enable-dynamic-bridge: true
      # 可选：额外二次校验 X-Quota-Token（留空则仅依赖 CPA Management Key）
      # api-tokens:
      #   - "sha256:64位hex摘要"
      # management-base-url: "http://127.0.0.1:8317"
      # internal-management-key: "<local-cpa-management-key>"
```

---

## API 接口说明

所有动态接口均受 CLIProxyAPI Management Key 保护（请求头 `Authorization: Bearer <CPA_MANAGEMENT_KEY>` 或 `X-Management-Key: <CPA_MANAGEMENT_KEY>`）。若配置了 `api-tokens`，需同时携带 `X-Quota-Token: <TOKEN>`。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/v0/management/plugins/cpa-quota-hub/v1/quotas` | 完整脱敏额度（`summary` + `accounts`），支持 `?channel=codex,opencode-go`、`?include_models=false`、`?include_disabled=true`、`?include_requests=true`、`?refresh=true` |
| `GET` | `/v0/management/plugins/cpa-quota-hub/v1/summary` | 轻量按渠道汇总视图（仅返回 `summary.by_channel`，适合高频轮询聚合） |
| `GET` | `/v0/management/plugins/cpa-quota-hub/v1/status` | 插件运行状态、缓存命中/剩余时间与支持的渠道清单 |
| `POST` | `/v0/management/plugins/cpa-quota-hub/v1/refresh` | 强制刷新缓存并返回最新全量额度（受 `refresh-cooldown` 保护） |
| `GET` | `/v0/resource/plugins/cpa-quota-hub/panel` | 静态可视化面板页面（纯 HTML，前端直连上述管理接口） |

### 按账号查看请求统计

给 `GET /quotas` 或 `POST /refresh` 添加 `include_requests=true`，即可在同一次响应中获取额度和请求统计。默认省略统计字段。沿用原有管理鉴权、渠道和禁用账号筛选。只读代理需转发查询参数。

```bash
curl -H "Authorization: Bearer <CPA_MANAGEMENT_KEY>" \
  "https://your-cpa-host/v0/management/plugins/cpa-quota-hub/v1/quotas?include_requests=true"
```

`accounts[]` 中的账号示例（节选）：

```json
{
  "auth_index": "example-index",
  "channel": "codex",
  "request_stats": {
    "fetched_at": "2026-12-24T01:43:00Z",
    "success": 126,
    "failed": 3,
    "recent_requests": [
      { "time": "01:30-01:40", "success": 0, "failed": 0 },
      { "time": "01:40-01:50", "success": 12, "failed": 1 }
    ]
  }
}
```

- `success` 和 `failed` 为 CPA 宿主报告的账号级计数。成功率按 `success / (success + failed) × 100%` 计算，两项均为零时显示为空闲。
- `recent_requests` 按宿主顺序保留各时段的成功和失败次数，`time` 使用宿主本地时间标签。计算区间成功率时，先分别汇总区间内的成功和失败次数，再按上式计算。
- 额度扫描复用 `host.auth.list` 的结果。额度缓存命中时，统计样本满 30 秒后由下一次带参数的请求重新读取宿主列表。统计更新只读取本机数据，额度过期或强制刷新仍按原有策略查询上游。
- `request_stats.fetched_at` 是统计采样时间。顶层 `fetched_at`、`cache` 和 `X-Quota-Cache` 描述额度快照。宿主仅提供计数时省略 `recent_requests`。缺少统计、账号已移除或宿主列表刷新失败时，省略相应的 `request_stats`，调用方应显示为暂无数据。

### 调用示例

```bash
curl -i -H "Authorization: Bearer <CPA_MANAGEMENT_KEY>" \
  "https://your-cpa-host/v0/management/plugins/cpa-quota-hub/v1/summary"
```

响应头会附带缓存命中信息：

```http
X-Quota-Cache: HIT
X-Quota-Cache-Age: 42
X-Quota-Cache-TTL: 300
```

响应 JSON 示例：

```json
{
  "schema_version": "1.0",
  "plugin": { "id": "cpa-quota-hub", "name": "CPA Quota Hub", "version": "0.4.0" },
  "instance": { "id": "oracle-osaka-arm", "label": "Oracle Osaka ARM" },
  "auth_mode": "management_key",
  "fetched_at": "2026-12-24T01:40:00Z",
  "cache": {
    "hit": true,
    "ttl_seconds": 300,
    "age_seconds": 42,
    "remaining_seconds": 258,
    "expires_at": "2026-12-24T01:45:00Z"
  },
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

---

## 外部多节点最小权限只读代理（推荐模式）

如果外部聚合器只需要只读额度、不希望把 CPA Management Key 下发给聚合器，可在前置反向代理（如 Nginx）中仅暴露两个只读 `GET` 路径，由反向代理校验独立只读 Token 后向本机 CPA 注入 Management Key：

```nginx
location ~ ^/quota-hub/(quotas|summary|status)$ {
    limit_except GET { deny all; }
    if ($http_x_quota_token != "your-random-readonly-token") { return 401; }
    proxy_pass http://127.0.0.1:8317/v0/management/plugins/cpa-quota-hub/v1/$1$is_args$args;
    proxy_set_header Authorization "Bearer YOUR_CPA_MANAGEMENT_KEY";
}
```

这样既完全遵守 CPA 插件安全边界，又实现了外部多节点聚合器的最小权限只读访问。

## License

MIT

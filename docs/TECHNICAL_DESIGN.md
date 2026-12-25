# OlyTheaterRelay 技术架构与安全设计文档

| 属性 | 内容 |
| --- | --- |
| 服务名称 | **OlyTheaterRelay** |
| 运行平台 | Cloudflare Workers（TypeScript / ES Modules） |
| 关联客户端 | `OlyTheater`（macOS 首发，预留 iOS / iPadOS / visionOS） |
| 核心组件 | Cloudflare Workers + Edge Cache (`caches.default`) + Workers KV + Durable Objects（Nonce 防重放）+ Rate Limiting |
| 文档状态 | 设计定稿（仅文档阶段，暂未开始编码） |

---

## 1. 总体请求处理管线

为同时满足 **“严格防重放（每个请求都有唯一 Nonce/时间戳/签名）”** 与 **“极高缓存命中率（所有用户共享同一份缓存）”** 这两个看似矛盾的目标，Worker 必须严格按以下顺序执行，**将鉴权层与缓存层彻底解耦**：

```text
客户端请求 (携带 X-Oly-Key-Id / Timestamp / Nonce / Client-Id / Signature)
   │
   ▼
[1. 边缘基础过滤] ── 非 GET / 非白名单路径 / 超长 URL ──▶ 403 / 405
   │
   ▼
[2. 速率限制] ────── 按 CF-Connecting-IP & X-Oly-Client-Id ──▶ 429
   │
   ▼
[3. 签名与防重放校验]
   ├─ 时间窗口检查 (|now - ts| <= 60s) ── 超窗 ──▶ 401 (ERR_TIMESTAMP_EXPIRED + Server Time)
   ├─ HMAC-SHA256 验签 (支持主/备双密钥) ─ 失败 ──▶ 401 (ERR_INVALID_SIGNATURE)
   └─ 分片 Durable Object 一次性 Nonce 去重 ─ 重复 ──▶ 401 (ERR_NONCE_REPLAYED)
   │
   ▼  【鉴权通过后，彻底剥离所有 X-Oly-* 鉴权头与设备标识】
[4. 构造规范缓存键 (Canonical Cache Key)]
   └─ 仅保留白名单路径 + 标准化语言 + 字典序排序的白名单 Query 参数
   │
   ▼
[5. 多级缓存查询]
   ├─ L1: Cloudflare Edge Cache (caches.default) ── HIT ──▶ 立即返回 (X-Oly-Cache: HIT-EDGE)
   ├─ L2: Cloudflare KV (仅热点 JSON 路由) ─────── HIT ──▶ 回填 L1 并返回 (X-Oly-Cache: HIT-KV)
   └─ MISS / Stale ──▶ 注入环境变量 TMDB_READ_ACCESS_TOKEN 请求上游 TMDB
                         ├─ 200 OK ──▶ ctx.waitUntil() 异步写入 L1 & L2，返回客户端
                         ├─ 404    ──▶ 短时负缓存 (5 分钟) 防穿透
                         └─ 429/5xx ─▶ 优先降级返回过期旧缓存 (Stale-If-Error)，否则透传错误
```

---

## 2. 路由与参数白名单设计

Worker **绝不做无限制全路径透明反代**，仅允许 `OlyTheater` 业务所需的只读 `GET` 接口，避免被利用刷取非业务接口或写入操作。

### 2.1 JSON 目录接口（`/v1/tmdb/*`）

| 路由模式 | 对应 TMDB v3 路径 | 用途 |
| --- | --- | --- |
| `GET /v1/tmdb/configuration` | `/3/configuration` | 图片基础配置与支持语言 |
| `GET /v1/tmdb/genre/{movie\|tv}/list` | `/3/genre/{type}/list` | 电影/剧集类型字典 |
| `GET /v1/tmdb/trending/{all\|movie\|tv}/{day\|week}` | `/3/trending/{type}/{window}` | 首页趋势榜 |
| `GET /v1/tmdb/movie/{popular\|top_rated\|now_playing\|upcoming}` | `/3/movie/{list}` | 电影榜单 |
| `GET /v1/tmdb/tv/{popular\|top_rated\|on_the_air\|airing_today}` | `/3/tv/{list}` | 剧集榜单 |
| `GET /v1/tmdb/discover/{movie\|tv}` | `/3/discover/{type}` | 完整电影/剧集库多维筛选 |
| `GET /v1/tmdb/movie/{id}` | `/3/movie/{id}` | 电影详情（支持白名单 `append_to_response`） |
| `GET /v1/tmdb/tv/{id}` | `/3/tv/{id}` | 剧集详情 |
| `GET /v1/tmdb/tv/{id}/season/{season_number}` | `/3/tv/{id}/season/{n}` | 季与分集详情 |
| `GET /v1/tmdb/collection/{id}` | `/3/collection/{id}` | 系列合集详情 |
| `GET /v1/tmdb/person/{id}` | `/3/person/{id}` | 人物详情与作品集 |
| `GET /v1/tmdb/person/{id}/combined_credits` | `/3/person/{id}/combined_credits` | 人物全部电影与剧集作品集 |
| `GET /v1/tmdb/search/{multi\|movie\|tv\|person\|collection}` | `/3/search/{type}` | 全局搜索 |
| `GET /v1/tmdb/find/{external_id}` | `/3/find/{external_id}` | IMDb ID 反查 TMDB ID |

- **路径参数校验**：`{id}` 与 `{season_number}` 必须匹配 `^\d{1,9}$`；`{external_id}` 必须匹配 `^(tt\d{5,12}|\d{1,9})$`。
- **禁止方法**：所有 `POST` / `PUT` / `PATCH` / `DELETE` 一律返回 `405 Method Not Allowed`。

### 2.2 图片加速接口（`/v1/img/{size}/{file}`）

- **允许尺寸白名单**：`w185`、`w342`、`w500`、`w780`、`w1280`（**显式禁止 `original` 原图**，杜绝大体积带宽被刷）。
- **文件名严格校验**：`{file}` 必须匹配 `^[A-Za-z0-9_-]{10,64}\.(jpg|png|webp)$`，杜绝路径穿越与任意文件探测。
- **上游映射**：转发至 `https://image.tmdb.org/t/p/{size}/{file}`。

### 2.3 健康检查（`/health`）

- `GET /health`：无需签名，返回 `{"status":"ok","ts":<unix_seconds>}`（可用于客户端探测延迟与同步时钟基准）。

---

## 3. 缓存架构与高命中率优化策略

### 3.1 规范化缓存键（Canonical Cache Key）—— 命中率核心

不同用户设备、不同地区设置、不同参数顺序会导致同一资源产生大量重复缓存键。Worker 必须在构造缓存键前执行 **6 项规范化**：

1. **彻底剥离鉴权与设备信息**：缓存键与 `X-Oly-*` 头、`User-Agent`、`CF-Connecting-IP` 完全无关；内部构造虚拟规范 URL：`https://cache.olytheater.internal/v1/tmdb/{path}?{canonicalQuery}`。
2. **查询参数白名单过滤**：丢弃所有非白名单 Query 参数（彻底免疫攻击者通过 `?_=random` 穿透缓存）。
3. **参数键字典序排序**：`?page=1&language=zh-CN` 与 `?language=zh-CN&page=1` 归一化为同一个键。
4. **语言代码归一化（Language Bucketing）**：
   - 将客户端可能传来的变体收敛到有限标准集合（如 `zh-Hans` / `zh-Hans-CN` / `zh-CN` → 统一归一为 `zh-CN`；`zh-Hant` / `zh-TW` / `zh-HK` → `zh-TW`；`en` / `en-GB` / `en-US` → `en-US`；其余回落 `en-US` 或白名单 12 语言）。
   - **效果**：避免几十种 locale 变体把缓存切碎，命中率直接提升 3~5 倍。
5. **复合参数值排序与去重**：
   - `append_to_response=videos,credits,images` 归一化为 `append_to_response=credits,images,videos`（并限制仅允许白名单子字段：`credits,combined_credits,movie_credits,tv_credits,images,videos,external_ids,recommendations,similar,release_dates,content_ratings`）；
   - `with_genres=878,28` 归一化为 `with_genres=28,878`；
   - `query` 搜索词执行 `trim()` + 连续空格折叠 + 小写化。
6. **默认值显式归一与翻页上限**：
   - `include_adult` 固定强制为 `false`（不接收外部覆盖）；
   - `page` 默认归一为 `1`，上限限制为 `500`；
   - `region` 仅接受 ISO 3166-1 两位大写字母。

### 3.2 三级缓存协同机制

| 层级 | 存储介质 | 适用范围 | 作用与特点 |
| --- | --- | --- | --- |
| **L0（客户端本地）** | `OlyTheater` 内存 + 磁盘缓存 | 全部 JSON 与海报图片 | 减少客户端重复发请求，海报墙二次进入零网络耗时 |
| **L1（边缘 PoP 缓存）** | Cloudflare `caches.default` | 全部 JSON 与全部图片 | 免费、无限流量、同机房毫秒级命中；缺点是按 Cloudflare PoP 隔离 |
| **L2（全球共享热缓存）** | Cloudflare Workers KV | **仅高复用 JSON 路由**（榜单/详情/类型/配置，不存图片与长尾搜索） | 解决冷门 PoP 未命中问题：香港用户刚刷过的《沙丘 2》详情，新加坡/东京/美国用户立刻命中 KV 并回填当地 L1，全球总命中率轻松达 **95%+** |

> **为什么图片不进 KV？**
> KV 按写入次数与存储容量计费且不适合大二进制。图片走 `fetch(upstream, { cf: { cacheEverything: true, cacheTtl: 2592000 } })` + L1 `caches.default` + 响应头 `Cache-Control: public, max-age=2592000, immutable`，由 Cloudflare 全球 CDN 静态缓存直接承载，成本几乎为零。

### 3.3 分级 TTL 与 SWR（Stale-While-Revalidate）策略表

| 路由类别 | L1 Edge TTL | L2 KV TTL | SWR 宽限期 | 说明 |
| --- | --- | --- | --- | --- |
| `/configuration`、`/genre/*` | 7 天 | 30 天 | 24 小时 | 几乎不变的基础字典 |
| `/trending/*` | 2 小时 | 4 小时 | 1 小时 | 首页高频热点，兼顾实时性与极高命中 |
| `/movie/{popular\|top_rated\|now_playing\|upcoming}`、`/tv/{popular\|...}` | 3 小时 | 6 小时 | 1 小时 | 榜单类接口 |
| `/discover/*`（`page <= 5`） | 2 小时 | 4 小时 | 1 小时 | 前 5 页高频翻页走 L1+L2 |
| `/discover/*`（`page > 5`） | 1 小时 | 不写 KV | 30 分钟 | 长尾翻页仅走 L1，节约 KV 写入配额 |
| `/movie/{id}`、`/tv/{id}`、`/collection/{id}`、`/person/{id}`、`/person/{id}/combined_credits` | 24 小时 | 7 天 | 12 小时 | 详情页复用度极高，TMDB 变更频率低 |
| `/tv/{id}/season/{n}` | 12 小时 | 3 天 | 6 小时 | 连载剧可能更新新集，TTL 略短于电影 |
| `/search/*`、`/find/*` | 15 分钟 | 不写 KV | 10 分钟 | 长尾输入分散，仅走 L1 即可 |
| 图片 `/v1/img/{size}/{file}` | 30 天 | 不写 KV | — | TMDB 图片路径含哈希且不可变，设置 `immutable` |
| 上游 `404 Not Found` | 5 分钟 | 不写 KV | — | 负缓存，防止无效 ID 持续穿透打爆 TMDB |
| 上游 `429` / `5xx` | **不缓存** | **不覆盖** | 触发 Stale-If-Error | 如有过期旧缓存，直接返回旧缓存保活 |

**SWR 实现细节**：
- 写入 L2 KV 时，在 `metadata` 中记录 `{ freshUntil: number, staleUntil: number }`（KV 的 `expirationTtl` 设为 `staleUntil`）。
- 请求命中 KV 时：
  - 若 `now < freshUntil`：直接返回，零上游请求；
  - 若 `freshUntil <= now < staleUntil`：立即把旧数据返回给客户端（毫秒级），同时通过 `ctx.waitUntil(refreshUpstream(...))` 在后台静默刷新回写 L1 与 L2。

---

## 4. 环境变量与密钥管理

严格区分**非敏感配置（写入 `wrangler.jsonc`）**与**敏感密钥（仅通过 `wrangler secret put` 注入加密环境变量）**：

### 4.1 环境变量清单

| 变量名 | 类型 | 存储方式 | 说明 |
| --- | --- | --- | --- |
| `TMDB_READ_ACCESS_TOKEN` | Secret | `wrangler secret put` | TMDB API v3 Read Access Token（Bearer JWT），仅在转发上游时注入 `Authorization: Bearer ...` |
| `SIGNING_SECRET_CURRENT` | Secret | `wrangler secret put` | 当前生效的客户端 HMAC-SHA256 签名密钥（至少 32 字节随机熵，Hex/Base64） |
| `SIGNING_SECRET_PREVIOUS` | Secret | `wrangler secret put` | 上一版本签名密钥（可选），用于 App 发版期间无缝双密钥轮换 |
| `SIGNING_KEY_ID_CURRENT` | Var | `wrangler.jsonc` | 当前密钥版本标识，如 `"v1"` |
| `SIGNING_KEY_ID_PREVIOUS` | Var | `wrangler.jsonc` | 旧密钥版本标识，如 `"v0"`（未轮换时留空） |
| `IMG_TOKEN_SECRET` | Secret | `wrangler secret put` | 图片短时效票据签发密钥（与 API 签名密钥隔离） |
| `MAX_TIMESTAMP_SKEW_SECONDS` | Var | `wrangler.jsonc` | 允许的客户端时间偏移窗口，默认 `"60"`（±60 秒） |
| `NONCE_SHARD_COUNT` | Var | `wrangler.jsonc` | Nonce Durable Object 分片数，默认 `"16"` |
| `KV_CACHE_ENABLED` | Var | `wrangler.jsonc` | 是否启用 L2 KV 缓存（`"true"` / `"false"`），方便降级止损 |
| `ENVIRONMENT` | Var | `wrangler.jsonc` | `"production"` / `"staging"` |

### 4.2 `wrangler.jsonc` 参考配置规划

```jsonc
{
  "$schema": "node_modules/wrangler/config-schema.json",
  "name": "olytheater-relay",
  "main": "src/index.ts",
  "compatibility_date": "2026-12-01",
  "observability": {
    "enabled": true
  },
  "vars": {
    "ENVIRONMENT": "production",
    "SIGNING_KEY_ID_CURRENT": "v1",
    "SIGNING_KEY_ID_PREVIOUS": "",
    "MAX_TIMESTAMP_SKEW_SECONDS": "60",
    "NONCE_SHARD_COUNT": "16",
    "KV_CACHE_ENABLED": "true"
  },
  "kv_namespaces": [
    {
      "binding": "CATALOG_KV",
      "id": "<prod-kv-namespace-id>"
    }
  ],
  "durable_objects": {
    "bindings": [
      {
        "name": "NONCE_GUARD",
        "class_name": "NonceGuardDO"
      }
    ]
  },
  "migrations": [
    {
      "tag": "v1",
      "new_classes": ["NonceGuardDO"]
    }
  ],
  "unsafe": {
    "bindings": [
      {
        "name": "API_RATE_LIMITER",
        "type": "ratelimit",
        "namespace_id": "1001",
        "simple": { "limit": 120, "period": 60 }
      },
      {
        "name": "IMG_RATE_LIMITER",
        "type": "ratelimit",
        "namespace_id": "1002",
        "simple": { "limit": 300, "period": 60 }
      }
    ]
  }
}
```

> 本地开发时密钥统一放在被 `.gitignore` 忽略的 `.dev.vars` 中，严禁提交到 Git 仓库。

---

## 5. 防重放与防偷流量安全架构

### 5.1 威胁模型分析

| 威胁场景 | 攻击方式 | 本方案防线 |
| --- | --- | --- |
| **抓包原样重放（Replay Attack）** | 用 Proxyman/Charles 抓取一次合法请求，脚本循环重放消耗流量 | 时间窗校验（±60s）+ **Durable Object 一次性 Nonce 强一致去重**，同一请求第 2 次直接返回 `401` |
| **篡改参数盗刷** | 抓取合法签名后修改 `path` 或 `query` 请求其他影片/搜索 | `METHOD + PATH + SORTED_QUERY + TS + NONCE + CLIENT_ID` 全量参与 HMAC-SHA256，改任意字节即验签失败 |
| **把中转当免费公共图床** | 外站或脚本直接引用 `https://relay.xxx/v1/img/...` 盗刷海报流量 | 强制要求合法签名或短时效图片票据 + 图片尺寸白名单（禁 `original`）+ 图片限流 |
| **缓存穿透 / 恶意刷随机参数** | 附加随机 Query 或高频枚举无效 ID 打穿 TMDB 429 | 严格路径/参数白名单 + 无效参数丢弃 + 404 负缓存 + IP/Client 双维度限流 |
| **客户端逆向提取静态密钥** | 反编译二进制提取 `SIGNING_SECRET` | **诚实边界**：任何静态内嵌密钥在理论上均可被高级逆向提取。本方案通过密钥混淆 + 双密钥轮换 + 限流兜底，并在 V1.5 预留 **Apple App Attest / DeviceCheck** 升级路径实现设备级动态密钥签发 |

### 5.2 API 请求签名与防重放（`/v1/tmdb/*`）

1. **必备请求头**：
   - `X-Oly-Key-Id`：密钥版本号（如 `v1`）
   - `X-Oly-Timestamp`：客户端当前 Unix 时间戳（秒，整数）
   - `X-Oly-Nonce`：单次请求随机唯一值（推荐 UUIDv4 或 16 字节小写 Hex，长度 `16..64`）
   - `X-Oly-Client-Id`：客户端安装实例唯一 UUID（持久化在客户端 Keychain，用于分片与限流）
   - `X-Oly-Signature`：Base64URL（无填充）编码的 HMAC-SHA256 签名
2. **规范签名串（Canonical String）**：
   ```text
   {METHOD}\n
   {PATH}\n
   {CANONICAL_SORTED_QUERY}\n
   {TIMESTAMP}\n
   {NONCE}\n
   {CLIENT_ID}
   ```
3. **验证步骤**：
   - **Step A（时间窗口）**：检查 `|serverNow - timestamp| <= MAX_TIMESTAMP_SKEW_SECONDS`（默认 60s）。超窗返回 `401` + `ERR_TIMESTAMP_EXPIRED` + `X-Oly-Server-Time: <serverNow>`，客户端据此自动校准本地时钟偏移后重试一次。
   - **Step B（常量时间 HMAC 验签）**：根据 `X-Oly-Key-Id` 查找 `SIGNING_SECRET_CURRENT` 或 `SIGNING_SECRET_PREVIOUS`，使用 Web Crypto `crypto.subtle.verify("HMAC", key, sigBytes, payloadBytes)` 完成常量时间比对，防止时序侧信道攻击。
   - **Step C（强一致 Nonce 去重 — `NonceGuardDO`）**：
     - **为什么不用 KV 做 Nonce 去重？** KV 是最终一致性（多节点间延迟可达数十秒），无法阻止同一秒内的并发重放；且 KV 免费额度仅 1,000 次写入/天，高频写入成本高。
     - **为什么用分片 Durable Object（`NonceGuardDO`）？**
       - 根据 `hash(clientId) % NONCE_SHARD_COUNT`（默认 16 分片）路由到对应 DO 实例；
       - DO 内部维护纯内存 `Map<string, number>`（key = `${clientId}:${nonce}`，value = `expiresAt = now + 2 * skewWindow`），**零磁盘写入开销、强一致、原子检查并写入**；
       - 每次调用顺手惰性清理过期条目（并设置上限保护防内存膨胀）；
       - 若 key 已存在，立即返回 `replayed: true` → Worker 拒绝并返回 `401 (ERR_NONCE_REPLAYED)`。

### 5.3 图片请求防护策略（`/v1/img/*`）

单页海报墙可能同时并发加载 30~50 张海报，如果每张图片都穿透 DO 做一次性 Nonce 校验，既增加延迟也放大 DO 调用量。因此图片接口采用 **“短时效图片票据 + 路径绑定签名”** 的差异化策略：

- **方案（推荐，兼顾安全与极速加载）**：
  1. 方案 A（V1.0 极简）：图片请求复用与 API 相同的 `X-Oly-*` 签名头与时间窗校验（`±60s`），但 **Nonce 去重仅在 L1 边缘内存/Cache 轻量校验或跳过 DO**，配合严格的 `IMG_RATE_LIMITER`（单 IP/客户端 300 次/分钟）与尺寸白名单。抓包者在 60s 后链接即作废，且无法篡改图片路径或刷取 `original` 原图。
  2. 方案 B（V1.5 进阶，支持标准 `URLCache` / `AsyncImage` 友好）：客户端通过已签名的 `GET /v1/auth/image-token` 换取一个 30 分钟有效的绑定 `clientId` 的短期 Token，图片 URL 或 Header 携带该 Token；Worker 验签通过后放行并命中全球 CDN 边缘缓存。

### 5.4 V1.5 安全演进：Apple App Attest 升级预留

若未来 `OlyTheater` 用户规模扩大，面临专业逆向者提取静态 `SIGNING_SECRET` 的风险，可在现有签名框架上**零破坏升级**：
1. 客户端通过 Apple `DCAppAttestService` 向 `/v1/auth/attest` 提交硬件级证明；
2. Worker 验证 Apple 证书链后，为该设备签发独立的短期对称密钥（存 Durable Object，有效期 24 小时）与 `X-Oly-Key-Id: dev_<deviceId>`；
3. 后续所有请求仍沿用完全相同的 HMAC + Timestamp + Nonce 签名协议，只是密钥从“全局应用密钥”升级为“一机一密动态密钥”。

---

## 6. 观测、告警与成本估算

### 6.1 诊断响应头（脱敏安全）

每个响应均附加轻量诊断头，便于客户端排查命中率与延迟：
- `X-Oly-Cache`：`HIT-EDGE` | `HIT-KV` | `STALE-KV` | `MISS` | `BYPASS`
- `X-Oly-Server-Time`：服务端当前 Unix 秒时间戳
- `X-Oly-Request-Id`：Cloudflare Ray ID（用于日志关联）

> 日志严禁打印 `TMDB_READ_ACCESS_TOKEN`、`SIGNING_SECRET_*` 与完整 `Authorization` 头。

### 6.2 成本估算（Cloudflare Workers Paid Plan $5/月）

以 **10,000 DAU**（每人每天约 15 次 API 请求 + 40 次未命中本地磁盘的海报图片请求）为例：
- **月 API 请求量**：`10,000 × 15 × 30 = 450 万次`（包含在 $5/月 1,000 万次 Workers 额度内）。
- **月 KV 读写**：L1 命中率约 70%~80%，穿透到 L2 KV 约 100 万次读（在 1,000 万次/月免费额度内），KV 写入仅热点回源约 5~10 万次/月（在 100 万次/月免费额度内）。
- **月 Durable Object 调用**：450 万次轻量内存校验（计费约 `$0.70/月`，内存占用极低）。
- **图片流量**：Cloudflare Workers 静态出站免带宽费，命中 CDN 边缘缓存成本几乎为 0。
- **总计**：在 1 万 DAU 规模下，月度总运维成本预计控制在 **$5 ~ $10 / 月**。

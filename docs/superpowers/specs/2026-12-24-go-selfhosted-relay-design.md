# OlyTheaterRelay Go 自托管版设计规格

日期：2026-12-24
状态：已确认
依据：`docs/TECHNICAL_DESIGN.md`、`docs/CLIENT_INTEGRATION.md`

## 1. 目标与约束

- 用 Go 实现与 `TECHNICAL_DESIGN.md` 协议兼容的 TMDB 只读中转服务，部署在自有服务器（systemd + 单二进制）。
- 仅使用 Go 标准库，零第三方依赖。
- 存储方案：纯内存 + 本地磁盘持久化（无 Redis 等外部组件）。
- 图片走本地磁盘缓存。
- 交付形式：可执行二进制 + systemd unit（不提供 Docker）。
- 附带一个公开的「服务门户 / 接入文档页」，随二进制内嵌。

## 2. 架构映射

| 原 Cloudflare 组件 | Go 单机实现 |
| --- | --- |
| L1 Edge Cache | 进程内 LRU 内存缓存（JSON） |
| L2 KV | 本地磁盘 JSON 缓存 `data/cache/json/`，启动扫描恢复 |
| Durable Object Nonce 去重 | 进程内 `map[clientId:nonce]expiresAt` + 互斥锁 + 容量上限 |
| Rate Limiting binding | 进程内固定窗口限流（IP / ClientId 双维度） |
| CDN 图片缓存 | 本地磁盘图片缓存 `data/cache/images/{size}/{file}`，字节上限 LRU 淘汰 |

## 3. 模块划分

- `cmd/relay`：入口、配置加载、优雅关闭。
- `internal/config`：环境变量 + 可选 env 文件（`.env` / `.dev.vars`），真实环境变量优先。
- `internal/canonical`：路径白名单解析、Query 规范化、语言归一、缓存键与 TTL 策略、签名规范 Query。
- `internal/auth`：时间窗、HMAC-SHA256 常量时间验签、主/备双密钥、Nonce 去重（图片路由跳过 Nonce）。
- `internal/ratelimit`：固定窗口限流器。
- `internal/cache`：JSON 内存 LRU + 磁盘持久化（原子写入），保留过期条目以支持 Stale-If-Error。
- `internal/imagecache`：图片磁盘缓存与 LRU 淘汰。
- `internal/upstream`：TMDB v3 JSON / 图片上游客户端。
- `internal/relay`：JSON 中转编排（singleflight 合并回源、SWR 后台刷新、404 负缓存、错误降级）。
- `internal/httpapi`：路由分发、限流/鉴权管线、统一错误 JSON、诊断响应头、内嵌门户页。
- `web`：`index.html`、`style.css`、`app.js`（`go:embed`）。

## 4. 请求管线

1. `/health`、`/` 与 `/assets/*` 直接放行（公开）。
2. 非 GET → `405`；超长 URL → `414`；非 `/v1/tmdb/*` 或 `/v1/img/*` → `403 ERR_PATH_NOT_ALLOWED`。
3. 路径白名单与参数格式校验（不合法 → `403`）。
4. 限流：IP 与 `X-Oly-Client-Id` 双维度，超限 → `429 ERR_RATE_LIMITED` + `Retry-After`。
5. 鉴权：时间窗（±`MAX_TIMESTAMP_SKEW_SECONDS`，默认 60s）→ 验签 → Nonce 去重（仅 JSON 路由）。
6. 构造规范缓存键（剥离全部鉴权/设备信息）并查询缓存/回源。
7. 响应附加 `X-Oly-Server-Time`、`X-Oly-Request-Id`、`X-Oly-Cache`。

## 5. 规范化规则

- 路径参数：`{id}`、`{season_number}` 匹配 `^\d{1,9}$`；`{external_id}` 匹配 `^(tt\d{5,12}|\d{1,9})$`。
- Query 白名单过滤，未知参数丢弃。
- 参数键字典序排序，RFC 3986 编码。
- 语言归一：`zh*` → `zh-CN`（Hant/TW/HK/MO → `zh-TW`）；`en*` → `en-US`；`ja`→`ja-JP`；`ko`→`ko-KR`；`fr`→`fr-FR`；`de`→`de-DE`；`es`→`es-ES`；`it`→`it-IT`；`pt`→`pt-BR`；`ru`→`ru-RU`；`hi`→`hi-IN`；其余回落 `en-US`。
- `append_to_response` 限定子字段白名单并排序去重；`with_genres` 等逗号列表排序去重。
- `query` 执行 `trim` + 连续空白折叠 + 小写化。
- `include_adult` 在支持的路由强制为 `false`；`page` 默认 1、范围 1..500；`region` 必须 `^[A-Z]{2}$`，非法丢弃。
- 签名用 Query 不做白名单过滤（客户端对原始 Query 签名），仅排序与编码。

## 6. 缓存与 TTL

| 路由类别 | fresh | staleUntil | 落盘 |
| --- | --- | --- | --- |
| configuration / genre | 7d | 31d | 是 |
| trending | 2h | 5h | 是 |
| 榜单 movie/tv list | 3h | 7h | 是 |
| discover page<=5 | 2h | 5h | 是 |
| discover page>5 | 1h | 1.5h | 否 |
| 详情 / collection / person | 24h | 7d12h | 是 |
| season | 12h | 3d6h | 是 |
| search / find | 15m | 25m | 否 |
| 上游 404 负缓存 | 5m | 5m | 否 |

- 命中 fresh：`HIT-MEM` / `HIT-DISK`。
- 命中 stale（`freshUntil <= now < staleUntil`）：立即返回 `STALE`，同时后台单飞刷新。
- 上游失败（429/5xx/超时）：若存在旧条目（含已过期）则返回旧数据并标记 `STALE`，否则透传错误（429 → `ERR_RATE_LIMITED`，其余 → `502/504 ERR_UPSTREAM_UNAVAILABLE`）。
- 图片：`Cache-Control: public, max-age=2592000, immutable`，支持条件请求；未命中流式回源并原子落盘。

## 7. 前端门户

- `GET /` 单页门户：Hero + 实时 `/health` 状态、三档模式说明、签名协议与 Swift/curl 示例、路由表、图片尺寸表、错误码表、TMDB 署名。
- 深色影院风格，响应式，无外部资源依赖。

## 8. 配置项

`LISTEN_ADDR`、`DATA_DIR`、`TMDB_READ_ACCESS_TOKEN`、`TMDB_API_BASE`、`TMDB_IMAGE_BASE`、`SIGNING_SECRET_CURRENT`、`SIGNING_SECRET_PREVIOUS`、`SIGNING_KEY_ID_CURRENT`、`SIGNING_KEY_ID_PREVIOUS`、`IMG_TOKEN_SECRET`（预留）、`MAX_TIMESTAMP_SKEW_SECONDS`、`KV_CACHE_ENABLED`、`ENVIRONMENT`、`CACHE_MAX_BYTES`、`DISK_JSON_CACHE_MAX_BYTES`、`IMAGE_CACHE_MAX_BYTES`、`RATE_LIMIT_API`、`RATE_LIMIT_IMG`、`RATE_LIMIT_WINDOW_SECONDS`、`UPSTREAM_TIMEOUT_SECONDS`、`MAX_URL_LENGTH`、`TRUST_PROXY`。

## 9. 测试策略

- 单元测试：canonical、auth、ratelimit、cache、imagecache、config。
- 集成测试：`httptest` 假 TMDB 上游，覆盖签名/重放/限流/缓存命中/SWR/降级/负缓存/图片缓存/门户页。

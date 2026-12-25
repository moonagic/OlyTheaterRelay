# OlyTheaterRelay

面向 `OlyTheater`（Swift 6 / Apple 平台）的 TMDB 只读中转服务。用 Go 实现，**单二进制、零第三方依赖**，部署在自己的服务器上。

- 严格防重放：时间窗（±60s）+ HMAC-SHA256 常量时间验签（主/备双密钥）+ 一次性 Nonce 去重
- 高命中缓存：内存 LRU + 本地磁盘 JSON 缓存，分级 TTL、SWR 后台刷新、singleflight 回源合并、Stale-If-Error 降级、404 负缓存
- 图片加速：尺寸白名单（禁止 `original`）、本地磁盘缓存、条件请求（ETag / 304）、流式回源
- 限流：IP 与 `X-Oly-Client-Id` 双维度
- 服务门户：`GET /` 内嵌接入文档页（实时 `/health` 状态、签名协议、路由与错误码），无需任何前端构建步骤

协议细节见 [`docs/TECHNICAL_DESIGN.md`](docs/TECHNICAL_DESIGN.md) 与 [`docs/CLIENT_INTEGRATION.md`](docs/CLIENT_INTEGRATION.md)。

## 快速开始

要求 Go 1.27+。

```bash
# 构建（前端门户页通过 go:embed 打进同一个二进制，无需携带 web/ 目录）
make build

# 配置（密钥自行生成）
cp .env.example .env
# 编辑 .env：填入 TMDB_READ_ACCESS_TOKEN，并生成 SIGNING_SECRET_CURRENT
# openssl rand -base64 48

# 运行（默认读取当前目录 .env，其次 .dev.vars；也可用 -env-file 指定）
make run
```

其他常用命令：`make test`、`make test-race`、`make vet`、`make check`、`make clean`、`make help`。也可直接用 `go build -trimpath -ldflags="-s -w" -o bin/olytheater-relay ./cmd/relay` 构建。

启动后：

- 门户与接入文档：`http://127.0.0.1:8787/`
- 健康检查：`http://127.0.0.1:8787/health`
- API：`http://127.0.0.1:8787/v1/tmdb/...` 与 `/v1/img/{size}/{file}`

## 配置项

所有配置均可通过环境变量或 env 文件设置（真实环境变量优先）。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LISTEN_ADDR` | `:8787` | 监听地址 |
| `DATA_DIR` | `./data` | 缓存数据目录（`cache/json` 与 `cache/images`） |
| `ENVIRONMENT` | `production` | 环境标识（仅日志） |
| `TMDB_READ_ACCESS_TOKEN` | 必填 | TMDB API v3 Read Access Token |
| `SIGNING_SECRET_CURRENT` | 必填 | 当前签名密钥（UTF-8 字节即 HMAC 密钥） |
| `SIGNING_KEY_ID_CURRENT` | `v1` | 当前密钥版本号 |
| `SIGNING_SECRET_PREVIOUS` | 空 | 上一版本签名密钥（轮换期可选） |
| `SIGNING_KEY_ID_PREVIOUS` | 空（设置时为 `v0`） | 上一版本密钥版本号 |
| `IMG_TOKEN_SECRET` | 空 | 预留，当前版本未使用 |
| `MAX_TIMESTAMP_SKEW_SECONDS` | `60` | 允许的时间偏差窗口 |
| `RATE_LIMIT_API` | `120` | 每窗口 JSON API 限流（按 IP 与 ClientId） |
| `RATE_LIMIT_IMG` | `300` | 每窗口图片接口限流 |
| `RATE_LIMIT_WINDOW_SECONDS` | `60` | 限流窗口秒数 |
| `MAX_URL_LENGTH` | `2048` | 超长 URL 返回 414 |
| `TRUST_PROXY` | `false` | 信任 `CF-Connecting-IP` / `X-Forwarded-For` 作为客户端 IP |
| `KV_CACHE_ENABLED` | `true` | 是否启用 JSON 磁盘缓存（L2） |
| `CACHE_MAX_BYTES` | `268435456` | JSON 内存缓存上限（字节） |
| `DISK_JSON_CACHE_MAX_BYTES` | `536870912` | JSON 磁盘缓存上限（字节） |
| `IMAGE_CACHE_MAX_BYTES` | `2147483648` | 图片磁盘缓存上限（字节） |
| `TMDB_API_BASE` | `https://api.themoviedb.org/3` | TMDB API 基址 |
| `TMDB_IMAGE_BASE` | `https://image.tmdb.org/t/p` | TMDB 图片基址 |
| `UPSTREAM_TIMEOUT_SECONDS` | `10` | 上游请求超时 |

## systemd 部署

完整部署文档（交叉编译、服务器初始化、反向代理、验证、升级回滚、密钥轮换、故障排查）见 [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md)。快速步骤如下：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build

sudo useradd --system --home /opt/olytheater-relay --shell /usr/sbin/nologin olytheater
sudo mkdir -p /opt/olytheater-relay /etc/olytheater-relay /var/lib/olytheater-relay
sudo cp bin/olytheater-relay /opt/olytheater-relay/
sudo cp .env.example /etc/olytheater-relay/env
sudo chmod 600 /etc/olytheater-relay/env
sudo chown -R olytheater:olytheater /var/lib/olytheater-relay /etc/olytheater-relay

sudo cp deploy/olytheater-relay.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now olytheater-relay
sudo journalctl -u olytheater-relay -f
```

`/etc/olytheater-relay/env` 中建议至少调整：

```dotenv
DATA_DIR=/var/lib/olytheater-relay
LISTEN_ADDR=127.0.0.1:8787
```

### 反向代理（可选）

前面挂 Nginx / Caddy 并启用 HTTPS 时，设置 `TRUST_PROXY=true` 以按真实客户端 IP 限流：

```nginx
location / {
    proxy_pass http://127.0.0.1:8787;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_read_timeout 120s;
}
```

## 接口概览

仅开放只读 `GET`，完整列表见门户页 `/`。

- JSON：`/v1/tmdb/configuration`、`/v1/tmdb/genre/{movie|tv}/list`、`/v1/tmdb/trending/{all|movie|tv}/{day|week}`、`/v1/tmdb/movie/{popular|top_rated|now_playing|upcoming}`、`/v1/tmdb/tv/{popular|top_rated|on_the_air|airing_today}`、`/v1/tmdb/discover/{movie|tv}`、`/v1/tmdb/movie/{id}`、`/v1/tmdb/tv/{id}`、`/v1/tmdb/tv/{id}/season/{n}`、`/v1/tmdb/collection/{id}`、`/v1/tmdb/person/{id}`、`/v1/tmdb/person/{id}/combined_credits`、`/v1/tmdb/search/{multi|movie|tv|person|collection}`、`/v1/tmdb/find/{external_id}`
- 图片：`/v1/img/{w185|w342|w500|w780|w1280}/{file}`
- 健康检查：`/health`（无需签名）
- 门户页：`/`

诊断响应头：`X-Oly-Cache`（`HIT-MEM` / `HIT-DISK` / `STALE` / `MISS` / `BYPASS`）、`X-Oly-Server-Time`、`X-Oly-Request-Id`。

## 测试

```bash
go test ./...
go test -race ./...
```

测试覆盖：路由白名单与参数规范化、语言归一、签名/时间窗/Nonce 重放/双密钥、限流、内存+磁盘缓存 LRU 与重启恢复、图片缓存、SWR 刷新、Stale-If-Error、404 负缓存、singleflight、端到端 HTTP 管线与门户页。

## 项目结构

```text
cmd/relay/            程序入口、配置加载、优雅关闭
internal/config/      环境变量与 env 文件
internal/canonical/   路由白名单、Query 规范化、缓存键、TTL 策略
internal/auth/        HMAC 验签与 Nonce 去重
internal/ratelimit/   固定窗口限流
internal/cache/       JSON 内存 LRU + 磁盘持久化
internal/imagecache/  图片磁盘缓存与 LRU 淘汰
internal/upstream/    TMDB API / 图片客户端
internal/relay/       缓存编排、SWR、singleflight、降级
internal/httpapi/     HTTP 管线、错误 JSON、诊断头
web/                  内嵌门户页（index.html / style.css / app.js）
deploy/               systemd unit
docs/                 架构与客户端协议文档
```

## 合规声明

This product uses the TMDB API but is not endorsed or certified by TMDB.
# OlyTheaterRelay

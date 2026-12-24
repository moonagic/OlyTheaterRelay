# OlyTheaterRelay 客户端接入与签名协议规范

本文档定义 `OlyTheater`（Swift 6 / Apple 平台）调用 `OlyTheaterRelay` 的完整网络协议、签名算法、错误恢复机制与配置模式。

---

## 1. 客户端三档模式设计

`OlyTheater` 的 `TMDBConfiguration` 必须支持以下三种模式，确保开箱即用的同时不把用户锁死在官方中转上：

| 模式 | 默认状态 | 说明 |
| --- | --- | --- |
| **官方中转（`officialRelay`）** | **默认开启** | 指向 `https://<custom-domain>`，使用本文档定义的防重放签名协议，无需用户申请 TMDB Key，国内直连可用 |
| **自定义中转（`customRelay`）** | 可选 | 用户自建部署 `OlyTheaterRelay` 实例，填入自定义域名与自定义 `Signing Secret` |
| **直连模式（`directWithUserToken`）** | 可选 | 直连 `https://api.themoviedb.org/3` 与 `https://image.tmdb.org/t/p`，使用用户自带的 TMDB Read Access Token（App 内加密存储） |

---

## 2. 请求签名协议（HMAC-SHA256）

### 2.1 必备 HTTP 请求头

所有 `/v1/tmdb/*` 与 `/v1/img/*` 请求必须携带以下 5 个头：

| Header | 格式与约束 | 示例 |
| --- | --- | --- |
| `X-Oly-Key-Id` | 密钥版本号 | `v1` |
| `X-Oly-Timestamp` | 当前校准后 Unix 时间戳（整数秒） | `1798115000` |
| `X-Oly-Nonce` | 每次请求全新生成的随机 UUID（小写，无重复） | `7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d` |
| `X-Oly-Client-Id` | App 首次安装生成的持久 UUID（存 Keychain） | `2c1a9f00-1122-4333-8444-5566778899aa` |
| `X-Oly-Signature` | Base64URL（无 `=` 填充）编码的 HMAC-SHA256 摘要 | `K9x2mP...` |

### 2.2 规范签名串构造规则

服务端与客户端必须按以下完全一致的规则拼接待签名 UTF-8 字符串：

```text
canonicalString =
  HTTP_METHOD + "\n" +
  URL_PATH + "\n" +
  SORTED_QUERY_STRING + "\n" +
  X_OLY_TIMESTAMP + "\n" +
  X_OLY_NONCE + "\n" +
  X_OLY_CLIENT_ID
```

各字段构造细则：
1. `HTTP_METHOD`：固定大写，如 `GET`。
2. `URL_PATH`：以 `/` 开头的规范路径，不含域名与 Query，如 `/v1/tmdb/movie/693134`。
3. `SORTED_QUERY_STRING`：
   - 将所有 Query 参数按 `key` 的 ASCII 字节序升序排列（若 `key` 相同按 `value` 升序）；
   - 每个键值按 RFC 3986（`urlQueryAllowed` 去除 `&`、`=`、`+`）进行百分比编码，拼接为 `k1=v1&k2=v2`；
   - 无 Query 参数时为空字符串 `""`（但前后的 `\n` 必须保留）。
4. `X_OLY_TIMESTAMP`、`X_OLY_NONCE`、`X_OLY_CLIENT_ID`：与请求头完全一致。

### 2.3 Swift 6 (`CryptoKit`) 签名参考实现

```swift
import CryptoKit
import Foundation

nonisolated enum RelayRequestSigner {
  static func sign(
    request: inout URLRequest,
    keyID: String,
    secret: Data,
    clientID: String,
    clockOffsetSeconds: TimeInterval = 0
  ) {
    guard let url = request.url,
          let components = URLComponents(url: url, resolvingAgainstBaseURL: false)
    else { return }

    let method = (request.httpMethod ?? "GET").uppercased()
    let path = components.percentEncodedPath
    let sortedQuery = canonicalSortedQuery(from: components.queryItems ?? [])
    let timestamp = String(Int((Date.now.timeIntervalSince1970 + clockOffsetSeconds).rounded()))
    let nonce = UUID().uuidString.lowercased()

    let canonical = [method, path, sortedQuery, timestamp, nonce, clientID].joined(separator: "\n")
    let mac = HMAC<SHA256>.authenticationCode(
      for: Data(canonical.utf8),
      using: SymmetricKey(data: secret)
    )
    let signature = Data(mac)
      .base64EncodedString()
      .replacingOccurrences(of: "+", with: "-")
      .replacingOccurrences(of: "/", with: "_")
      .replacingOccurrences(of: "=", with: "")

    request.setValue(keyID, forHTTPHeaderField: "X-Oly-Key-Id")
    request.setValue(timestamp, forHTTPHeaderField: "X-Oly-Timestamp")
    request.setValue(nonce, forHTTPHeaderField: "X-Oly-Nonce")
    request.setValue(clientID, forHTTPHeaderField: "X-Oly-Client-Id")
    request.setValue(signature, forHTTPHeaderField: "X-Oly-Signature")
  }

  private static func canonicalSortedQuery(from items: [URLQueryItem]) -> String {
    guard !items.isEmpty else { return "" }
    let allowed = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-._~"))
    return items
      .map { item -> (String, String) in
        let k = item.name.addingPercentEncoding(withAllowedCharacters: allowed) ?? item.name
        let v = (item.value ?? "").addingPercentEncoding(withAllowedCharacters: allowed) ?? (item.value ?? "")
        return (k, v)
      }
      .sorted { lhs, rhs in
        lhs.0 != rhs.0 ? lhs.0 < rhs.0 : lhs.1 < rhs.1
      }
      .map { "\($0.0)=\($0.1)" }
      .joined(separator: "&")
  }
}
```

---

## 3. 错误码与客户端自动恢复规范

服务端所有异常均返回统一 JSON 结构：

```json
{
  "error": {
    "code": "ERR_TIMESTAMP_EXPIRED",
    "message": "Request timestamp outside allowed window",
    "serverTime": 1798115042
  }
}
```

| HTTP 状态码 | 错误码 | 含义 | 客户端标准处理策略 |
| --- | --- | --- | --- |
| `401` | `ERR_TIMESTAMP_EXPIRED` | 客户端系统时间与服务端偏差超过 ±60 秒 | 读取 `error.serverTime`（或 `X-Oly-Server-Time`）计算 `clockOffsetSeconds = serverTime - localNow`，**自动用新 Nonce 重新签名并静默重试 1 次** |
| `401` | `ERR_NONCE_REPLAYED` | 同一 Nonce 被重复使用 | 绝不复用旧 `URLRequest`；重试时必须生成全新 Nonce 并重新签名 |
| `401` | `ERR_INVALID_SIGNATURE` | 签名不匹配或密钥版本已废弃 | 检查是否为旧版 App 密钥下线，提示用户更新版本或核对自定义中转密钥 |
| `403` | `ERR_PATH_NOT_ALLOWED` | 请求了未在白名单内的路径或图片尺寸（如 `original`） | 客户端代码逻辑缺陷，记录告警日志 |
| `429` | `ERR_RATE_LIMITED` | 触发客户端/IP 限流或上游 TMDB 429 | 尊重 `Retry-After` 响应头，执行指数退避重试 |
| `502` / `504` | `ERR_UPSTREAM_UNAVAILABLE` | 上游 TMDB 不可达且无过期缓存可降级 | 展示本地磁盘缓存并提示用户稍后重试 |

---

## 4. 海报与剧照尺寸选择规范（配合高命中率）

为保证客户端体验流畅且充分利用 Relay 边缘缓存，`OlyTheater` 必须严格收敛图片尺寸，**禁止随意拼接非白名单尺寸**：

| UI 场景 | 请求尺寸 | 典型单图体积 |
| --- | --- | --- |
| 演职员头像 / 列表小缩略图 | `w185` | ~15 KB |
| 电影/剧集海报墙卡片（2:3） | `w342` | ~40 KB |
| 详情页主海报 / 合集海报 | `w500` | ~80 KB |
| 分集剧照（16:9） / 继续观看卡片 | `w780` | ~110 KB |
| 详情页顶部背景剧照 / Hero Banner | `w1280` | ~220 KB |

---

## 5. TMDB 合规署名提醒

无论通过官方 Relay 还是直连模式，`OlyTheater` 均须在“设置 → 关于”页面展示 TMDB 官方 Logo 与合规声明：

> *This product uses the TMDB API but is not endorsed or certified by TMDB.*

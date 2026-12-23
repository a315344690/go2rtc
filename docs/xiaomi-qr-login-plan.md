# Xiaomi 扫码登录与 session 缓存：修改方案

> 实现状态（2026-12-23，分支 `feat/xiaomi-qr-login`）：已实现。与下文的偏差：
> - `Session` 增加 `pass_o` 字段（mihome-mac 的 Cookie 与 UA 都用到它）。
> - `/api/xiaomi` 增加访问门禁 `apiGate`：未配置 `api.username` 时只接受 loopback 请求（fail-closed），见 §5。
> - `serviceLogin`/`loginUrl`/`lp` 的 `&&&START&&&` 前缀按可选处理，不复用要求前缀必须存在的 `readLoginResponse`。

决策依据见 `docs/DESIGN-INTERVIEW.md`。

## 0. 合并友好原则

1. **新增优于修改**：新逻辑全部放在新文件；对 upstream 已有文件只做“接线”级别的小改动，且集中在少数连续区块。
2. **不删除 upstream 代码**：旧的密码/验证码登录函数保留为死代码，只断开入口。
3. **复用已有私有函数**（同 package 内）：`finishAuth`、`LoginWithToken`、`readLoginResponse`、`Request`，不复制、不改签名。
4. **不改已有类型与签名**：`Cloud` 结构体字段、`Cloud.Request`、配置 `map[string]string` 都不动；需要的额外能力通过 `http.Client.Transport` 包装与新文件中的方法实现。
5. **fork 专属文件统一前缀/命名**（`*_qr.go`、`*_session.go`），upstream 永远不会创建同名文件。

### 改动面与冲突风险

| 文件 | 类型 | 改动规模 | upstream 近半年改动 | 冲突风险 |
|---|---|---|---|---|
| `pkg/xiaomi/cloud_qr.go` | 新增 | ~180 行 | — | 无 |
| `pkg/xiaomi/cloud_session.go` | 新增 | ~120 行 | — | 无 |
| `pkg/xiaomi/cloud_qr_test.go` | 新增 | ~200 行 | — | 无 |
| `internal/xiaomi/session_store.go` | 新增 | ~150 行 | — | 无 |
| `internal/xiaomi/api_qr.go` | 新增 | ~150 行 | — | 无 |
| `internal/xiaomi/session_store_test.go` | 新增 | ~150 行 | — | 无 |
| `internal/xiaomi/xiaomi.go` | 修改 | 3 处，约 20 行 | 1 commit | 低 |
| `www/add.html` | 修改 | Xiaomi 区块 1 段 HTML + 1 段 JS | 4 commits（多为其他 source） | 低-中 |
| `go.mod` / `go.sum` | 修改 | +1 require | 7 commits | 中，但可 `go mod tidy` 机械解决 |
| `pkg/xiaomi/cloud.go` | **不改** | 0 | 1 commit | 无 |
| `internal/xiaomi/README.md` | 修改 | 文末追加 1 小节 | 低 | 低 |

## 1. pkg/xiaomi：协议层

### 1.1 `cloud_session.go`（新增）

```go
type Session struct {
    UserID       string    `json:"user_id"`
    CUserID      string    `json:"c_user_id"`
    ServiceToken string    `json:"service_token"`
    Ssecurity    []byte    `json:"ssecurity"`     // JSON 中为 base64
    PassToken    string    `json:"pass_token"`
    DeviceID     string    `json:"device_id"`
    UA           string    `json:"ua"`
    UpdatedAt    time.Time `json:"updated_at"`
}

func NewCloudFromSession(sid string, s *Session) *Cloud // 无网络请求
func (c *Cloud) Session() *Session                      // 从 c.cookies 解析 cUserId/serviceToken
func (c *Cloud) Refresh() error                         // = c.LoginWithToken(c.userID, c.passToken)
func IsAuthError(err error) bool
```

- **deviceId / UA 注入**：`NewCloudFromSession` 与扫码登录都给 `c.client.Transport` 套一层 `sessionTransport{base, deviceID, ua}`：
  - 所有请求设置 `User-Agent: ua`；
  - 对 `account.xiaomi.com` 的请求在已有 `Cookie` 头后追加 `; deviceId=<id>`（`LoginWithToken` 自己设置了 `userId/passToken`，Transport 只追加，不覆盖）。
  - 这样 `Refresh()` 直接复用 upstream 的 `LoginWithToken` + `finishAuth`，零复制。
- **UA 生成**：参考 mihome-mac `make_ua`（Android 米家 App UA + 随机 16 位串），登录时生成一次并持久化。
- **`IsAuthError`**：`Cloud.Request` 对非 200 返回 `errors.New(res.Status)`，对业务错误返回 `"xiaomi: "+message`。判定规则：
  - `res.Status` 以 `401`/`403` 开头；或
  - message 小写包含 `auth`、`token`、`login`。
  - 规则集中在这一个函数里，真机验证后只需调整这里（见 Open questions）。

### 1.2 `cloud_qr.go`（新增）

```go
type QRLogin struct {
    LoginURL  string        // 二维码内容
    QRPNG     []byte        // go-qrcode 渲染结果
    ExpiresIn time.Duration // 5 分钟
    // 私有：cloud *Cloud（带 cookiejar 的 client）、lp string、created time.Time
}

func StartQRLogin(ctx context.Context, sid string) (*QRLogin, error)
func (q *QRLogin) Wait(ctx context.Context) (*Cloud, error) // 阻塞直至成功/过期/ctx 取消
```

流程（对照 mihome-mac `auth.rs:201-438`）：

1. 生成 `deviceId`、`ua`；`cloud := NewCloud(sid)`，`client.Jar = cookiejar.New`，Transport 用 `sessionTransport`。
2. `GET https://account.xiaomi.com/pass/serviceLogin?_json=true&sid=<sid>&_locale=zh_CN` → `readLoginResponse` → 取 `location`。
3. 取 `location` 的 query，追加 `theme=`、`bizDeviceType=`、`_hasLogo=false`、`_qrsize=240`、`_dc=<ms>`，`GET /longPolling/loginUrl?...` → 取 `loginUrl`、`lp`（`code != 0` 报错）。
4. `qrcode.Encode(loginUrl, qrcode.Medium, 240)` → `QRPNG`。
5. `Wait`：循环直到 `created+5min` 或 ctx 结束：
   - `GET lp`，单次超时 25s（用 `http.NewRequestWithContext` + 子 ctx，不改 client 的 15s Timeout——为长轮询单独建一个共享 Jar/Transport、`Timeout: 30s` 的 client）；
   - 超时 / 网络错误 / 非 200（401、403 除外）/ 解析失败 → 指数退避（1s→8s）后继续；
   - 401/403 → 返回错误（提示重新生成，检查代理）；
   - `code != 0` → 继续等待；
   - 成功：从 JSON 取 `userId`、`ssecurity`、`passToken`、`location`，预置到 `cloud.userID/ssecurity/passToken`，调用 **upstream 的 `cloud.finishAuth(location, true)`** 收集 `serviceToken`/`cUserId` 并构造 `c.cookies`；
   - 若 `finishAuth` 返回 `errMissingServiceToken` → 回退 `cloud.Refresh()`（与 `LoginWithVerify` 同样的处理）。
6. 返回 `cloud`；调用方用 `cloud.Session()` 持久化。

### 1.3 旧代码

`Login`、`LoginWithCaptcha`、`LoginWithVerify`、`getCaptcha`、`authStart`、`sendTicket`、`LoginError` **原样保留**，不再被调用。

## 2. internal/xiaomi：服务层

### 2.1 配置

沿用 upstream 的 `map[string]string`：

```yaml
xiaomi:
  session_file: /config/xiaomi_session.json   # 可选
```

- 默认路径：`filepath.Join(filepath.Dir(app.ConfigPath), "xiaomi_session.json")`；`ConfigPath` 为空时回退 `os.UserConfigDir()/go2rtc/xiaomi_session.json`。
- yaml 中其它 key（旧的 userID→passToken）忽略，启动时若存在打一条 warn：`xiaomi: legacy token for <id> ignored, re-scan QR`。

### 2.2 `session_store.go`（新增）

文件格式：

```json
{"version":1,"accounts":{"<userId>":{ ...Session... }}}
```

```go
type sessionStore struct {
    path     string
    mu       sync.Mutex
    accounts map[string]*xiaomi.Session
    expired  map[string]bool          // 仅内存
    refresh  map[string]*sync.Mutex   // per-user 刷新锁
}
func (s *sessionStore) load() error
func (s *sessionStore) save() error   // CreateTemp(同目录) → Chmod 0600 → Write → Sync → Close → Rename
func (s *sessionStore) upsert(*xiaomi.Session) error
func (s *sessionStore) remove(userID string) error
func (s *sessionStore) list() []accountInfo // {id, expired}

func getCloudFromStore(userID string) (*xiaomi.Cloud, error) // 无网络；无 session → errNoSession
func cloudRequestWithRefresh(userID, region, apiURL, params string) ([]byte, error)
```

`cloudRequestWithRefresh`：

1. `cloud := getCloudFromStore(userID)` → `cloud.Request(...)`；
2. `!IsAuthError(err)` → 直接返回；
3. 加 `refresh[userID]` 锁；若此时 store 中的 `ServiceToken` 已和本次使用的不同（别的 goroutine 已刷新）→ 跳过刷新，直接用新 cloud 重试；
4. 否则 `cloud.Refresh()`：成功 → `upsert(cloud.Session())`、替换 `clouds[userID]`、清除 `expired`、重试一次；失败 → `expired[userID]=true`，返回 `xiaomi: session expired for <id>, re-scan QR in web UI`。
5. 文件始终不删除。

### 2.3 `api_qr.go`（新增）

| 方法 | 路径 | 行为 |
|---|---|---|
| `GET` | `api/xiaomi` | `[{"id":"123","expired":false}]`（账号列表，替代原 `[]string`） |
| `GET` | `api/xiaomi?id=&region=` | 设备列表（走 upstream `apiDeviceList`，不改） |
| `POST` | `api/xiaomi` | 取消旧 pending，`StartQRLogin`，起 goroutine `Wait`；返回 `{"qr":"<base64 png>","expires_in":300}` |
| `GET` | `api/xiaomi?login=status` | `{"status":"pending|ok|expired|error","id":"...","error":"..."}` |
| `DELETE` | `api/xiaomi?id=` | 删除账号（store + clouds 缓存） |

pending 状态：包级 `var qr struct{ mu; cancel context.CancelFunc; status, userID, err string }`。成功时写 store，`status=ok`。

### 2.4 `xiaomi.go`（upstream 文件，仅 3 处小改）

1. `Init()`：在 `tokens = v.Cfg` 之后追加一行 `initSessionStore(v.Cfg)`。
2. `getCloud()` / `cloudRequest()`：`cloudRequest` 函数体改为 `return cloudRequestWithRefresh(userID, region, apiURL, params)`（1 行）；`getCloud` 不再被调用（保留）。
3. `apiXiaomi()` 的 `switch`：

```go
case "GET":
    if apiQRGet(w, r) { return }   // 处理 login=status 与无 id 的账号列表
    apiDeviceList(w, r)
case "POST":
    apiQRStart(w, r)
case "DELETE":
    apiAccountDelete(w, r)
```

`apiAuth`、`tokens`、`auth` 变量保留不动（死代码）。

## 3. www/add.html（Xiaomi 区块内）

- 用一个 `<div id="xiaomi-qr">`（`<img>` + 状态文本 + “生成二维码”按钮）替换 `xiaomi-login-form`、`xiaomi-captcha-form`、`xiaomi-verify-form` 三个表单（`add.html:477-490`）。
- JS（`add.html:508-548`）：
  - `xiaomiReload`：账号列表改为读取 `{id, expired}`，expired 账号在下拉中标注“（需重新扫码）”，旁边加删除按钮。
  - `xiaomiQRStart`：`POST` → 显示 PNG → 每 2s `GET ?login=status`；`ok` → `xiaomiReload()`；`expired/error` → 显示提示 + 重新生成按钮。
- 所有改动限定在 Xiaomi 区块的连续行内；不动页面其他 source。

## 4. 依赖

`go get github.com/skip2/go-qrcode@latest`（纯 Go、无传递依赖）。合并 upstream 时若 `go.mod/go.sum` 冲突：接受 upstream 版本后重新 `go get` 本依赖并 `go mod tidy`。

## 5. 安全

- session 文件 0600、原子写；目录不存在时 `MkdirAll(0700)`。
- 日志中不得输出 serviceToken / passToken / ssecurity / loginUrl（loginUrl 等同一次性登录凭据），只输出 userId。
- `/api/xiaomi` 全部方法经过 `apiGate`：配置了 `api.username` 时交给 go2rtc 自带的 Basic Auth 中间件校验；未配置时只接受 loopback 请求，其余返回 403。注意反向代理（如 HA ingress）转发来的请求在 go2rtc 看来是 loopback。
- go2rtc 默认 `api.listen: ":1984"` 监听所有网卡且无鉴权，这是 upstream 既有行为，本次未改（改默认值会影响所有局域网用法且增加 merge 冲突）。建议在配置中设置 `api.listen: "127.0.0.1:1984"` 或 `api.username/password`。

## 6. 测试

`pkg/xiaomi/cloud_qr_test.go`（复用 `cloud_test.go` 中的 `authTestTransport` 模式，按 host 分发到 handler）：

- `StartQRLogin`：解析 `&&&START&&&` 前缀响应，正确拼接 loginUrl 参数，返回非空 PNG。
- `Wait`：第 1 次 lp 超时、第 2 次 `code!=0`、第 3 次成功 → 返回 cloud，`Session()` 字段齐全。
- `Wait`：lp 返回 401 → 错误；超过有效期 → `expired`；ctx 取消立即返回。
- `sessionTransport`：UA 生效；account 域 Cookie 追加 deviceId 而不覆盖 userId/passToken。
- `IsAuthError` 表驱动。

`internal/xiaomi/session_store_test.go`：

- 读写往返一致；文件权限 0600；写入中途失败不破坏旧文件。
- `remove` 后列表与文件同步。
- 刷新：mock Cloud 返回认证错误 → 触发一次 Refresh → 重试成功；Refresh 失败 → expired；10 个并发请求只触发 1 次 Refresh。

手动验证：扫码 → 拉设备列表 → 播放一路摄像头 → 重启 go2rtc，debug 日志中无 `serviceLogin` 请求 → 手动改坏 session 文件中的 `service_token` → 播放时自动刷新并写回。

## 7. 实施顺序与提交拆分

每个 commit 都能独立编译、通过测试，便于 upstream 合并时定位冲突：

1. `xiaomi: add session export/import and transport` — `cloud_session.go` + 测试
2. `xiaomi: add QR login` — `go.mod` + `cloud_qr.go` + 测试
3. `xiaomi: add session file store with on-demand refresh` — `session_store.go` + 测试 + `xiaomi.go` 第 1、2 处
4. `xiaomi: add QR login API` — `api_qr.go` + `xiaomi.go` 第 3 处
5. `xiaomi: QR login UI` — `www/add.html`
6. `xiaomi: docs` — README 小节

分支：`feat/xiaomi-qr-login`（从 `master`）。同步 upstream 建议 `git config rerere.enabled true` 后 `git merge upstream/master`（不 rebase，保留冲突解决记录）。

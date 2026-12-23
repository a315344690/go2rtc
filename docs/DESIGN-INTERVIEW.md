# Design Interview: go2rtc Xiaomi 扫码登录与凭据缓存

_Date: 2026-12-23_
_Interviewee: wangqy_
_Ubiquitous-language source: draft — not formalised_

## Summary

将 go2rtc（fork: a315344690/go2rtc）的 Xiaomi 云登录从“账号密码 + 图形/短信验证码”改为参考 mihome-mac（`core/src/auth.rs`）的扫码登录（longPolling/loginUrl），并参考其“缓存完整 session”的方式持久化凭据，避免每次启动重新登录触发风控。仅 fork 自用，但需尽量降低后续合并 upstream（AlexxIT/go2rtc）的冲突难度。

## Decisions 2026-12-23

| # | Branch | Decision | Rationale | Stakeholder | Source |
|---|---|---|---|---|---|
| 1 | 上游策略 | 仅 fork 自用；允许新增依赖 | 不需要满足上游对依赖/风格的约束 | SDE (owner) | conversation 2026-12-23 |
| 2 | 登录方式范围 | 扫码完全替代密码+验证码流程（用户可见层面）；保留 `LoginWithToken` 用于刷新 | 目标就是消除验证码；fork 自用无需兼顾无 App 用户 | SDE (owner) | conversation 2026-12-23 |
| 5 | 凭据内容 | 缓存完整 session：userId、cUserId、serviceToken、ssecurity、passToken、deviceId、ua | 启动不再走 serviceLogin，降低风控；刷新沿用同一 deviceId/ua 避免被识别为新设备 | SDE (owner) | mihome-mac `core/src/auth.rs` StoredSession |
| 6 | 存储位置 | 独立文件 `xiaomi_session.json`（默认与 go2rtc.yaml 同目录），0600，原子写；`xiaomi.session_file` 可覆盖 | 避免频繁改写 yaml、token 进备份；Keychain 不适合后台/Docker | SDE (owner) | conversation 2026-12-23 |
| 7 | 失效与刷新 | 按需刷新：认证失败 → passToken 刷新一次 → 重试一次；仍失败标记 `expired` 提示重扫；per-user mutex | 登录频次最低；避免并发刷新 | SDE (owner) | conversation 2026-12-23 |
| 8 | 兼容与迁移 | 不向后兼容；yaml 中旧 `xiaomi: {userID: passToken}` 忽略，需重新扫码 | 减少迁移代码 | SDE (owner) | conversation 2026-12-23 |
| 3 | 二维码渲染 | Go 端 `github.com/skip2/go-qrcode` 渲染 `loginUrl` 为 PNG，base64 返回 | 与 mihome-mac 本地渲染一致；前端无需 JS 库；复用 data-URI 显示方式 | SDE (owner) | mihome-mac `auth.rs:267`; `www/add.html:533` |
| 4 | 长轮询 API 形态 | 后端 goroutine 长轮询 lp（25s/次，总 5 分钟）；前端 `GET api/xiaomi?login=status` 2s 短轮询；单个 pending，context 取消 | 刷新页面不丢状态；规避反向代理掐断长连接 | SDE (owner) | `internal/api/api.go:107` |
| 9 | 多账号与区域 | session 文件按 userId 存多账号；新增 `DELETE api/xiaomi?id=`；region 保持在流 URL 中、不与账号绑定 | region 只影响 baseURL；与 mihome-mac AccountStore 一致 | SDE (owner) | conversation 2026-12-23 |
| 10 | 测试 | httptest 模拟扫码流程、存储往返/权限/原子写、刷新与并发；真机手动验证 | 覆盖核心路径，无需真实账号跑 CI | SDE (owner) | conversation 2026-12-23 |

## Re-grill 2026-12-23：上游合并约束

新增约束“避免增加与 upstream 合并的难度”触发对分支 2、8 的实现方式复核（决策本身不变，仅调整落地方式，待确认）：

| Branch | 调整 | 原因 |
|---|---|---|
| 2 | 不删除 `pkg/xiaomi/cloud.go` 中的 `Login`/`LoginWithCaptcha`/`LoginWithVerify` 等旧代码，仅移除其入口（API 路由与前端表单） | 删除约 250 行会让 upstream 对这些函数的任何修复（如 485b8cd5）都产生冲突；保留为死代码合并成本为零 |
| 8 | 配置仍用 `map[string]string`，`session_file` 作为普通 key，不改为结构体 | 不改 `Init()` 的配置类型，避免该处冲突 |

## Deferred

（无）

## Open questions

- 认证失败判定：`Cloud.Request` 丢弃了业务 code，只能依据 HTTP 401/403 及 message 文本判断，需真机确认 serviceToken 过期时的实际返回。
- `-c` 以内联字符串传配置导致 `app.ConfigPath` 为空时，session 文件默认路径的回退策略（方案中设为 `os.UserConfigDir()/go2rtc/`）。

## Next step

按 `docs/xiaomi-qr-login-plan.md` 实施。

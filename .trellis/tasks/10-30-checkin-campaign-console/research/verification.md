# 验证记录

## 环境

- 本机无 Go 工具链（`go` 不在 PATH），本次临时下载官方 zip 到
  `.local-test/gotool/go`（go1.26.3 windows/amd64）用于构建与测试；
  `.local-test/` 已在 `.git/info/exclude` 中，不会进入仓库。
- `-race` 不可用：本机无 gcc/cgo 编译器（环境限制，非本次改动引入）。

## 自动化

| 检查 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go vet ./...` | 通过 |
| `go test ./... -count=1` | 通过（连跑 3 轮；曾出现 1 次 `internal/server` 偶发失败，复跑与连续 3 轮均通过） |
| `gofmt -l`（本次改动文件） | 无输出 |
| `git diff --check` | 无空白错误 |
| `go build -o .local-test/build ./cmd/server` | 通过 |

新增/更新的单元测试：

- `internal/upstream/checkin_test.go`
  - 签到活动换号（`campaignId=34`）、渠道 `PORTAL`、随机 32 位 hex `idempotentKey`
  - Portal → IDE 回退（空列表与业务失败两种）
  - `data.list` 容器容错 + 原始条目保留；容器全缺失时报出实际字段名
  - `CheckinCampaigns` 选择规则：标题命中优先、单候选回退、多未知候选保守不领、
    非 CREDIT 单位跳过、未知状态必须上报
  - 手动领取两次不复用同一 key
- `internal/server/checkin_test.go`
  - `POST /admin/api/checkin/campaigns`：401 / 400（缺 uid）/ 404 / 200，
    活动号与原始条目原样返回，渠道归一化为 PORTAL
  - `POST /admin/api/checkin/claim`：缺参 400、未知活动返回 ok=false、
    正常领取只调用一次且渠道来自请求
  - 只实现 `Checkin` 的注入客户端：明确报 `ok=false`，不静默返回空列表

## 浏览器验证

`.trellis/tasks/10-30-checkin-campaign-console/research/checkin-browser-check.cjs`
（Playwright + 本机 Chrome，全部为合成接口，不使用真实凭证）：

- 账号管理表格渲染每账号积分：`1,234.5` 与缺失值 `未知`
- 新增「积分」列后行操作按钮仍在默认视区内（回归了 `#acctTable` 固定列宽的
  nth-child 百分比，原来只有 5 列宽度导致第 6 列为 0 宽）
- 签到配置页：账号/渠道选择、读取列表、活动号与标题分两行、状态徽章、
  可领取判断（`ELIGIBLE`+`claimable` 才启用领取）
- 领取请求体为 `{uid,channel,campaign_id}`；成功与失败消息都就地显示
- 原始条目展开显示上游 JSON
- 上游读取失败显示可见错误，不伪装成空成功
- 切换渠道后列表回到未读取状态
- 移动端 390×844：无文档级横/纵向溢出，表格在卡片内横向滚动
- 无页面 JS 异常

截图：`.local-test/checkin-ui-*/`（accounts-credits、checkin-list、checkin-raw、
checkin-claim、checkin-error、checkin-mobile）。

## 未做的验证

- 未对真实华为账号执行 delivery/claim：本机 `auths/` 内凭证已于 2026-10-22 过期，
  且改动涉及写操作。真实环境需要用户用自己的账号在面板上点「读取活动列表」核对。

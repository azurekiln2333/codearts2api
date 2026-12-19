# 签到配置页与活动列表读取

## 背景

华为 CodeArts 改版后，积分活动的请求形态发生变化。官方客户端现在使用：

```json
{"campaignId":34,"channel":"PORTAL","idempotentKey":"bc11907fd76d0887242fc11a6d556e9d"}
```

而本项目 `internal/upstream/checkin.go` 仍然假设：

- 每日签到固定 `campaignId=1`，新用户福利固定 `campaignId=4`
- `channel` 固定为 `"IDE"`
- `idempotentKey` 固定为 `claim_<id>_<毫秒时间戳>`

因此当前 `Checkin` 既匹配不到活动、也不会领取，面板「签到」列显示
`无可领取的签到或新手活动`，表现为「签到不起作用」。

## 需求

### 1. 活动列表读取（只读）

- 新增上游方法，按调用方指定的 `channel` 读取 `GET /v1/ops/delivery`，
  并把每个活动条目**原样**返回，供面板展示。
- 响应解析需容错：`data.items` 缺失时尝试 `data.list` / `data.records`；
  全部缺失才报错，且错误信息要说明实际收到的字段名。

### 2. 面板新增「签到配置」页

- 左侧导航新增一项（hash `#checkin`，标题「签到配置」）。
- 页面内容：
  - 账号选择（来自 overview 账号列表）+ `channel` 选择（默认 `PORTAL`，可选 `IDE`）
  - 「读取活动列表」按钮：调用新的只读接口，列出该账号在 delivery 中的全部活动
  - 表格列：活动 ID、标题、状态、可领取、单位、额度、待确认额度、起止时间
  - 每行提供「领取」按钮，仅在 `status=ELIGIBLE` 且 `claimable=true` 时可用
  - 领取结果（成功/失败、积分数量、上游 message）就地显示
  - 可展开查看该活动条目的原始 JSON，便于后续排障
- 页面必须遵循 `admin-panel.md`：动态字段全部转义、表格横向滚动、页面切换时
  中止请求、不制造假数据、空/未知状态如实展示。

### 3. 领取按上游新形态发请求

- claim 请求体使用调用方给定的 `campaignId` 与 `channel`，
  `idempotentKey` 改为随机 32 位小写 hex（与官方客户端一致），不再用时间戳。
- 手动领取不依赖任何硬编码活动 ID。

### 4. 自动签到修正（同一根因）

- `Checkin` 不再只认 ID `1`/`4`：改用属性识别（`benefitUnit` 为 CREDIT、
  `claimable`、`status=ELIGIBLE`），标题命中「签到/每日/signin/check-in」优先；
  没有任何标题命中时，若恰好只有一个可领取的 CREDIT 活动，则按每日签到处理。
- `channel` 默认 `PORTAL`，列表为空时回退 `IDE`。
- 保留「已领取只补 confirm、不重复 claim」的既有语义。

## 验收标准

- 面板「签到配置」页能读到真实 delivery 列表，活动 ID 为 34 之类的动态值也能展示与领取。
- 用 `channel=PORTAL` + 随机 `idempotentKey` 走通 claim → confirm。
- `Checkin` 对新 ID 活动同样会领取；已领取状态不重复 claim。
- 新增单元测试覆盖：新活动 ID、PORTAL/IDE 回退、随机 key 形态、
  `data.items` 缺失但 `data.list` 存在的容错、手动领取接口的路由级测试。
- `docs/reverse-engineering.md` 第 6 节更新为当前形态。

## 非目标

- 不改动模型 Token 福利（`benefit`）相关链路。
- 不实现活动跳转票据的展示或保存。

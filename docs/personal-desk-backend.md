# 个人会话页后端接口

## 筛选菜单

`GET /api/v1/personal/desk/facets` 返回当前项目下两个菜单的会话数。三个查询参数均可省略。

| 参数 | 含义 | 影响的返回值 |
| --- | --- | --- |
| `agent` | 会话列表使用的提供商键，例如 `codex`。多个键用逗号分隔。 | `machines` |
| `machine` | 会话列表接受的机器 ID、归档别名或唯一显示名。多个 ID 或别名可用逗号分隔。 | `agents` |
| `project` | 会话的 `project` 字段，精确匹配。 | 两组计数 |

例如，`GET /api/v1/personal/desk/facets?project=alpha&agent=codex&machine=desk-a` 可以返回以下结果。

```json
{
  "agents": [
    {"name": "claude", "session_count": 2},
    {"name": "codex", "session_count": 5}
  ],
  "machines": [
    {"name": "desk-a", "session_count": 5},
    {"name": "desk-b", "session_count": 3}
  ]
}
```

项目 `alpha` 在 `desk-a` 上有 2 条 Claude 和 5 条 Codex 会话。该项目的 Codex 会话在两台设备上分别有 5 条和 3 条。菜单项按 `name` 升序，只列出有会话的非空键。没有匹配项目时返回 `{"agents":[],"machines":[]}`。

`machines[].name` 可直接用作会话筛选的 `machine` 参数。设备的展示名称取自 `GET /api/v1/machines` 的 `machine_labels`。

计数复用会话列表的默认筛选。会话必须有消息、用户消息数大于 1，且没有被删除或标记为自动化。关系为 `subagent` 或 `fork` 的会话从两组计数中排除。数据库在一条 SQL 语句中完成两组聚合。传入 `machine` 时先复用列表的机器选择器解析。无法解析或有歧义的设备选择器返回 HTTP 400，错误码为 `invalid_machine_filter`。

hosted PostgreSQL 中，一条共享会话可以由多台设备提供。它在每台来源设备下各计一次。同时选择这些设备时，提供商计数对这条会话只计一次。

此路由在所有实例上注册，访问规则与 `/desk` 页面相同，每次请求按当前配置判断：`personal_pages` 未配置时放行；配置后只有列表包含 `desk` 才放行，否则返回 HTTP 404。修改页面开关立即生效，无需重启。TypeScript 客户端入口为 `PersonalService.getApiV1PersonalDeskFacets(params)`。

## 会话和设备签到的关联

`GET /api/v1/fleet/devices` 无查询参数。每个设备新增必有字段 `machine_ids: string[]`。示例中的设备使用旧归档键 `desk-old` 登记，归档已将它关联到 `desk-a`。

```json
{
  "devices": [
    {
      "id": "desk-old",
      "name": "工作电脑",
      "machine_ids": ["desk-a", "desk-old"],
      "version": "v1.2.0",
      "last_seen_at": "2026-11-18T08:15:00Z",
      "uptime_seconds": 7200,
      "sync_status": "succeeded"
    }
  ]
}
```

- `id` 是 `fleet-identities.json` 的登记键，worker 用它发送 `X-Device-ID`。`name` 用于展示，可以重名。登记约定见[个人实例设备登记](personal-instance.md#device-enrollment)。
- `machine_ids` 包含登记键对应的规范归档键及归档中已确认的别名，按键排序并去重。普通登记返回单元素数组。键的存在不要求设备已经签到或已经产生会话。
- 本地采集使用匹配来源目录配置的 `session_sources.machine`，没有指定时使用采集实例的安装 ID。SQLite 和普通 PostgreSQL 把这个键放在 `session.machine`。将它与 `machine_ids` 精确匹配即可。针对一个项目，可用 `facets?project=…` 返回的 `machines[].name` 做相同匹配。
- hosted raw 会话优先匹配 `session.source_machines[]`。登记时使用归档选择器 `raw-device:<设备 ID 的 UTF-8 小写十六进制>`。多台设备可以命中同一条会话。此类会话的 `machine` 保留公共兼容值 `hosted`。[hosted 来源设备说明](hosted-raw-sync.md)
- `last_seen_at` 是服务端最近收到该设备有效签到的 UTC 时间，可与 `sync_status` 一起展示。每次签到都会更新这个时间，包括同步中、跳过或失败。尚未签到的设备没有有效联系时间，初始时间值为 `0001-01-01T00:00:00Z`。

TypeScript 客户端入口为 `FleetService.getApiV1FleetDevices()`。设备显示名相同、或某个会话键没有对应登记或归档别名时，不能仅凭名称给它关联签到时间。

## 点击查看原图

消息列表只返回引用。Codex 和 Claude 的附件及正文里指向本机文件的 Markdown 图片
都会得到消息级链接，包括助手回复里已有的历史图片。代码示例保留原文。读取图片的工具
步骤使用 `tool_calls[].source_image_url`。链接由服务端生成，包含部署路径前缀。前端可用
`session.machine` 和设备的 `machine_ids` 显示「截图 · 设备名」。hosted raw
会话使用 `source_machines` 判断来源。点击时通过已有鉴权客户端读取链接，切换会话时取消
请求、释放对象 URL，重新进入时显示占位。

`GET /api/v1/sessions/{id}/messages/{ordinal}/images/{index}` 的 `ordinal` 是消息序号，
`index` 从 0 开始。三个参数都来自消息链接。浏览器无需传设备、目录或文件路径。
读取消息、HEAD 和浏览器标记为预取的请求均不会派发取图任务。

| 响应 | 前端显示 |
| --- | --- |
| `200`，响应为图片字节，`Cache-Control: no-store` | 显示本次点击读到的原图 |
| `503 device_offline` | 设备离线。表示取图通道当前没有连接，独立于最近签到时间 |
| `404 device_not_enrolled` | 来源设备尚未接入取图 |
| `404 image_not_found` | 原图已不存在。远端场景只有设备明确报告文件缺失时才返回此码 |
| `403 image_not_allowed` | 来源设备未授权读取该目录或文件 |
| `409 device_busy` 或 `504 device_timeout` | 设备忙或未及时响应，可再次点击 |
| `409 image_source_ambiguous` | 无法确定来源设备 |
| `404 image_unavailable` | 图片不可用，例如找不到引用或图片格式无效 |

例如，设备在线且原文件已清理，响应体为
`{"code":"image_not_found","error":"original image no longer exists"}`。前端按 `code`
区分状态。生成客户端提供 `getApiV1SessionsByIdMessagesByOrdinalImagesByIndex`。

设备通过自己发起的 HTTPS 连接等待请求。ARM 只在点击时派发单个文件引用并流式转发
返回值，取消、超时或断线的请求不会留待下次上线。每台设备最多同时传输一张图。
有多个已登记身份匹配同一归档键，或 hosted 共享会话有多个不同来源时，接口返回歧义。
普通只读副本缺少可验证的本地来源目录或 hosted 来源关系时，接口返回图片不可用。
配置步骤见[个人实例设备取图](personal-instance.md#serve-original-images-when-a-reader-clicks)。

历史回复支持内联和引用式 Markdown 图片，点击链接沿用原图的说明文字。Hub
本机只允许读取会话工作目录内的 Markdown 图片，远程设备按自己的 `ImageRoots`
读取。已有归档在打开会话时即可使用新规则，无须重新同步。

## 设置保存

`PUT /api/v1/personal/settings` 继续接收 `pages` 和 `providers` 两个数组。仅调整普通页面时，即使原禁用提供商的顺序不同，也不会重启守护进程。禁用成员发生变化，或 `friction`、`recall`、`usage`、`activity` 的后台工作开关有变化时，支持重启的守护进程仍会重启。

## 改动文件

| 内容 | 文件 |
| --- | --- |
| Huma 路由、个人页面开关和设备关联 | `internal/server/personal.go`、`fleet.go`、`openapi.go` |
| 消息图片与设备转发 | `internal/server/session_images.go`、`fleet_images.go`、`huma_routes_sessions.go`、`huma_routes.go`、`auth.go`、`compress.go`、`idle.go`、`server.go` |
| 设备原图读取与常驻入口 | `internal/fleet/image.go`、`internal/fleet/fleet.go`；`cmd/agentsview-device/main.go`、`images.go` |
| 公共计数查询和存储接口 | `internal/db/desk_facets.go`、`internal/db/store.go` |
| 副本适配 | `internal/postgres/sessions.go`、`internal/postgres/hosted_machines.go`、`internal/clickhouse/sessions.go` |
| 回归测试 | `internal/server/personal_http_test.go`、`internal/db/desk_facets_test.go`、`internal/postgres/desk_facets_pgtest_test.go` |
| 设备取图回归用例 | `internal/server/fleet_images_test.go`、`cmd/agentsview-device/images_test.go` |
| API 版本 28 | `internal/server/server.go`、`cmd/agentsview/testdata/api_versions/28-*` |
| 生成范围和输出 | `internal/apiclient/generate.yaml`、`internal/apiclient/client.gen.go`、`openapi.yaml`，以及 `frontend/src/lib/api/generated/` 下的 `personal`、`fleet`、响应模型与导出索引 |
| Windows 验收修正 | `internal/rawcapture/sqlite_snapshot_modernc.go`、`sqlite_snapshot_modernc_windows.go` 修正 SQLite 快照指针访问。`internal/server/server_test.go` 让 GitHub CLI 的测试替身可以调用 Windows 系统工具。 |

## 筛选、设备签到和设置的验证记录

- `go fmt ./...` 完成，改动的 Go 文件经 `gofmt -l` 检查无输出。`go vet ./internal/...` 和 `go vet ./...` 均通过。
- 仓库的 SQLite 测试需要 FTS5。设置 `GOFLAGS=-tags=fts5` 后，`go test ./internal/server/... ./internal/db/...` 全部通过。新用例覆盖两组计数互不受自身筛选影响、默认排除项、设备 ID／别名／显示名、未知及歧义设备、路由注册、设备签到关联，以及页面保存是否实际触发重启。
- PostgreSQL 和 hosted 测试使用一次性的本地 PostgreSQL 18 实例。共享会话、旧式会话和来源设备计数通过 `go test -tags "fts5,pgtest" ./internal/postgres -run 'Test(Postgres|Hosted)DeskFacets'`。
- `go test -tags fts5 ./internal/rawcapture/... -count=1` 通过，覆盖 Windows 快照读取修正。
- `npm run generate:api` 在 `frontend/` 生成两套客户端。`npm run check:api` 验证 OpenAPI、Go 和 TypeScript 产物一致。API 版本记录通过 `TestAPIVersionContract` 等版本检查。
- 所有设备与会话示例均为本地测试数据。真实 hub 的设备登记和部署未参与验证。ClickHouse 适配复用公共聚合并通过编译，此次未运行 ClickHouse 实例测试。

## 跨设备取图的验证范围

取图改动在 Windows 运行 Go 静态检查，Linux/ARM64 静态检查覆盖设备 worker。
仓库的 ARM hub 使用 CGO 版 SQLite。本机尝试的无 CGO 交叉编译在既有 Copilot
解析器的 SQLite 类型处停止，ARM hub 构建尚未验证。

新增用例覆盖来源设备别名、同名设备隔离、离线与文件缺失、过期请求、无预取、
目录授权及返回原始字节。本轮按约定只做静态检查，尚未执行这些用例或真实设备联调。

后续的历史 Markdown 图片修复已在隔离的 Linux/ARM64 构建目录通过
`TestAssistantMarkdownImagesInArchivedMessages`。该用例从消息列表取链接并读取原图，
同时核对代码示例、网页图片、项目外文件和归档原文。

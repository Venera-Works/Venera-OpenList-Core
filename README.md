# Venera OpenList Core

Venera OpenList Core 是 VeneraPlus 使用的嵌入式 OpenList 存储内核，不会启动 OpenList HTTP 服务。

源码基于 OpenList，并按 [AGPL-3.0 许可证](LICENSE) 分发。嵌入接口只暴露 VeneraPlus JSON RPC ABI，且只注册百度网盘、夸克、115、123、OneDrive 和 Google Drive。

## 发布

`VERSION` 是内核版本。对应的 `core-v<version>` tag 构建六个不可覆盖的发布资产：

| 目标 | 资产 |
| --- | --- |
| Android | `openlist-core-android.zip` |
| iOS | `openlist-core-ios.zip` |
| Windows x64 | `openlist-core-windows-x64.zip` |
| macOS universal | `openlist-core-macos-universal.zip` |
| Linux x64 | `openlist-core-linux-x64.zip` |
| Linux arm64 | `openlist-core-linux-arm64.zip` |

每个资产包含平台内核、`LICENSE.OpenList.txt` 和 `metadata.json`。发布顶层的 `manifest.json` 记录版本、源码提交、RPC ABI、资产名与 SHA256。VeneraPlus 固定该 manifest，并在使用资产前验证摘要。

内核要求 Android API 24 及以上、macOS 13 及以上。VeneraPlus 应用仍支持 macOS 12；该系统版本不提供此功能。

## 开发

Android 使用项目已有的 CGO SQLite 驱动，避免旧版纯 Go libc 发起 seccomp 禁止的系统调用；其他平台继续使用原 SQLite 驱动。

嵌入内核使用 `-tags=venera_core -trimpath -ldflags="-s -w"` 构建，排除服务端认证、分享和压缩包缓存，并裁剪发布库的调试与符号数据。未指定 `venera_core` 时保留原服务端行为。CI 同时测试默认编译和内核编译路径。

不得覆盖已发布 tag 的资产。需要重新构建时应发布新的内核版本。

## 漫画整理 RPC

`initialize` 的 `organization_protocol: 1` 和 `organization_drivers` 分别声明协议版本与各驱动的 `move`、`create` 能力。客户端遇到缺失或未知协议时禁用整理写入。普通 `writeText`、上传和删除不提供这些保证，不能用于降级。

- 两种整理 RPC 均须传入 `organization_protocol: 1`、`accountId`、`taskId` 和账号下的绝对文件路径 `path`。目标父目录须已存在。内核在同账号内串行处理整理写入，实时检查目标并在服务端拒绝重名。
- `moveForOrganization` 还需要 `destination` 和来自预览时 `list` 或 `stat` 的 `organizationVersion`（传为 `sourceVersion`）。内核重新核对源文件后一次请求完成改名和移动，确认后返回 `moved: true`。OneDrive 使用 `If-Match`。百度网盘只能在发起操作前核对文件 ID、大小和修改时间，无法排除复核后其他客户端同时替换源文件的情况。
- `createOrganizationText` 传入 `content`，成功时返回 `created: true`。百度网盘仅接受非空且不超过 4 MiB 的文本。OneDrive 使用冲突策略 `fail`，百度网盘预创建和合并均使用 `rtype=0`。
- 其余驱动未声明整理写入能力。写入遇到超时、取消或缺少明确回执时应重新扫描确认结果，不应自动重试或删除文件。

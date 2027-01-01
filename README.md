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

- 整理 RPC 传入 `organization_protocol: 1`、`accountId`、`taskId` 和账号下的绝对路径 `path`。同一账号的整理操作串行执行。移动和创建前须确保父目录存在。
- 115 Open、123 Open、Quark 和 GoogleDrive 额外声明 `idDirectories: true`。使用 `listForOrganization` 从挂载根目录按 ID 逐级列出完整目录，使用 `mkdirForOrganization` 逐级建目录。遇到重名路径必须停止。标记 `organizationBlocked` 的项目仅参与名称冲突检查，不能移动或进入 Google Drive 快捷方式的目标。
- `moveForOrganization` 需要 `destination` 和预览时的 `organizationVersion`（传为 `sourceVersion`），成功返回 `moved: true`。ID 网盘只接受整理列表的版本，按文件 ID、名称、大小和可用摘要复核结果。Google Drive 一次更新名称和父目录。115、123 和夸克跨目录改名可能分两步执行，每步均需核实。百度和 OneDrive 仍从 `list` 或 `stat` 获取版本，OneDrive 使用 `If-Match`。
- `createOrganizationText` 传入 `content`，成功返回 `created: true`。四个 ID 网盘只新建不超过 1 MiB 的 JSON 元数据。115、123 和夸克先上传随机临时文件再改名，Google Drive 直接创建新文件。百度网盘仅接受非空且不超过 4 MiB 的文本，预创建和合并均使用 `rtype=0`。OneDrive 使用冲突策略 `fail`。
- 其他设备同时修改文件仍可能引起冲突，Google Drive 还允许同目录下的重名文件。超时、取消或回执无法核实时应停止并重新扫描。如错误附带 `organizationPath`，请核查该中间路径，避免自动重试或删除文件。

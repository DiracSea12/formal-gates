# 平台接入与协议更新

`internal/host.Descriptor` 是配置、安装、生命周期和用量的同一描述对象。底层内建描述可供独立的配置/生命周期/计量调用读取。`internal/harness/native_provider.go` 的组合登记把该对象与原生执行能力绑定，所有执行和恢复都从 `host.LookupAdapter` 取得同一对象。

新增平台按以下步骤接入：

1. 在 harness 中实现一个薄 `nativeImplementation`：捕获有效配置、验证绑定、核实原始来源和启动身份、执行、从原始完成事实恢复；沿原 `ExecutionServices` 接纳权限和消息。
2. 在 `internal/host/host.go` 的内建描述表中提供一个完整 `*host.Descriptor`：该平台的配置默认值/校验、支持的安装路径和 hooks、普通确认通道 `Confirmation`，以及可用时的 `ReadUsage`。已核实宿主的表单一页只显示一题、选项旁可以写字时，再声明 `PagedFormClient`（该宿主的 MCP 客户端名）。已核实宿主在主会话结束回合时运行 hook、并能按 `ContinueTurn` 的回复继续同一轮时，声明 `Hook.TurnEndEvent`；宿主自己限制续接次数的再加 `LimitsTurnEnds`。
3. 在 `native_provider.go` 组合登记表中加入一项 `{provider, nativeImplementation}`；初始化按该 provider 取原描述并调用一次 `registerNativePlatform`。
4. 可安装平台另在 `internal/installation/platform_adapter.go` 登记安装适配：自定义路径、hook 写入器、控制 MCP 配置。

同宿主子代理派发是独立能力，由 `Descriptor.Children` 声明，只对已核实的宿主开放（当前为 Claude Code、Codex、DSH）。没有声明的平台执行自己主会话的任务时，沿独立运行器另开会话。不要向配置、生命周期或工作流计量规则增添名单。没有安装或用量能力的平台不声明相应能力。

仅当宿主明确拒绝本次权限请求（用户决定或宿主权限策略）时，平台层返回或包装 `harness.ErrHostPermissionRejected`，`nativeControl` 通道在 JSON-RPC 错误的 `data.code` 中返回 `HOST_PERMISSION_REJECTED`。取消、超时、断连、无通道、中止和校验失败均不得映射为拒绝。

已有平台协议更新只修改该平台的 native 文件、host 中的平台解析文件和对应测试/说明。用量解析读原始记录，保留准确计数、重复记录去重和结构性错误；恢复核实原执行身份及来源，不能制造新结果或计量。若公共能力合同确实改变，先明确影响。

验证新增/更新接缝：

```sh
go test -timeout=0 ./internal/harness -run '^(TestNativePlatformRegistrationCarriesAllPublicCapabilities|TestNativeAdapterEntriesImplementWholeBoundary)$'
go test -timeout=0 ./internal/host ./internal/lifecycle ./internal/settings
```

本地假平台在一个隔离进程里真实登记一次，经公共配置加载、受管 native 探测/启动/续用、原始身份/来源恢复、生命周期绑定和计量入口核验。两次不同输入产生不同实际子进程输出；同一对象接纳一次结果格式更新，不增加其他名单。该测试不代表新增真实宿主支持，也不声明假平台安装支持。

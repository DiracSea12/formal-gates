# 本地验证

修改 formal-gates 包自身时，使用这份清单：

```bash
GOCACHE="$(go env GOCACHE)"
GOMODCACHE="$(go env GOMODCACHE)"
export GOCACHE GOMODCACHE
export GODEBUG="${GODEBUG:+$GODEBUG,}memprofilerate=0"
gofmt -w <changed-go-files>
go test -timeout=0 -tags=qastructure,e2e ./cmd/... ./internal/...
go test -timeout=0 -race ./internal/installation ./internal/validate/... ./internal/cli ./internal/harness ./internal/mcp
go vet ./cmd/... ./internal/...
go build -o bin/formal-gates ./cmd/formal-gates
bin/formal-gates package validate --root .
bin/formal-gates canary portable --root . --format json
git diff --check
git diff --cached --check
```

`cmd/` 和 `internal/` 覆盖当前维护的 Go 包。`openspec/` 下保留的是验收证据。
测量全量执行耗时时，在测试命令中加 `-count=1`，确保实际执行全部用例。

测试进程会自动设置 `FORMAL_GATES_UNSAFE_NO_FSYNC=1`，它和它启动的 formal-gates
子进程因此跳过 fsync：测试文件都在用完即弃的临时目录里，不需要崩溃后恢复。这个
变量只供测试使用，正式运行不要设置，否则崩溃时可能丢失状态。

`internal/app` 中驱动真实 VCS 与原生 shell 进程的端到端用例带 `e2e`
构建标签：默认 `go test` 跳过它们并注明原因，只运行进程内用例；需要端到端覆盖
时显式加标签，例如：

```bash
go test -count=1 ./internal/app
go test -count=1 -tags e2e -timeout=60m ./internal/app
```

完整校验清单中的全量命令同样带上该标签（`-tags=qastructure,e2e`）。端到端用例需要
git、svn/svnadmin 与 p4/p4d 在 PATH 中；缺少时用例直接失败并指出缺少的工具，不以跳
过冒充已验证。

Windows 上使用 `bin\formal-gates.exe`。实机 host hook canary 是独立的一项，只
有在修改或声明某个 host 的自动拦截时才需要。这些检查不能替代用户授权的正式 run
中的独立审查。

QA 固定操作载荷与 Go 精确测试引用的解析契约见
[QA 固定操作契约](qa-operations.md)。解析只描述 invocation；实际执行与证据接纳
由对应执行入口负责。

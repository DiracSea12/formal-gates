## 命令与环境

- 准备的调用使用现场可用工具，并匹配执行平台。
- ARGV 操作逐字保留参数，不展开 shell 变量；SHELL 操作使用当前平台 shell。
- 工作区路径用程序提供的 `FORMAL_GATES_WORKSPACE` 环境变量：Windows 写 `"%FORMAL_GATES_WORKSPACE%"`，POSIX 写 `"$FORMAL_GATES_WORKSPACE"`。不要写死物理目录，执行目录由程序分配。
- 完整套件使用项目实际入口，并核对发现和运行的用例数量；空套件或零退出不能证明覆盖。

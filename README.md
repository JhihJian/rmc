# rmc

通过 SSH + tmux 给 agent 提供远端命令执行的 stdio MCP 服务。

设计上不实现任何通道协议，也不持有任何状态：

- **传输与认证**交给 SSH，设备清单就是 `~/.ssh/config`，权限就是没有配置的别名。
- **会话存活与可观测性**交给 tmux，运行中的任务可只读旁观；命令已结束的会话默认立即清理，需要事后回看时传 `keep=true`。
- **本进程**只做参数校验、命令封装和结果解析，进程退出后不留任何状态。

## 能力

| 工具 | 作用 |
| --- | --- |
| `exec` | 在目标设备执行一条命令，阻塞到结束或超时，返回退出码与终端输出。有 tmux 时会话化执行，无 tmux 时自动降级为直接 SSH 执行 |
| `list` | 列出本工具创建的会话，含是否已结束、空闲秒数、当前命令。归属按会话上的 `@rmc` 标记判断，与名字无关 |
| `read` | 读取某个会话的最近输出，不阻塞 |
| `kill` | 结束并删除会话，用于清理或中止运行中的任务 |

## 两条执行路径

`exec` 在每次执行前确认目标设备是否有 tmux，结果缓存 60 秒。

| | tmux 模式 | direct 模式（降级） |
| --- | --- | --- |
| 触发条件 | 目标设备有 tmux | 无 tmux，或检测缓存期内已知无 |
| 返回 `mode` | `tmux` | `direct` |
| 会话 | 已结束即清理；仍运行或 `keep=true` 时保留，返回 `session` | 无，`session` 字段省略 |
| 人旁观 | 可 `tmux attach -r` | 不可 |
| 事后回看 | 可 `read` | 不可 |
| `timeout_seconds` 语义 | 等待上限，超时后远端继续运行 | 硬超时，超时后本地 ssh 被终止，远端命令可能随之中断 |
| 命令传输 | base64，穿过两层 shell | stdin 交给远端 `sh -s`，不经过命令行解析 |

`list`、`read`、`kill` 在无 tmux 的设备上直接返回错误并说明原因，不做降级，因为没有会话这个概念。

检测失败（主机不可达、SSH 认证失败）不会降级，而是直接报错，避免把连接问题误判成能力缺失。

刚在设备上装完 tmux 时，最多 60 秒内仍可能走降级路径。

## 关键实现选择

**降级路径用 stdin 而不是命令行参数。** 直接 SSH 执行时把命令通过 `sh -s` 的标准输入送过去，命令内容不经过任何命令行解析，以 `-` 开头的文本也不会被 ssh 误当成选项。同时加 `-q` 抑制 sshd 的登录横幅，否则横幅会混进命令输出。

**tmux 模式下命令用 base64 传输。** 一次调用要穿过两层 shell：`ssh host <script>` 会把参数拼成字符串交给远端 login shell，tmux 的参数又要再经过一次解析。用 base64 编码后命令内容只含 `A-Za-z0-9+/=`，两层都不需要转义，引号、`$`、换行、分号可以原样传递。

**启动、等待、取退出码、取输出合并成一次 SSH 调用。** 远端脚本负责轮询 `#{pane_dead}`，Go 侧只等一次往返。单次执行约 0.85 秒固定开销，与命令本身耗时无关。

**结束检测用 tmux 的 `pane_dead_status`，不猜提示符。** 命令结束后的真实退出码由 tmux 内核给出，不需要哨兵字符串，也不需要匹配 prompt。

**会话归属用 tmux 用户选项标记，不用名字前缀。** 建会话时在会话上打 `@rmc 1`，`list` 用 `#{@rmc}` 过滤。名字前缀只能覆盖自动生成的名字，用户显式指定的会话名会被漏掉；反过来别的工具恰好用 `ret-` 命名也会被误收。

**会话选项只落自己的会话。** `remain-on-exit` 和 `@rmc` 都用 `-t` 指向本会话的窗口和会话，不用 `-g`，否则会把目标机的 tmux 全局配置改掉，影响用户自己的会话。

**输出用 `capture-pane -p -S -` 取全历史。** 默认的 `capture-pane` 只给可见屏（约 23 行），加 `-S -` 才能拿到完整缓冲。旧版 tmux 在 `remain-on-exit` 时插入的 `Pane is dead (...)` 提示行会被过滤掉。

## 构建与安装

```bash
make install   # 构建并安装到 ~/.local/bin/rmc
```

等价于：

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o rmc .
install -m 0755 rmc ~/.local/bin/rmc
```

`~/.local/bin` 在 PATH 里，安装后配置直接写 `"command": "rmc"` 即可。

单文件静态二进制，约 2.7 MB，无运行时依赖。启动约 5 毫秒，空闲 RSS 数 MB。

交叉编译到 ARM64 设备：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o rmc-arm64 .
```

## 接入 pi

先 `make install`，再写入 `~/.pi/agent/mcp.json`：

```json
{
  "mcpServers": {
    "rmc": {
      "command": "rmc",
      "description": "通过 SSH 在远端设备执行命令与操作 tmux 会话，设备清单取自 ~/.ssh/config",
      "exposure": "direct",
      "timeout": 300
    }
  }
}
```

也可以用命令行添加：

```bash
pi mcp add rmc --command rmc --timeout 300
```

`timeout` 需要大于 `exec` 的 `timeout_seconds`。pi 默认单请求 60 秒，工具默认阻塞 120 秒，不调整会导致客户端先超时。

stdio 方式不需要常驻服务、不需要端口、不需要 token，pi 启动时拉起进程，会话结束进程退出。

## 前置条件

1. 本机 `~/.ssh/config` 里已经有目标设备的免密配置。设备清单和跳板配置见 `DEVICES.md` 对应的运维记录。
2. 目标设备装有 tmux。版本低于 3.4 时 `remain-on-exit-format` 不可用，本工具不依赖它，只依赖 1.8 起就有的 `pane_dead_status`。

## 人怎么看 agent 在做什么

每个任务一个会话，自动生成的名字带 `ret-` 前缀，可读且不冲突。显式指定的名字同样会被 `list` 正确归属：

```bash
# 列出本工具创建的所有任务
ssh nm21 'tmux list-sessions -F "#{session_name} dead=#{pane_dead} idle=#{session_activity} managed=#{@rmc}"'

# 只读旁观，键盘输入无效，不会打断 agent
ssh -t nm21 'tmux attach -r -t ret-a1b2c3d4'```

`-r` 是关键：只读附加既能实时看到完整终端画面，又不会误操作。多个用户可以同时附加同一个会话。

任务结束后 pane 由 `remain-on-exit` 保留，可以事后回看输出和退出码。已结束会话的内存开销约 51 KB。

会话生命周期：`exec` 返回时命令已结束的，会话默认立即删除，不留残留；命令超时仍在运行的，会话一律保留，可继续 `read` 跟进或 `kill` 中止，运行结束后由 `kill` 或下一次操作清理。需要事后回看时传 `keep=true`。清理发生在远端脚本内，不产生额外的 SSH 往返。

## 并发

多个 agent 同时操作同一台设备时，各自拿到不同的会话名，互不干扰。实测三个并发任务总耗时等于单个任务耗时，没有串行。

需要注意 tmux 只隔离终端，不隔离设备上的共享资源。两个任务同时改同一个文件、同时用 apt、同时占同一个端口仍然会冲突。这类冲突要靠工作目录隔离和 `flock`，不在本工具职责内。

## 资源开销

在 1 GB 内存的 ARM64 设备上实测：

| 项 | 开销 |
| --- | --- |
| 一次 SSH 连接在目标机 fork 的 sshd | 约 12 MB，命令结束释放 |
| 一个活跃 tmux 会话 | 约 0.76 MB |
| 一个已结束但保留的会话 | 约 51 KB，仅在 `keep=true` 时产生 |
| 人 `attach -r` 旁观时 | 额外约 2 到 3 MB |

目标设备不需要安装任何额外服务，只用到本来就在跑的 sshd。

## 限制

- 一次 `exec` 只能跑一条命令。需要多条命令时用 `sh -c` 或写成复合命令，一个任务一个会话，不要复用会话连续发命令（那样会丢失上次的输出）。
- 超时后远端命令仍在运行，工具返回当前输出快照并给出提示。要继续看用 `read`，要中止用 `kill`。
- 输出上限 96 KiB，超出截断并标记，避免撑爆 agent 上下文。
- 不提供文件传输。传文件用 `scp`，或者让命令内部处理。

## 测试

```bash
go test ./...
```

单元测试覆盖参数校验、base64 封装不泄漏原始命令、状态解析、提示行过滤、截断和会话名生成。

## 部署

二进制安装到 `~/.local/bin`，与源码目录分离，`mcp.json` 指向安装后的位置：

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o rmc .
install -m 755 rmc ~/.local/bin/rmc
```

更新后需要重启 pi 或执行 `/reload`，MCP 服务才会用上新版本。

## 名称与暴露

MCP 工具全名由 pi 决定，格式为 `mcp__<server>__<tool>`，前缀和双下划线无法去除。当前全名：

| 工具 | 全名 |
| --- | --- |
| `exec` | `mcp__rmc__exec` |
| `list` | `mcp__rmc__list` |
| `read` | `mcp__rmc__read` |
| `kill` | `mcp__rmc__kill` |

保持可读性优先，不再压缩。

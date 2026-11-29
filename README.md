# rmc

通过 SSH + tmux 给 agent 提供远端命令执行的 stdio MCP 服务。

设计上不实现任何通道协议，也不持有任何状态：

- **传输与认证**交给 SSH，设备清单就是 `~/.ssh/config`，权限就是没有配置的别名。
- **会话存活与可观测性**交给 tmux。每个 agent 会话（rmc 进程）自动拥有一个专属 tmux 会话和最多 4 个窗口，跨调用复用，人 attach 一次即可旁观全程。
- **本进程**只做参数校验、窗口槽位调度、命令封装和结果解析，进程退出后 tmux 会话成为孤儿，不阻塞任何东西。

## 能力

| 工具 | 作用 |
| --- | --- |
| `exec` | 在目标设备执行一条命令，阻塞到结束或超时，返回退出码与终端输出。自动使用本进程专属 tmux 会话的窗口，并发自动切窗（上限 4）；无 tmux 时降级为直接 SSH 执行 |
| `list` | 列出设备上的 tmux 会话，含是否已结束、空闲秒数、当前命令。归属按会话上的 `@rmc` 标记判断，与名字无关 |
| `read` | 读取专属会话某个窗口的最近输出，默认最近一次 exec 的窗口，不阻塞 |
| `kill` | 结束任务：传 `window` 结束单个窗口，省略时删除整个专属会话；传 `session` 清理指定会话（含历史遗留孤儿），无归属标记的一律拒绝 |

## 两条执行路径

`exec` 在每次执行前确认目标设备是否有 tmux，结果缓存 60 秒。

| | tmux 模式 | direct 模式（降级） |
| --- | --- | --- |
| 触发条件 | 目标设备有 tmux | 无 tmux，或检测缓存期内已知无 |
| 返回 `mode` | `tmux` | `direct` |
| 会话 | 专属会话 `ret-<实例ID>`，最多 4 窗口，跨调用复用 | 无 |
| 人旁观 | 可 `tmux attach -r` | 不可 |
| 事后回看 | 可 `read` | 不可 |
| `timeout_seconds` 语义 | 等待上限，超时后远端继续运行 | 硬超时，超时后本地 ssh 被终止，远端命令可能随之中断 |
| 命令传输 | base64 到远端落盘为作业脚本，交窗口内联 runner 执行 | stdin 交给远端 `sh -s`，不经过命令行解析 |

`list`、`read`、`kill` 在无 tmux 的设备上直接返回错误并说明原因，不做降级，因为没有会话这个概念。

检测失败（主机不可达、SSH 认证失败）不会降级，而是直接报错，避免把连接问题误判成能力缺失。

刚在设备上装完 tmux 时，最多 60 秒内仍可能走降级路径。

## 关键实现选择

**降级路径用 stdin 而不是命令行参数。** 直接 SSH 执行时把命令通过 `sh -s` 的标准输入送过去，命令内容不经过任何命令行解析，以 `-` 开头的文本也不会被 ssh 误当成选项。同时加 `-q` 抑制 sshd 的登录横幅，否则横幅会混进命令输出。

**tmux 模式下窗口运行内联执行循环（runner），命令落盘执行且输出双路分流。** 建窗时在窗口前景 PTY 启动一个轻量 POSIX sh runner（随窗口生命周期销毁，目标机零预装）。每次 `exec` 将命令体经 base64 传到远端写入独立作业脚本 `job.<seq>.sh` 投递给 runner；runner 在窗口内打印 `[rmc <seq>]` 明文标题与命令体，随后通过 `mkfifo` + `tee -i` 把 `stdout`/`stderr` 同步写入窗口终端（供人实时旁观）和独立结果文件 `out.<seq>.log`（供返回给调用方）。整个过程不经交互式 `bash -i` 键入，因此不受 `copy-mode` 吞按键、readline 补全、`!` 历史展开或终端宽度折行干扰。

**启动、等待、取退出码、取输出合并成一次 SSH 调用。** Go 侧与远端脚本通过 `tmux wait-for -L/-U` 具名锁做零轮询同步（配合远端 `sleep` watchdog 实现超时保护），命令结束立即唤醒并返回，无需 0.2s 轮询 `capture-pane`。

**纯净输出直接来自独立日志文件，不靠哨兵与截屏切片。** 每条命令的输出天然隔离在当次 `out.<seq>.log` 中，退出码保存在 `rc.<seq>`，不受 `history-limit` 挤出历史影响，也无需剥离提示符和键入回显。`read` 优先读取最近一次任务的 `out.<seq>.log` 尾部，缺失时再回退 `capture-pane -p -J`。

**窗口槽位状态机在 Go 侧，中止决策永远不在工具。** 每主机 4 个槽位对应窗口 0-3，三态：空闲、执行中、转后台（超时返回但命令还活着）。任何终态不明的路径（SSH 失败、上下文取消）一律保守地转后台。窗口空闲与否由远端 runner 的状态文件 `busy` 与进程存活守卫裁决：有命令在跑则拒绝复用，返回 status 4 并附运行中命令摘要与 read/kill 指引。pane 死亡或 runner 缺失时自动重建。orphan 复用按轮换游标尝试，被拒后自动换下一个窗口。

**会话归属用 tmux 用户选项标记，不用名字前缀。** 建会话时在会话上打 `@rmc 1`，`list` 用 `#{@rmc}` 过滤。名字前缀只能覆盖自动生成的名字，用户显式指定的会话名会被漏掉；反过来别的工具恰好用 `ret-` 命名也会被误收。

**会话选项只落自己的会话。** `remain-on-exit` 和 `@rmc` 都用 `-t` 指向本会话的窗口和会话，不用 `-g`，否则会把目标机的 tmux 全局配置改掉，影响用户自己的会话。

**`kill` 同步清理临时目录。** 结束单个窗口或整会话时顺带清理 `/tmp/rmc-<uid>-<session>` 下对应目录，不在目标机留残余临时文件。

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

两种方式，可并存：MCP 接入提供远端工具，扩展接入把本机 bash 也路由进 tmux。

### 方式一：MCP 工具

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

### 方式二：本地 bash 走 tmux（pi 扩展）

`pi/rmc-local-bash.ts` 把 pi 内置的 `bash` 工具和 `!` 命令覆盖为经 rmc 执行，默认目标 `ssh localhost`。本机命令因此也拥有 tmux 的全部可观测性：人可 attach 旁观、超时命令留在窗口继续跑、Esc 中止不杀进程。

```bash
ln -sf <仓库路径>/pi/rmc-local-bash.ts ~/.pi/agent/extensions/rmc-local-bash.ts
```

前置条件：`rmc` 在 PATH 中且 `ssh localhost` 免密可用。可用环境变量覆盖：`RMC_LOCAL_BIN`（默认 `rmc`）、`RMC_LOCAL_HOST`（默认 `localhost`）。用 `/rmc-local` 查看通道状态与当前 tmux 会话名。

实现说明：扩展内常驻一个 rmc 子进程走 JSON-RPC stdio（独立于 MCP 接入的那份实例），每个命令组装为「cd 到 pi 的 cwd + 透传 PI_* 环境变量 + bash -c 原命令」后经 base64 进入 tmux 窗口；pi 会话退出时自动删除对应 tmux 会话。超时、截断、输出上限等语义与内置 bash 一致，但 bash 工具的实时流式预览在此路径下不生效（输出在命令结束时一次性返回，中途可 attach 旁观）。

### 前置条件

1. 本机 `~/.ssh/config` 里已经有目标设备的免密配置。设备清单和跳板配置见 `DEVICES.md` 对应的运维记录。
2. 目标设备装有 tmux。版本低于 3.4 时 `remain-on-exit-format` 不可用，本工具不依赖它，只依赖 1.8 起就有的 `pane_dead_status`。

## 人怎么看 agent 在做什么

每个 rmc 进程（即每个 agent 会话）启动时自动生成一个专属 tmux 会话，名字带 `ret-` 前缀，最多 4 个窗口（window 0-3）。人只需 attach 一次就能旁观该 agent 在这台设备上的全部活动：

```bash
# 找到本工具的会话（带 @rmc 标记）
ssh nm21 'tmux list-sessions -F "#{session_name} managed=#{@rmc}"'

# 只读旁观，键盘输入无效，不会打断 agent
ssh -t nm21 'tmux attach -r -t ret-a1b2c3d4'
```

`-r` 是关键：只读附加既能实时看到完整终端画面，又不会误操作。多个用户可以同时附加同一个会话。

窗口运行内联执行循环，每次执行先打印 `[rmc <seq>]` 与明文命令体再实时打印输出与退出状态，attach 旁观无需解码。命令结束后由 `remain-on-exit` 保留画面，窗口历史保留不清空。已结束窗口的内存开销约 51 KB。

## 会话与窗口生命周期

- agent 不传会话参数。一个 rmc 进程在一台设备上只建一个 `ret-<实例ID>` 会话，跨调用持续复用，进程结束后会话成为孤儿，`list` 可见，`kill` 传 `session` 可清。
- 并发命令自动分配空闲窗口，上限 4。四个窗口都在跑时立即报错并返回各窗口状态（谁在等待返回、谁已转后台），不排队：agent 拿到明确状态后可以 `read` 收结果或 `kill window=N` 结束单个任务再重试。
- 超时返回后命令仍在窗口里跑（orphan），可 `read` 跟进；之后任何 exec 拿不到空闲窗口时会回收最早转后台的窗口，复用即中止其旧命令。
- 归属探测走 `list-sessions` 加精确名比对（不用 `-t`，避开旧版前缀误命中）。存在但无 `@rmc` 标记的会话视为用户自建：`exec` 拒绝复用，`kill` 拒绝删除；目标不存在时 kill 幂等成功。

## 并发

同一台设备上，多个 rmc 进程各自有独立实例会话，互不干扰。一个进程内部最多 4 窗口并行，实测多个并发任务总耗时等于单个任务耗时，没有串行。

需要注意 tmux 只隔离终端，不隔离设备上的共享资源。两个任务同时改同一个文件、同时用 apt、同时占同一个端口仍然会冲突。这类冲突要靠工作目录隔离和 `flock`，不在本工具职责内。

## 资源开销

在 1 GB 内存的 ARM64 设备上实测：

| 项 | 开销 |
| --- | --- |
| 一次 SSH 连接在目标机 fork 的 sshd | 约 12 MB，命令结束释放 |
| 一个活跃 tmux 会话（含最多 4 窗口） | 约 0.76 MB 起 |
| 一个已结束但未复用的窗口 | 约 51 KB |
| 废弃进程遗留的孤儿会话 | 每个约 1 MB，`kill` 传 `session` 可清 |
| 人 `attach -r` 旁观时 | 额外约 2 到 3 MB |

目标设备不需要安装任何额外服务，只用到本来就在跑的 sshd。

## 限制

- 一次 `exec` 只能跑一条命令。需要多条命令时用 `sh -c` 或写成复合命令。
- 本工具不中止运行中的命令。复用窗口时若上一条命令还在跑，复用被拒绝并提示运行中命令与处理建议（read 等待、kill 结束、换空闲窗口）；四个窗口都在跑时同理，不排队不中止。
- 超时后远端命令仍在窗口里运行，工具返回当前输出快照并给出提示。要继续看用 `read`，要中止单个任务用 `kill` 传 `window`（这是唯一的中止途径，只能由调用方显式发起），要清理整个会话（含历史遗留孤儿）用 `kill` 传 `session`。
- 输出上限 96 KiB，超出截断并标记，避免撑爆 agent 上下文。
- 不提供文件传输。传文件用 `scp`，或者让命令内部处理。

## 测试

```bash
go test ./...
```

单元测试覆盖参数校验、base64 封装不泄漏原始命令、脚本约束（不动全局配置、归属精确探测、守卫不中止运行中命令、wait-for 同步与 watchdog 清理、read/kill 临时文件处理）、状态解析、提示行过滤、截断、实例会话名唯一性，以及窗口槽位状态机的获取、orphan 轮换、满载报告与复位。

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

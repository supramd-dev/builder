# 命令行

`md-builder` 这个二进制既是服务端,也是它自带的命令行工具。不带子命令时
启动服务;其余动作都是子命令,参数写在子命令名字**之后**:

```sh
md-builder                      # 启动服务(默认动作)
md-builder -config FILE         # 指定配置文件启动服务
md-builder adduser -username alice -email alice@example.com
md-builder seed -dsn ./md-builder.db
md-builder run -entry cpu

md-builder -h                   # 二进制自身的参数
md-builder run -h               # 某个子命令的参数
```

参数必须放在子命令之后 —— 写 `md-builder run -entry cpu`,而不是
`md-builder -entry cpu run`。成功时退出码为 `0`,否则非零,因此可以直接
用在脚本和 CI 里。

## `run` —— 在本机运行一个矩阵条目

唯一不需要服务端的命令。在已经放着代码和 `md-builder.yaml` 的目录里启动
(把 clone 视为已完成),它就地把一个矩阵条目的各个阶段跑完。

```sh
cd ~/src/my-solver
md-builder run                         # 询问跑哪个条目,然后运行
md-builder run -entry cpu,mpi          # 直接指定条目(按 tags)
md-builder run -list                   # 列出条目就退出
md-builder run -stage unit,performance # 只跑这些阶段
md-builder run -artifacts /tmp/out     # 指定工件目录
md-builder run -keep-going             # 某阶段失败后仍跑互不依赖的阶段
```

它是**完全离线**的:不连接任何东西 —— 不连服务端、不连数据库、不走
SSH —— 也不在任何地方留下记录。它的产物**不会进入服务端**:它写下的性能
报告不会出现在 Performance 页面的历史里,矩阵上的格子也不会变化。这正是
它的定位:写代码时随手做的检查,而不是一条被记录下来的结果。要把结果放到
仪表板上,让服务端去跑同一个条目(一次推送、*Run* 页的 yaml 触发,或派发
的提交)。

| 参数 | 默认值 | 含义 |
|---|---|---|
| `-yaml PATH` | 代码目录下的 `md-builder.yaml` | 要读取的矩阵文件 |
| `-dir PATH` | 当前工作目录 | 代码目录 —— 也就是 `MD_CODE_DIR` 指向的位置 |
| `-entry TAGS` | *(询问)* | 要跑的条目,按 tags 指定,逗号分隔(`-entry cpu,mpi` 匹配 `tags: [cpu, mpi]`) |
| `-stage LIST` | 条目的全部阶段 | `build`、`unit`、`performance`、`regression`(`performance` 可简写 `perf`) |
| `-artifacts DIR` | 代码目录下的 `.md-builder-run/artifacts` | 工件复制到哪里 |
| `-commit SHA` | `git rev-parse HEAD`;非仓库时为空 | `MD_COMMIT` 的值 |
| `-timeout SECS` | 条目自身的超时 | 覆盖所有阶段的超时 |
| `-keep-going` | 关 | 某个阶段失败后仍运行互不依赖的阶段 |
| `-list` | 关 | 只列出条目,不运行 |

阶段看到的环境与在环境机上完全一致,因为脚本来自 runner 用的同一个生成器:
内置的 `MD_*` 变量(`MD_CODE_DIR` 是代码目录,`MD_TASK_DIR` 是工件目录)、
条目的 `env` 与 `variables`、yaml 的工作目录语义(相对路径相对于代码
目录),以及每条命令一层的 `timeout` 包装。

任务图的规则也照搬:条目定义了 build 时,测试阶段等待它;上游失败的阶段
之后的阶段是 **skipped**,整个运行以非零退出 —— 除非给了 `-keep-going`。
唯一刻意的差别是回归用例串行执行,而不是像派发的图那样并行 —— 一个终端
里,几个用例交错的输出没法看。

每个阶段在自己的子目录里写文件:

```
.md-builder-run/artifacts/
  build/                 output.log + build.artifacts 列出的文件
  unit/                  output.log + unit.artifacts 列出的文件
  performance/           output.log + 报告文件(bench.json 等)
  regression_case-heat/  output.log + 该预设的 artifacts
```

`output.log` 是阶段合并后的 stdout 与 stderr。yaml 在 `artifacts` 里写了、
但命令没有产出的文件,只在日志里记一句,不算失败 —— 与 runner 的规则
一致。机器上没有 `timeout` 命令时(macOS 上叫 `gtimeout`)只提示一次,
那次运行不强制超时。

## `adduser` —— 创建账号

```sh
md-builder adduser -username alice -email alice@example.com
md-builder adduser -admin -username root -email root@example.com
md-builder adduser -username bot -email bot@example.com -password 's3cret!'
```

| 参数 | 含义 |
|---|---|
| `-username` | 账号名(必填) |
| `-email` | 邮箱(必填) |
| `-password` | 省略时从终端交互读取,不回显 |
| `-admin` | 创建管理员 |
| `-dsn` | 要写入的数据库(默认取服务端配置的 `database.dsn`) |
| `-config` | 读取默认值的服务端配置文件 |

`-admin` 是**创建管理员的唯一途径**:API 和界面都不能设置角色,全新安装
的第一个账号也是这样建出来的(只有数据库还空着时,引导页才会创建账号)。
见[账号](#/docs/getting-started)。

## `seed` —— 演示数据

```sh
md-builder seed             # 往空库里灌演示数据
md-builder seed -force      # 先删掉遗留的演示任务
```

写入一个演示用户、三台环境、六个提交及其任务图 —— 连同运行历史、日志和
工件 —— 这样不需要真的 Git 仓库或测试机,仪表板、任务图和运行页就有东西
可看。它是幂等的:提交会去重,已经跑完的格子保持原样。

| 参数 | 含义 |
|---|---|
| `-dsn` | 要写入的数据库 |
| `-force` | 删除演示环境的任务(含运行、日志、工件)后重建 |
| `-config` | 读取默认值的服务端配置文件 |

演示工件存放在对象存储里,所以 `seed` 需要和服务端相同的 `objectStorage`
配置段。

## `serve` —— 默认动作

```sh
md-builder                                  # 监听 :8080
md-builder -config /etc/md-builder/server.yaml
```

只有一个参数:`-config` 指定服务端配置文件。其余的一切 —— 监听地址、
数据库、worker 数量、对象存储、前端构建 —— 都来自这个文件,而其中每个键
都可以被环境变量覆盖:

| 环境变量 | 覆盖的键 |
|---|---|
| `MD_BUILDER_CONFIG` | 配置文件本身(因此可以省略 `-config`) |
| `MD_BUILDER_ADDR`、`MD_BUILDER_PORT` | `server.addr`、`server.port` |
| `MD_BUILDER_DSN` | `database.dsn` |
| `MD_BUILDER_DIST` | `dist`(要托管的前端构建) |
| `MD_BUILDER_WORKERS`、`MD_BUILDER_DISABLE_WORKER` | `worker.count`、`worker.enabled` |
| `MD_BUILDER_PUBLIC_URL` | `server.publicURL`(GitLab 登录回调的源) |
| `MD_BUILDER_LOG_PART_BYTES`、`MD_BUILDER_LOG_MAX_STORED`、`MD_BUILDER_LOG_MAX_FILE`、`MD_BUILDER_LOG_SPOOL_DIR` | `logs` 段 |
| `MD_BUILDER_S3_ENDPOINT`、`MD_BUILDER_S3_ACCESS_KEY`、`MD_BUILDER_S3_SECRET_KEY`、`MD_BUILDER_S3_BUCKET`、`MD_BUILDER_S3_REGION`、`MD_BUILDER_S3_PREFIX` | `objectStorage` 段 |

值不合法是硬错误,不会悄悄回退。容器镜像就是用这些环境变量配置的;部署
细节见[快速上手](#/docs/getting-started)。

## 退出码

| 退出码 | 含义 |
|---|---|
| `0` | 成功 —— 对 `run` 而言:这次该执行的阶段全部通过 |
| `1` | 失败 —— 某阶段失败、文件读不了、账号建不出来 |
| `2` | 命令行本身有问题(未知参数、参数缺值) |

因上游失败而 **skipped** 的阶段仍让 `run` 以 `1` 退出:那次运行没有通过。
`-list` 总是退出 `0`。

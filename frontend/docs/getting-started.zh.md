# 快速上手

## 第一次启动:引导页

数据库里**一个账号都没有**时,站点打开的是引导页而不是登录表单。
引导页分三个板块:

1. **代码仓库** —— 待测试的 GitLab 仓库,以及可选的 Project Access Token
   (`read_repository` 权限)。token 留空表示公开仓库。
2. **管理员账号** —— 用户名、邮箱、密码。站点的第一个账号一定是管理员。
3. **GitLab webhook** —— 无需填写:给出要粘贴到 GitLab 的 webhook URL
   (项目 → Settings → Webhooks)、要勾选的触发事件,并说明登录后到
   **Settings → Webhook** 复制 secret token。

确认后,仓库与账号在同一个事务里写入,并直接以新管理员身份登录,因此
这一页会直接把你带进 dashboard。任何一个字段被拒绝,就什么都不写。

这一页**只会出现一次**:服务器只在没有任何账号时提供它,第一个账号一旦
存在(在这里创建的、`adduser` 创建的、`seed` 创建的)就永久关闭。这也意味着
第一个账号是唯一无法用别的方式创建的账号 —— 管理员需要由管理员来创建,
所以在空库上引导页是唯一的入口。

它背后的接口是未认证的(此时还没有会话可用),所以窗口被刻意收得很窄:
**空库**在完成引导前不要暴露在公网上 —— 第一个打开引导页的人就抢到了管理员
账号。一旦存在任何账号,接口返回 `409` 且不做任何事。

## 账号

除了那第一个管理员之外,平台**没有本地注册界面**。用户通过服务器上的
`adduser` CLI 子命令创建;Web 界面负责登录,以及在管理员配置了
[GitLab 登录](#/docs/site-configuration)之后,由 GitLab 完成的自助注册 ——
这类新账号还需要管理员在 **Settings → Users** 中批准后才能登录。

```sh
# 交互式输入密码(隐藏,从终端读取):
go run ./server adduser -username alice -email alice@example.com

# 或者直接传入密码:
go run ./server adduser -username alice -email alice@example.com -password 's3cret!'

# 选择其他数据库:
go run ./server adduser -username alice -email alice@example.com -dsn 'postgres://...'
```

会话以 64 位随机十六进制 token 的形式存放在数据库中,7 天后过期。
密码使用 bcrypt(代价 12)哈希存储。

## 演示数据

在没有真实 git 服务或 SSH 节点时,可以先灌入演示数据,再浏览各个
仪表板(用户 `demo` / `demo-pass-123`,三个模拟环境、五次推送、
回归/单元/构建运行报告,以及两个带日志的已完成任务图):

```sh
make seed-demo          # 或:go run ./server seed
make seed-demo FORCE=1  # 重建演示任务图
```

然后(重新)启动服务器,用 `demo` 登录。

`seed` 会创建 `demo` 账号,因此该数据库上不会再出现引导页 —— 需要管理员时用
`adduser -admin -username root -email root@example.com` 创建。

## 数据库选择

DSN 取自服务端配置文件的 `database.dsn`;文件里没写时默认使用本地
SQLite 文件 `md-builder.db`。环境变量 `MD_BUILDER_DSN` 会覆盖两者。

```sh
export MD_BUILDER_DSN='postgres://user:pass@localhost:5432/mdbuilder?sslmode=disable'
```

## 启动服务

```sh
go run ./server                       # http://localhost:8080
go run ./server -config /etc/md-builder/server.yaml
```

`-config` 指定服务端配置文件,也是服务端唯一的命令行参数:监听地址、
数据库、worker 数量都来自这个文件。`-h` 会列出程序与各个子命令的参数。

这个二进制也能在**不需要服务端**的情况下跑一个矩阵条目:`md-builder run`,
在已经放着代码和 `md-builder.yaml` 的 checkout 里启动,就地执行该条目的
各个阶段,而且完全离线 —— 不连服务端、不连数据库、不走 SSH。想在自己的
机器上复现某个阶段的失败,这是最快的办法;见[命令行 → `run`](#/docs/cli)。

```yaml
server:
  addr: 127.0.0.1   # 主机或 主机:端口;留空表示监听所有网卡
  port: 9000        # 0 表示取 addr 里的端口,都没有则为 8080
```

配置文件里还有服务端必需的对象存储配置(见
[对象存储(MinIO)](#/docs/object-storage))和 `worker` 执行池。可以复制
`md-builder-server.example.yaml` 作为起点。

每个配置项都有对应的环境变量,环境变量优先于文件,容器部署通常就用
这种方式:`MD_BUILDER_ADDR` 与 `MD_BUILDER_PORT` 对应监听地址,
`MD_BUILDER_DSN` 对应数据库,`MD_BUILDER_DIST` 对应前端构建产物,
`MD_BUILDER_WORKERS` 与 `MD_BUILDER_DISABLE_WORKER` 对应执行池,
`MD_BUILDER_S3_*` 对应对象存储。

## 用 Docker 或 Podman 部署

仓库自带 `Dockerfile` 与 `docker-compose.yml`,会把服务端和一份 MinIO
一起启动。compose 只负责运行镜像、不负责构建,所以要先构建服务端镜像
(或者从镜像仓库拉取):

```sh
docker build -t genshen/md-builder:1.0 .   # 或者:podman build ...
export MINIO_ROOT_PASSWORD='换成一个足够长的密码'
mkdir -p data/md-builder data/minio   # 第一次 up 之前先建好
sudo chown 10001:10001 data/md-builder   # 服务端以 uid 10001 运行
docker compose up -d                  # 或者:podman compose up -d
```

整个过程不需要任何配置文件:compose 文件里除了 MinIO 密码之外每一项
都有默认值,密码从环境变量读取(没设置就拒绝启动)。其它默认值同样
可以用环境变量覆盖 —— 例如 `MD_BUILDER_PORT=9000 docker compose up -d`
会同时改掉监听端口和映射到宿主机的端口。

两个服务运行的镜像都是 `genshen/md-builder:1.0`,其中的 `1.0` 就是变量
`MD_BUILDER_TAG`。要换成别的 tag,先用该名字构建,再把变量设成同一个
值:

```sh
docker build -t genshen/md-builder:1.1 .
MD_BUILDER_TAG=1.1 docker compose up -d
```

配置项比 compose 变量更多时,写成文件更方便:挂载到
`/app/md-builder-server.yaml`(镜像的工作目录就是 `/app`,服务端默认
会读这个路径),同时去掉对应的 `MD_BUILDER_*` 变量即可。环境变量优先
于文件,两者可以混用。

之后界面在 <http://localhost:8080>,MinIO 控制台在
<http://127.0.0.1:9001>。

部署写入的所有数据都留在这两个目录里 —— 数据库在 `data/md-builder`,
桶数据在 `data/minio` —— 因此备份就是把 `data/` 拷走。这两个目录需要
自己先建好:Docker 会自动创建不存在的挂载源目录,但所有者是 root,
而 root 属主的目录容器里的用户写不进去。

服务端以 uid 10001 运行,而 bind mount 的属主取自宿主机目录、不是镜像
—— 镜像里对 `/data` 的 `chown` 只对 named volume 生效。所以在 Linux 上,
第一次 `up` 之前这个目录必须对该 uid 可写,办法是把属主让出去:

```sh
sudo chown 10001:10001 data/md-builder
```

或者让容器以你自己的身份运行 —— 用 `id -u`/`id -g` 查出来,设成
`MD_BUILDER_UID`/`MD_BUILDER_GID`,文件也就仍然归你所有。macOS 上这一
点看不出来,因为文件共享会映射属主。

两样都不做,服务端就建不出 SQLite 文件:启动时会以 `open store: open
db: unable to open database file ... (14)` 退出 —— 14 是 SQLite 的
`SQLITE_CANTOPEN`,消息里那句 "out of memory" 并不是真正的原因 —— 重启
策略会把它变成不停重启。而 MinIO 照样能起来,因为它的镜像以 root 运行,
所以看起来像是只有服务端出问题。

因为没有注册界面,第一个账号仍然要用命令行创建。`cli` 服务与
服务端共用同一个数据库和对象存储:

```sh
docker compose --profile tools run --rm cli adduser -username alice -email alice@example.com
```

密码会以交互方式读取(也可以用 `-password` 传入,但那样密码会留在
shell 历史里)。需要演示数据时,`seed` 走同一条路。

加上 `-admin` 创建的是**管理员** —— 可以在 **Settings → Users** 里管理
其他账号的账号(见[站点配置 → 用户账号](#/docs/site-configuration))。
命令行是创建管理员的唯一途径,所以在服务端执行:

```sh
docker compose --profile tools run --rm cli adduser -admin -username root -email root@example.com
```

不用 compose 也可以,直接构建镜像即可 —— 镜像里是一个静态二进制
文件加上构建好的前端,运行在 Alpine 上,全部配置也可以来自环境变量:

```sh
docker build -t genshen/md-builder:1.0 .
mkdir -p data/md-builder
docker run -d --name md-builder -p 8080:8080 \
  --user "$(id -u):$(id -g)" \
  -v "$PWD/data/md-builder:/data" \
  -v "$PWD/md-builder-server.yaml:/app/md-builder-server.yaml:ro" \
  -e MD_BUILDER_S3_ENDPOINT=minio.example.com:9000 \
  -e MD_BUILDER_S3_ACCESS_KEY=... -e MD_BUILDER_S3_SECRET_KEY=... \
  -e MD_BUILDER_S3_BUCKET=md-builder \
  genshen/md-builder:1.0
```

无论是容器还是直接跑在宿主机上,服务端都需要对象存储才能启动:启动
时存储不可达就会**退出**(见
[对象存储(MinIO)](#/docs/object-storage))。compose 里的重启策略正是
用来等 MinIO 就绪的;如果它一直重启不停,说明地址或凭据配错了,
`docker compose logs md-builder` 会说明是哪一种。

## 首次运行清单

1. 用 `adduser` 创建用户并登录。
2. **Settings**:配置被测试的代码仓库(见
   [站点配置](#/docs/site-configuration));仓库为私有
   时,配置 Project Access Token(项目访问令牌)。
3. **运行环境**(Runner Envs):注册至少一个测试环境并打上标签(见
   [测试环境](#/docs/environments))。
4. **代码仓库**:添加 md-builder.yaml 测试矩阵(见
   [测试矩阵](#/docs/test-matrix))。
5. **GitLab**:添加指向服务器的 push 事件 webhook(见
   [GitLab webhooks](#/docs/webhooks))。
6. 推送一个提交 —— 仪表板(见
   [仪表板与报告](#/docs/dashboard))会随着任务图的运行逐步填充
   (见 [Runner 与任务](#/docs/runner-strategy))。

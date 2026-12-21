# DockerManager

Go 编写的单活 Docker 控制面，包含 Vue 管理面板。Agent 主动连接主控，主控负责鉴权、节点与集群、按优先级和权重调度、资源预留和幂等生命周期操作。

![控制面与节点关系](docs/images/architecture.svg)

详细边界见 [架构设计](docs/architecture.md)，请求协议见 [API](docs/api.md)，能力差距与后续规划见 [路线图](docs/roadmap.md)。SFE 新购使用 DockerManager，旧付费实例继续按持久化 provider 使用翼龙。新实例可按套餐启用停机备份、恢复前回退副本和 ext4 数据卷硬配额。迁移与备份归档均限 10 GiB、10 万个文件和目录，拒绝链接或特殊文件。恢复保留原目录，迁移保留源卷。

## 编译与验证

需要 Go 1.24+、Node 22.22.1+、pnpm 10.20.0、Python 3.9+。

```bash
go test -timeout 60s ./...
go vet ./...
cd web
pnpm install --frozen-lockfile
pnpm build
cd ..
python3 tests/deployment_test.py
bash scripts/package.sh v0.1.0 amd64
bash scripts/package.sh v0.1.0 arm64
```

产物为 `dist/dockermanager_<版本>_linux_<架构>.tar.gz`。每个压缩包包含二进制、完整前端、部署脚本、systemd unit、配置示例、README、版本号和文件 SHA256 清单；包内根目录没有额外项目套层。发布包不含数据库、密钥或开发依赖。

GitHub Actions 对 main、PR 和手动触发执行测试、构建并上传完整压缩包；`v*` 标签将压缩包发布到 GitHub Release。版本号 `latest` 用于普通分支构建，下载服务器更新时应保留上一版包。

## 部署

目标为 Linux amd64/arm64、systemd、Python 3.9+。从源码或可信发布包取得 `deploy.py`，脚本只下载一个完整压缩包：

```bash
sudo python3 deploy.py \
  --download-base-url downloads.example.com/releases \
  --version v0.1.0 \
  --public-url https://manager.example.com
```

下载路径为 `https://downloads.example.com/releases/dockermanager_v0.1.0_linux_amd64.tar.gz`。不带协议默认 HTTPS；子目录完整保留。可用 `--print-url` 只检查 URL，或用 `--archive /path/package.tar.gz` 从本地完整包安装。可传 `--sha256 <可信发布摘要>` 核验整个包；包内清单用于检测文件损坏，不代替发布者身份验证。

`--public-url` 是浏览器访问的根 origin，仅首次配置需要，不能带 API 路径前缀。下载地址与主控地址相互独立。

首次安装会生成独立的管理员和服务密钥，存入 `/etc/dockermanager/config.env`，权限为 0600，不在终端打印。管理员从受保护配置读取 `DM_ADMIN_TOKEN` 登录；`DM_SERVICE_TOKEN` 仅交给受信任业务后端。不要把两种密钥放入前端代码。

服务默认只监听 `127.0.0.1:8080`，由现有 Nginx/Caddy 提供 HTTPS，转发整个根路径。例如 Caddy：

```caddyfile
manager.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

浏览器从 `/` 访问面板；API 固定在 `/api/v1/*`。部署后验证 `/healthz`、登录和页面静态资源。环境配置可调整 `DM_LISTEN`、`DM_DB`、`DM_WEB_DIR`；放在反向代理后时把代理网段写入 `DM_TRUSTED_PROXIES`（逗号分隔 CIDR），登录限流才按真实客户端地址计数，否则所有请求共用代理地址的计数。`DM_LISTEN` 不是 loopback 时必须配置 `DM_TLS_CERT_FILE` 与 `DM_TLS_KEY_FILE`（TLS 1.2+），否则拒绝启动；仅当可信内网反代终结 TLS 时可设置 `DM_ALLOW_PLAINTEXT_LISTEN=true`。默认数据文件为 `/var/lib/dockermanager/control.db`。

## 升级与恢复

SFE 切换顺序为主控 → Agent → SFE API → SFE Web。新调度只选 `ready=true` 且 `resourceReports=true` 的节点。备份套餐还要求 `backupSupported=true`，磁盘套餐要求同一节点有足够的 `diskMiB` 余量。旧节点仍可服务原有实例。启用新套餐后，先迁出有硬配额的实例并处理完在途任务，才能降级到不支持这些能力的版本。SFE 配置见 Service-Api 仓库的 `docs/SFE-DockerManager.md`。

再次运行相同部署命令并改版本号。安装器先验证完整包和 CPU 架构，再停止服务、原子切换 `/opt/dockermanager/current` 并启动；启动失败会尝试回退旧版本。已有配置与数据库原样保留，传入新的 `--public-url` 不会覆盖旧配置；需调整时由管理员编辑 0600 配置并重启服务。

主控把用户归档写入 `DM_DB` 同级的私有 `backup-data/`。运维备份时先停止服务，再将数据库、归档目录和配置作为同一批次加密保存，恢复时一起还原。不要复制正在写入的 bbolt 文件。用户归档与主控同机，仍需异机副本和独立的节点卷备份。归档与保留卷不会随实例删除自动回收，需监控空间并制定保留策略。旧版本目录保留在 `/opt/dockermanager/releases`，安装器不自动清理。二进制回退不等于数据库降级。

单活控制面禁止同时启动两个实例共享数据库或把 bbolt 放在 NFS。节点离线时保留其资源预留，不自动迁移带本地数据的服务器。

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

使用上述同机反代时，在 `/etc/dockermanager/config.env` 设置 `DM_PUBLIC_URL=https://manager.example.com` 和 `DM_TRUSTED_PROXIES=127.0.0.1/32` 后重启主控。若反代从 IPv6 回环连接，改用 `::1/128`。代理必须根据实际 TLS 连接覆盖 `X-Forwarded-Proto`，保留原始路径、查询和签名头，禁止缓存 `/api/v1/agent/*`。只信任实际使用的代理地址，该配置也影响登录限流的来源判断。

跨机器直接配置 `DM_TLS_CERT_FILE` 与 `DM_TLS_KEY_FILE`（TLS 1.2+），Agent 需要信任签发 CA 并校验证书主机名。非回环监听默认要求 TLS，`DM_ALLOW_PLAINTEXT_LISTEN=true` 也不能放行跨机明文 Agent 请求。部署后核对 `/healthz`、面板登录、静态资源和 HTTPS `/api/v1/agent/challenge` 返回的 `X-DM-Epoch`。默认数据库为 `/var/lib/dockermanager/control.db`。

在「集群」创建或编辑调度池，为每个成员设置优先级和正权重。SFE 目录使用 `clusterId` 选组。主控先排除不符合资源、能力、端口和心跳要求的节点，再从最高可用优先级内按权重随机抽取。调整成员只影响后续分配，已有实例仍在原节点。

## 升级与恢复

**节点签名协议 DM2 需要主控与 Agent 配套升级。** 旧节点 Bearer 凭证失效，已有游戏容器可继续运行，直至升级完成前无法通过主控操作。

1. 暂停新购并完成在途操作，核对备份、HTTPS 和双方时间同步（允许偏差 ±30 秒）。
2. 升级主控。在「节点」为每个旧节点换发凭证，安全保存仅展示一次的私钥。保留节点 ID、Docker Engine 和原卷。
3. 逐节点更新 Agent 配置中的 `DM_MANAGER_URL` 和 `DM_NODE_TOKEN`，升级并启动新版 Agent。确认新心跳、`ready=true` 和 `resourceReports=true`。备份套餐还要求 `backupSupported=true`，磁盘套餐要求同一节点有足够的 `diskMiB` 余量。
4. 核对 SFE API 和 SFE Web 后恢复新购。服务凭证保持不变，SFE 配置见 Service-Api 仓库的 `docs/SFE-DockerManager.md`。降级前先迁出依赖新能力的实例，核对数据与凭证兼容性，避免单端降级导致节点失联。

再次运行相同部署命令并改版本号。安装器先验证完整包和 CPU 架构，再停止服务、原子切换 `/opt/dockermanager/current` 并启动；启动失败会尝试回退旧版本。已有配置与数据库原样保留，传入新的 `--public-url` 不会覆盖旧配置；需调整时由管理员编辑 0600 配置并重启服务。

主控把用户归档写入 `DM_DB` 同级的私有 `backup-data/`。运维备份时先停止服务，再将数据库、归档目录和配置作为同一批次加密保存，恢复时一起还原。不要复制正在写入的 bbolt 文件。用户归档与主控同机，仍需异机副本和独立的节点卷备份。归档与保留卷不会随实例删除自动回收，需监控空间并制定保留策略。旧版本目录保留在 `/opt/dockermanager/releases`，安装器不自动清理。二进制回退不等于数据库降级。

单活控制面禁止同时启动两个实例共享数据库或把 bbolt 放在 NFS。节点离线时保留其资源预留，不自动迁移带本地数据的服务器。

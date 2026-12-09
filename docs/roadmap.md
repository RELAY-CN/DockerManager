# 能力差距与后续规划

本文记录 DockerManager 体系（主控、Agent、SFE API、SFE Web）相对 Pterodactyl Wings 的能力差距，以及尚未完成的安全加固。条目按优先级排列，每项写明涉及的仓库与设计约束。

## 当前能力

| 能力 | 状态 | 说明 |
|---|---|---|
| 启动 / 停止 | 已实现 | 声明式期望状态，Agent 拉取后收敛 |
| 控制台日志与 stdin | 已实现 | 轮询读取最近日志；stdin 只写入主进程，不提供 shell |
| 文件管理 | 已实现 | 列表、读写、上传、下载、建目录、重命名、删除单个文件或空目录；路径逐级 `openat` + `O_NOFOLLOW` |
| 端口分配 | 已实现 | 主控原子分配宿主端口 |
| 跨节点迁移 | 已实现 | 状态机 + 修订号；失败记录锁定实例但不占集群名额 |
| 安装脚本 / 变量 | 部分 | 仅管理员模板（固定 digest、命令、环境变量），用户不可修改 |
| 崩溃自动重启 | 部分 | Docker `unless-stopped` 与期望状态收敛，无崩溃识别、退避与通知 |
| 节点心跳 | 部分 | 心跳不含主机资源与磁盘指标 |
| Web Shell | 不做 | 产品不提供 |

## 功能规划

### P1 重启与强制停止

涉及：主控、Agent、SFE API、SFE Web。

- 主控新增重启意图：在不改变 `desiredState=running` 的前提下递增修订号并携带 `restart` 标记，Agent 收到后执行 `docker restart`，回报新修订。
- 强制停止复用 `stopped` 状态，增加 `stopTimeoutSeconds=0` 选项，由 Agent 传给 `/containers/{id}/stop?t=0`。
- SFE API 的 `/kill`、`/restart` 对 Docker provider 改走上述意图，不在 Web 线程内同步等待两次确认。

### P1 实时资源统计

涉及：Agent、主控、SFE API。

- Agent 读取 Docker `/containers/{id}/stats?stream=false`，按固定周期随心跳上报 CPU、内存、网络累计值。
- 主控只保存最近一次采样，不做时序存储；SFE `status` 接口填充 `metricsAvailable=true`。

### P2 磁盘配额

涉及：Agent、部署脚本。

- 数据卷放在 XFS（`pquota` 挂载）上，为每个卷分配 project ID 并设置硬配额；或改用 `StorageOpt.size`（需要 overlay2 + XFS 底层）。
- 主控把磁盘纳入容量计算，套餐 `disk=0` 继续表示不限。
- 迁移导入前校验目标配额不小于归档大小。

### P2 备份与恢复

涉及：Agent、主控、SFE API、SFE Web。

- 复用迁移的归档导出（仅普通文件与目录、10 GiB 上限），产物存放到对象存储，主控记录备份元数据与校验和。
- 恢复要求实例停止，导入到空卷后原子交换，失败保留原卷。

### P3 其余差距

- 文件压缩 / 解压、chmod、批量操作、远程 URL 拉取：解压必须沿用 tar 导入的条目校验，远程拉取需要 SSRF 防护（禁止内网地址与重定向）。
- SFTP：独立服务，按实例凭证限制在卷根内，同样不跟随链接。
- 计划任务：由 SFE API 调度，执行时复用电源与 stdin 命令。
- 实时推送：在 SFE API 侧以 WebSocket 包装现有轮询，主控保持纯 HTTP。
- 审计日志：主控与 SFE API 持久记录操作者、实例、动作、结果与时间。

## 安全加固规划

已完成的项见各仓库提交记录（迁移名额、可信代理限流、非 loopback 强制 TLS、镜像 digest、SFE 密钥默认值移除与启动校验、节点命令并发上限）。以下尚未完成：

| 优先级 | 问题 | 位置 | 方向 |
|---|---|---|---|
| 中 | 容器以镜像默认用户（通常 root）运行，rootfs 可写，无 userns | Agent `internal/agent/docker.go` 容器 HostConfig | 节点启用 dockerd `userns-remap`；模板声明非 root `User`；按模板评估 `ReadonlyRootfs` + tmpfs |
| 中 | 无磁盘配额，可写满宿主 | 同上 | 见「P2 磁盘配额」 |
| 中 | Agent 完全信任主控，仅 TLS + 单个节点令牌 | Agent `internal/agent/runner.go` | 主控与 Agent 之间改 mTLS，或对命令签名；令牌改为文件读取 |
| 中 | 失败迁移没有放弃 / 回滚接口，中转归档不清理 | 主控 `internal/control/migration.go` | 增加仅在未切换时可用的放弃操作：恢复源端期望状态、释放目标预留、删除归档 |
| 中 | 管理员会话退出后仍有效，最长 8 小时 | 主控 `internal/control/http.go` | 会话写入 bbolt 并在退出时作废，或缩短有效期并加入服务端吊销列表 |
| 低 | 端口绑定 `0.0.0.0`，Docker iptables 规则绕过主机防火墙 | Agent `internal/agent/docker.go` | 增加节点级绑定地址配置，文档说明 `DOCKER-USER` 链 |
| 低 | 卷内存在符号链接或特殊文件时迁移整体失败 | Agent `internal/agent/archive_linux.go` | 导出时跳过并在结果中列出，而不是中止 |
| 低 | 未设置 ulimit（如 `nofile`） | Agent 容器 HostConfig | 模板或节点配置提供默认 ulimit |
| 低 | 生产环境开启 Swagger，仅 Basic Auth 保护 | SFE API `application.yml` | 按环境关闭 `springdoc`，或限制来源地址 |

## 运维待办

- SFE API 历史版本曾在 `application.yml` 中携带面板令牌、支付签名密钥、验证码密钥、节点远程配置令牌等默认值，应全部在对应平台轮换。
- 主控公开部署时配置 `DM_TLS_CERT_FILE` / `DM_TLS_KEY_FILE`，或由可信内网反代终结 TLS 并设置 `DM_ALLOW_PLAINTEXT_LISTEN=true` 与 `DM_TRUSTED_PROXIES`。

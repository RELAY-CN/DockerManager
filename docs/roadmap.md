# 能力差距与后续规划

本文记录 DockerManager 体系（主控、Agent、SFE API、SFE Web）相对 Pterodactyl Wings 的能力差距，以及尚未完成的安全加固。条目按优先级排列，每项写明涉及的仓库与设计约束。

## 当前能力

| 能力 | 状态 | 说明 |
|---|---|---|
| 启动 / 停止 | 已实现 | 声明式期望状态，Agent 拉取后收敛 |
| 集群调度 | 已实现 | 可编辑成员、优先级和权重，同级按正权重随机分配，跨组共享节点容量 |
| 节点通信 | 已实现 | 强制 HTTPS、独立 Ed25519 请求签名、时间窗与一次性 nonce、原节点换发凭证 |
| 重启 / 强制停止 | 已实现 | 节点须上报 `powerActions=true`。SFE 提交新修订并等待节点确认，正常停止给游戏 120 秒宽限期，强制停止使用零秒宽限期 |
| 控制台日志与 stdin | 已实现 | 轮询读取最近日志；stdin 只写入主进程，不提供 shell |
| 文件管理 | 已实现 | 列表、读写、上传、下载、建目录、重命名、删除单个文件或空目录；路径逐级 `openat` + `O_NOFOLLOW` |
| 端口分配 | 已实现 | 节点网络设置、原子预留、主端口同号或固定容器端口、迁移时重新分配 |
| 跨节点迁移 | 已实现 | 状态机 + 修订号；失败记录锁定实例但不占集群名额 |
| 停机备份与恢复 | 已实现 | 主控本地归档，恢复前另存回退副本，核验后原子交换，保留原目录 |
| 数据卷硬配额 | 已实现 | 手动启用 ext4 project quota，单节点预留，迁移和恢复重新核验 |
| 安装脚本 / 变量 | 部分 | 仅管理员模板（固定 digest、命令、环境变量），用户不可修改 |
| 崩溃自动重启 | 部分 | Docker `unless-stopped` 负责重启；Agent 按 5 分钟内 5 次新增重启持久停机保护同一修订，稳定运行 10 秒清短期计数。Docker 只提供累计次数，两次观察间的增长按同一批保守计数，Agent 离线期间可能在重连后触发保护。需新修订解除；无游戏健康检查或独立通知 |
| 文件描述符与日志 | 已实现 | 新建容器的每进程 `nofile` 软硬限制均为 65536，`json-file` 非阻塞写入，缓冲 1m，轮转 10m × 3 |
| 节点心跳 | 部分 | 上报磁盘可售额度，未上报主机实际用量 |
| 实例实时统计 | 已实现 | Agent 随心跳上报 CPU、内存工作集和累计网络收发，主控只保留最新一批，SFE 概览轮询展示。超过 30 秒隐藏，无历史曲线 |
| Web Shell | 不做 | 产品不提供 |

## 与 Wings 和 Panel 的取舍

- [Wings v1.13.6 的日志设置](https://github.com/pterodactyl/wings/blob/v1.13.6/config/config_docker.go#L116-L119)默认使用非阻塞模式。Agent 采用同一模式，保留原日志驱动和轮转容量。缓冲满时 Docker 会丢弃新日志，游戏进程可以继续输出。
- [Wings 的崩溃处理](https://github.com/pterodactyl/wings/blob/v1.13.6/server/crash.go#L47-L90)会检查退出码、OOM 和上次崩溃时间，[默认间隔为 60 秒](https://github.com/pterodactyl/wings/blob/v1.13.6/config/config.go#L271-L283)。这里保留 Docker 在 Agent 离线时的自动重启能力。2 秒观察期用于减少刚启动就退出时的错误交付，无法判断游戏是否已开放连接。
- 连续崩溃保护只用于停止重启风暴，不复制 Wings 的“单次崩溃自动再启动”策略：Docker 已负责自动重启，Agent 检测 Docker `RestartCount`，5 分钟内累计 5 次后先 fsync 保护记录再正常停机。Docker 只提供累计次数，两次 Agent 观察间的增长按同一批保守计数，无法还原各次重启时间，Agent 离线期间的重启可能在重连后触发保护。同修订的保护在 Agent 重启或容器替换后仍有效；运维检查后通过新修订恢复。稳定运行满 10 秒重置短期计数。上游 [Panel #4583](https://github.com/pterodactyl/panel/issues/4583) 提出按实例控制崩溃检测，说明策略具有实例边界；本实现暂不新增面板配置或通知机制。
- 恢复与迁移的人工对账沿用持久锁和内容证据：[Panel #4505](https://github.com/pterodactyl/panel/issues/4505) 记录了失败迁移后实例进入 409 死锁的用户问题。这里不因相似症状放宽恢复状态机：必须先 fencing 节点，再核验主控归档、当前卷和保留目录的独立摘要；不能确认时保留锁与两份数据。
- 节点引导参考 [K3s secure token](https://docs.k3s.io/cli/token#secure)、[Kubernetes TLS bootstrap](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/) 和 [Node authorizer](https://kubernetes.io/docs/reference/access-authn-authz/node/)。SFE 先用 TLS 验证主控，再使用节点私钥签名；主控验签并消费带时间窗的一次性 nonce，按节点限定 workload 和命令，重启切换 epoch。TLS 终止点和主控仍是信任根，响应 nonce 校验不是独立响应签名，也不能防止已受信端点自身被攻陷。
- [Wings #3799](https://github.com/pterodactyl/panel/issues/3799) 报告过期节点证书造成面板 502；升级流程仍需测试证书期限、时钟同步和轮换，不将浏览器看到有效证书视作节点到主控链路已正确。
- [Wings 安全公告](https://github.com/pterodactyl/wings/security/advisories)包含命名管道读阻塞导致资源耗尽，以及整份配置绑定导致 root 级路径、用户和网络配置可被远程改写。对应取舍是文件层先用 `openat` 拒绝特殊文件，并且远程 API 只暴露显式 DTO/字段；升级前按公告版本范围核对上游修复。Wings 仓库的 issue 搜索结果为空，因此崩溃与恢复问题参考的是 Panel issues 和可复核的 Wings 源码/安全公告。
- [Panel v1.15.3 电源接口](https://github.com/pterodactyl/panel/blob/v1.15.3/app/Http/Controllers/Api/Client/Servers/PowerController.php#L25-L34)下发动作、记录活动后返回空响应。SFE 收到主控的 202 后继续等待同一修订的实际状态，执行失败时保留订单。
- [Wings 的容器配置](https://github.com/pterodactyl/wings/blob/v1.13.6/environment/docker/container.go#L292-L324)使用只读根文件系统和临时目录。现有模板可能向数据卷以外的路径写入文件，启用前需逐个验证启动、更新和存档恢复。

## 功能规划

### P2 存储与备份

- 增加 XFS project quota 支持，分别验证容器写入、面板上传、跨节点迁移与恢复时的硬限制。
- 监控宿主剩余空间、保留卷和临时归档占用。为保留卷、项目号及孤立归档建立可核验的回收策略。
- 为主控归档提供异机对象存储和保留策略，增加定时备份和恢复演练。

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
| 中 | 普通卷、容器可写层及归档仍可耗尽宿主容量 | Agent、主控 | 见「P2 存储与备份」 |
| 中 | Agent 仍信任主控及 TLS 终止点，私钥通过环境配置传入 | Agent `internal/agent/node_auth.go` | 评估独立的命令签名和系统凭证文件 |
| 中 | 失败迁移没有放弃 / 回滚接口，中转归档不清理 | 主控 `internal/control/migration.go` | 增加仅在未切换时可用的放弃操作：恢复源端期望状态、释放目标预留、删除归档 |
| 低 | 端口绑定 `0.0.0.0`，Docker iptables 规则绕过主机防火墙 | Agent `internal/agent/docker.go` | 增加节点级绑定地址配置，文档说明 `DOCKER-USER` 链 |
| 低 | 卷内存在符号链接或特殊文件时迁移整体失败 | Agent `internal/agent/archive_linux.go` | 导出时跳过并在结果中列出，而不是中止 |
| 低 | 生产环境开启 Swagger，仅 Basic Auth 保护 | SFE API `application.yml` | 按环境关闭 `springdoc`，或限制来源地址 |

## 运维待办

- SFE API 历史版本曾在 `application.yml` 中携带面板令牌、支付签名密钥、验证码密钥、节点远程配置令牌等默认值，应全部在对应平台轮换。
- 主控配置 `DM_TLS_CERT_FILE` / `DM_TLS_KEY_FILE`，或由同机回环反代终止 TLS 并配置 `DM_TRUSTED_PROXIES`。升级时核对时间同步，按 [升级步骤](../README.md#升级与恢复) 在原节点换发 DM2 凭证。

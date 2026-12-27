# DockerManager API

所有管理与执行接口位于主控根地址的 `/api/v1`。请求和响应使用 JSON；错误为 `{"error":"原因"}`，HTTP 状态保留实际错误。`/healthz` 公开返回 `{"status":"ok"}`，存储不可用时返回 503。

## 身份与会话

| 凭证 | 允许访问 |
| --- | --- |
| 管理员 `DM_ADMIN_TOKEN` | 节点、集群、工作负载管理 |
| 服务 `DM_SERVICE_TOKEN` | 读取节点/集群、创建/查询/操作工作负载 |
| 节点 DM2 签名 | 仅 `/agent/*`，只能领取和报告分配给该节点的工作负载 |

服务使用 `Authorization: Bearer <凭证>`。管理员浏览器通过 `POST /session` 提交 `{"token":"<管理员凭证>"}`，成功后取得最长 8 小时有效的 HttpOnly、SameSite=Strict cookie，HTTPS 时设置 Secure。浏览器登录和修改请求的 `Origin` 必须匹配 `DM_PUBLIC_URL`。`DELETE /session` 立即撤销当前会话，其他设备可继续使用。单活主控在内存中保存最多 1024 个有效会话，满额时新登录返回 429。主控重启或升级后，浏览器需重新登录。

## 节点与集群

| 方法与相对路径 | 请求/响应 |
| --- | --- |
| `GET /nodes` | 节点数组，包括容量、资源预留、剩余宿主端口数 `freePorts`、`enabled`、`ready`、`resourceReports`、`migrationSupported`、`powerActions`、`lastSeen` |
| `POST /nodes` | 管理员创建，返回 `{"node":{...},"token":"..."}`，token 仅本次可见 |
| `PATCH /nodes/{id}` | 管理员可更新 `enabled`、`publicHost`、`portStart`、`portEnd` 中的一个或多个字段 |
| `POST /nodes/{id}/rotate-credential` | 仅管理员，无请求体。返回一次性展示的 `{"token":"..."}`，旧凭证失效，节点重新就绪前暂停新调度 |
| `GET /clusters` | 返回集群数组，含 `revision`。历史集群初始为 0 |
| `POST /clusters` | 管理员提交名称与成员数组，返回集群，初始 `revision` 为 1 |
| `PUT /clusters/{id}` | 仅管理员，提交 `name`、完整 `members` 和 `expectedRevision`。成功返回修订号加一的集群，版本冲突返回 409 |

创建节点示例：

```json
{"name":"node-1","publicHost":"node.example.com","cpuMillis":4000,"memoryMiB":8192,"maxWorkloads":20,"portStart":25000,"portEnd":26000,"enabled":true}
```

`enabled` 省略时为 false。先配置扣除系统开销后的容量，再将一次性 token 安全交给对应 Agent。`publicHost` 是玩家连接的主机名或 IP，不含协议/端口。

在「节点 → 网络设置」可编辑域名和宿主端口池。例如 PATCH 提交 `{"publicHost":"play.example.com","portStart":11111,"portEnd":11200}`。范围为 1024–65535，含两个端点。域名使用 ASCII 或 Punycode，IPv6 地址不加方括号。变更域名会更新现有实例的连接地址，保留端口和容器修订。缩小范围若排除任何已预留端口（含待删除、迁移目标），整个请求返回 409。请为 Docker 预留独占范围，另行配置 DNS、NAT 和防火墙。

创建集群示例：

```json
{"name":"games-cn","members":[{"nodeId":"<节点ID>","priority":10,"weight":2},{"nodeId":"<另一节点ID>","priority":10,"weight":1}]}
```

集群包含 1–100 个不重复的节点，`priority` 范围为 -1000 到 1000，`weight` 范围为 1 到 10000。调度先选可容纳实例的最高优先级，同级按正权重随机分配。上例两个节点都可用时，第一个节点每次获选概率为 2/3。节点跨集群共享物理资源额度。节点禁用、未注册、Docker 未就绪、不支持资源回执或心跳超过 45 秒不接受新调度。

编辑时使用读取到的 `revision` 作为 `expectedRevision`。冲突后重新读取并确认成员，避免覆盖其他管理员的修改。已分配实例及原幂等键重试保留原节点。新请求以 `clusterId` 指定调度池。

列表与调度共用资源预留规则，包含未确认删除的实例和切换前的迁移目标。`freePorts` 为 0 表示端口已用尽，旧主控省略该字段时余量未知。节点 `diskMiB` 是可售总额度，`usedDiskMiB` 是已预留额度，实际字节用量需在主机监测。单台节点须同时满足 CPU、内存、实例槽位、端口、磁盘和备份能力要求，最终以创建事务为准。

## 工作负载与幂等

`POST /workloads` 和 `POST /workloads/{id}/state` 必须携带 `Idempotency-Key`。创建示例：

```json
{"name":"survival","clusterId":"<集群ID>","image":"registry.example.com/game@sha256:<digest>","cpuMillis":1000,"memoryMiB":2048,"dataPath":"/data","ports":[{"containerPort":25565,"protocol":"tcp"}],"command":["./server"],"env":{"MODE":"survival"}}
```

创建时可另传 `"diskMiB":512,"backupLimit":3`。磁盘范围为 0–16777216 MiB，仅限制受管数据卷。手动备份数范围为 0–20。省略或为 0 表示不限制卷大小或不提供备份。新购与迁移目标须有足够的磁盘余量，正备份数还要求 `backupSupported=true`。两个字段均不能通过升配修改。

`image` 必须是固定的 OCI digest（`name@sha256:<64 位十六进制>`），只带 tag 的引用返回 400，防止 tag 被重新指向后运行未审核镜像。

`nodeId` 与 `clusterId` 二选一。主机端口由主控分配，不得指定非零 `hostPort`。仅允许受支持的资源、命令数组和环境变量，不接受特权模式、宿主挂载或自定义 Docker 参数。

模板方向为容器 → 宿主。假定节点对外地址为 `play.example.com`，主控分配了 11111。

| 模板 | 请求中的 ports | Docker 发布 | 玩家连接 |
| --- | --- | --- | --- |
| 同端口 | `[{"samePort":true,"protocol":"tcp"}]` | `0.0.0.0:11111 → 11111/tcp` | `play.example.com:11111` |
| 固定容器端口 | `[{"containerPort":5123,"protocol":"tcp"}]` | `0.0.0.0:11111 → 5123/tcp` | `play.example.com:11111` |

仅首项可用 `samePort`，要求节点列表返回 `samePortSupported=true`。此时省略 `containerPort` 或传 0，预留一个环境变量名额给主控注入的 `SERVER_PORT`。镜像须按该值监听端口。迁移到不同端口池时会重新解析并注入新值。固定模式不修改镜像环境。协议默认 TCP，也可传 `udp`。同节点每项占用一个独立宿主端口，其他节点可以复用同一数字。接口响应的 `containerPort` 和 `hostPort` 均为实际分配值。

同身份范围、同接口、同幂等键和相同请求返回原结果；复用键改变内容返回 409。响应丢失后必须保留原键和原请求，不能换键重复创建。

| 方法与相对路径 | 语义 |
| --- | --- |
| `POST /workloads` | 202 返回工作负载，表示持久化受理 |
| `GET /workloads` | 返回全部工作负载 |
| `GET /workloads/{id}` | 查询指定工作负载，有有效采样时附带 `metrics` |
| `POST /workloads/{id}/state` | 提交 `{"state":"running"}`、`stopped`、`deleted`、`restart` 或 `kill`，202 返回当前记录。`restart` 要求已确认运行，修订号递增且 `restartRevision` 等于新修订，期望状态保持 running；`kill` 将期望状态改为 stopped 并以零等待停止，已确认停止时不产生新修订。两者都要求节点 `powerActions=true`，否则返回 409 |
| `POST /workloads/{id}/resources` | 幂等提交 `{"cpuMillis":2000,"memoryMiB":2048}`，仅允许增加；202 表示预留成功 |
| `POST /workloads/cancel-creation` | 使用原创建幂等键和 `{}`，返回 `{"workloadId":"...","deleted":false}`；未发行时写取消 tombstone |

上述写接口均要求 `Idempotency-Key`。响应包含 `id`、原始 `spec`、可选升级 `resources`、`nodeId`、`publicHost`、`desiredState`、`observedState`、`revision`、`observedRevision` 和执行错误。观察状态与期望状态相符、修订号相等才表示节点已执行。未确认删除前继续占用容量，删除保留数据卷。停止和删除可抢占旧意图，启动等待上一修订确认。取消返回 `deleted=true` 后业务端才可退款，原创建键永久不可再次发行。

资源接口的 HTTP 422 是已持久化的明确拒绝（节点不可升级或容量不足）；相同键和目标永远重放该拒绝，可据此退款。409、连接中断或 5xx 没有这种保证，必须重试原请求。已经受理的资源操作即使后来容量不足，也只返回原工作负载。

## 文件、游戏控制台与迁移

以下业务接口仅接受服务凭证，SFE 负责验证客户对实例的所有权。`POST /workloads/{id}/commands` 提交 `kind`（`file`、`console`、`logs`）、完整 `nodeId`、`revision`、`requestId`、一分钟内的 `expiresAt` 和 Base64 `payload`，返回 202 收据；用 `GET /workloads/{id}/commands/{commandId}` 查询。状态为 queued/claimed/completed/failed/expired，结果是 Base64 `result`。领取按 FIFO，过期且已领取的命令不会重放，以免游戏操作重复执行。队列、输入、结果和保留时间均有上限，满载返回 429。

file 的 payload 是 JSON：`operation` 为 list/read/write/mkdir/rename/delete，`path` 为卷内相对路径。读写块为 192 KiB；write 另传 offset/total/sha256/data，read 另传 offset/version。上传最多 100 MiB，最后完整摘要一致才替换正式文件。rename 使用 target，delete 只删除文件或空目录。console 的 payload 是单行、1–8191 字节的 UTF-8 游戏命令；logs 为可选 RFC3339 起始时间，返回有时间戳的最近 200 行，最多 512 KiB，超限返回错误。不会启动容器 Shell。

| 方法与相对路径 | 语义 |
| --- | --- |
| `POST /workloads/{id}/migrations` | 提交 sourceNodeId/targetNodeId/revision/requestId，202 返回迁移记录 |
| `GET /workloads/{id}/migrations` | 该实例迁移历史 |
| `GET /migrations/{id}` | 单项迁移状态 |
| `POST /migrations/{id}/retry` | 仅恢复失败迁移，保留原目标与源卷 |

发起新迁移时，历史实例的镜像也必须带固定的 SHA-256 摘要。仅有 tag 时，主控在预留目标资源和停止源实例前返回 409，不创建迁移记录。已受理请求按原 `requestId` 重放。两端 Agent 在导出或导入前核对源、目标使用完全相同的固定镜像引用。

两端必须启用、就绪、心跳新鲜且 `migrationSupported=true`。迁移状态为 SOURCE_STOPPING → EXPORTING → IMPORTING → CUTOVER → COMPLETED；执行失败为 FAILED_REQUIRES_RECONCILIATION。未完成时锁定实例控制，预留目标 CPU/内存/端口；升配竞态持久拒绝为 422。源停止并移除容器后归档经主控中转，目标校验恢复后事务切换，最终等待目标状态确认。归档限 10 GiB、10 万项；仅普通文件与目录，源卷保留。修复失败原因后重试，不允许手动推进阶段。

## 停机备份与恢复

仅服务凭证可访问。创建和恢复前，实例的期望与观察状态均须为 `stopped`，两者修订相同，节点可用且具备备份能力。进行中的备份或恢复会阻止切换电源、提交命令、迁移、升配、取消和删除。每节点最多 1 项，全局最多 8 项，满时返回 429。

| 方法与相对路径 | 语义 |
| --- | --- |
| `GET /workloads/{id}/backups` | 该实例记录，按创建时间倒序 |
| `POST /workloads/{id}/backups` | 提交 `{"action":"create","requestId":"<唯一请求号>","revision":2}`。恢复用 `"action":"restore"` 并增加 `"backupId":"<同实例的32位小写十六进制ID>"`。202 返回任务 |
| `DELETE /workloads/{id}/backups/{backupId}` | 删除记录和主控归档。删除成功或记录已不存在时返回 `{"ok":true}`。记录属于其他实例时返回 404。创建和恢复的幂等键仍会保留。 |

同一实例重试时保留原 `requestId` 和请求内容。创建从 `SAVING` 到 `COMPLETED`，恢复在两者之间进入 `RESTORING`。通过列表按任务 `id` 跟踪，失败读 `FAILED` 和 `error`。恢复任务的 `size` 与 `sha256` 描述切换前保存的回退副本，`targetSize` 和 `targetSha256` 描述恢复目标。恢复失败后，已封存的回退副本（`size > 0`）仍可选作恢复源。恢复后仍停机，核对存档再启动。

手动副本受 `backupLimit` 限制，回退副本独立保留 2 个名额，含失败项在内总记录数上限为 `backupLimit + 10`。名额满时返回 409，确认不再需要后再删除旧记录。单个 tar 上限含头和填充为 10 GiB、10 万项，仅支持普通文件和目录。

## Agent 协议

Agent 主动连接 `https://<主控>/api/v1/agent/*`，校验主控证书并拒绝重定向。仅支持直接 TLS，或在 HTTPS 公共地址下由显式受信的同机回环代理终止 TLS 并覆盖唯一的 `X-Forwarded-Proto: https`。代理必须保留签名字段和原始 URI，禁用缓存。旧节点在列表中显示 `credentialRequired=true`，需在原节点换发凭证并升级 Agent。

`DM_NODE_TOKEN` 格式为 `dm2_<32位节点ID>_<64位十六进制私钥种子>`。主控保存 Ed25519 公钥。Agent 在本地使用私钥签名，请求中不传私钥。首次通过 HTTPS `GET /agent/challenge` 读取公开响应头 `X-DM-Epoch`，每次主控启动随机生成 128 位新值。

其他 Agent 请求使用 `Authorization: DM2 <nodeId>:<epoch>:<unixSeconds>:<nonce>:<signature>`。nonce 每次请求独立随机生成 128 位。epoch、nonce、签名和摘要均用小写十六进制。用 Ed25519 签署以下七行，按 LF 连接，末尾无 LF，缺失的头保留空行，空请求体使用空字节序列的摘要。

```text
DM2 <nodeId>:<epoch>:<unixSeconds>:<nonce>
<HTTP 方法>
<原始路径及查询串>
<Content-Type>
<X-DM-Backups>
<X-DM-Disk-MiB>
<SHA-256(实际请求体)>
```

双方保持时间同步，允许偏差 ±30 秒。主控验签后按节点原子登记 nonce，在接收后 60 秒内含边界只接受一次。每节点最多保留 32768 条有效记录，满时返回 429。签名不合法、过期或重复返回 401，未加密返回 403，请求体超过 1 MiB 返回 413。仅当 401 指明新的 `X-DM-Epoch` 时，Agent 才以新 nonce 重新签名并补发一次。成功响应必须回显唯一的 `X-DM-Nonce`，Agent 核对后才采用结果。跨请求的业务重试仍沿用实例修订和任务幂等规则。

注册和每次心跳使用可选请求头 `X-DM-Backups: 1` 和 `X-DM-Disk-MiB: <可售MiB>` 宣告能力，缺失时重置相应能力。代理转发须保留这两个头。带配额实例的 `running` 回执还须在顶层返回经节点核实的 `diskMiB`，缺失或与规格不符返回 409。

| 方法与相对路径 | 请求/响应 |
| --- | --- |
| `POST /agent/register` | `{"engineId":"<Docker Engine ID>","ready":true,"resourceReports":true,"migrationSupported":true,"powerActions":true}`，返回节点 |
| `POST /agent/heartbeat` | `{"ready":true,"resourceReports":true,"migrationSupported":true,"powerActions":true}`，返回节点 |
| `GET /agent/workloads?after=<游标>` | 返回 `{"items":[...],"next":"..."}`；next 为空时结束 |
| `GET /agent/workloads/{id}` | 读取本节点单个实例的最新意图，用于执行前复核 |
| `POST /agent/workloads/{id}/report` | `{"revision":1,"state":"running","resources":{"cpuMillis":1000,"memoryMiB":128},"error":""}` |
| `GET /agent/commands/next` | 领取本节点最早有效命令，无命令时为 null |
| `POST /agent/commands/{id}/complete` | 提交 `{"success":true,"result":"<Base64>","error":""}`，绑定领取节点及工作负载修订 |
| `GET /agent/migrations` | 当前节点可执行的导出或导入任务 |
| `GET /agent/migrations/{id}` | 仅源或目标节点可读，用于恢复后清理归档 |
| `POST /agent/migrations/{id}/archive` | 源上传 offset 和 Base64 data，单块最多 256 KiB |
| `GET /agent/migrations/{id}/archive?offset=0` | 目标下载分块，返回 offset/data/size |
| `POST /agent/migrations/{id}/complete` | 提交 size/sha256，按节点身份和阶段核验后推进 |
| `POST /agent/migrations/{id}/fail` | 暂停本节点执行阶段并记录 error |
| `GET /agent/backups` | 本节点正在保存或恢复的任务 |
| `POST /agent/backups/{id}/archive` | 在 SAVING 上传 offset 和 Base64 data，每块至多 256 KiB |
| `GET /agent/backups/{id}/archive?offset=0` | 在 RESTORING 用任务 ID 下载目标副本，返回 offset/data/size |
| `POST /agent/backups/{id}/complete` | 提交当前 state、size、sha256，或 state 和错误码 error。主控核对节点和阶段，封存归档时重新校验摘要 |

分页最多 100 项或约 8 MiB 已编码数据，单个较大规格仍单独返回；Agent 响应解码上限 16 MiB。升级后的非错误、非删除回报必须携带与目标一致的实际 resources，不能仅回传期望值。

Engine 与节点身份绑定；换 Engine 不得复用节点身份重建本地数据。回报状态为 `running`、`stopped`、`deleted` 或 `error`，过期修订或不符合期望的回报被拒绝。不能报告其他节点的工作负载。网络故障、500 或身份错误不能等同于容器已删除。

新版 Agent 以 Docker 的 `StartedAt` 判断运行时长。进程启动未满 2 秒时，补足剩余时间后再次核对容器 ID、启动时间、运行状态、资源和端口。启动时间无效、进程变化、暂停或自动重启均不能确认 `running`。运行确认只反映容器进程状态，游戏可能仍在加载。

### 可选实例统计

注册及心跳响应的 `metricsSupported=true` 表示主控支持统计。Agent 收到该标记后可在后续心跳提交最多 1000 个样本。注册请求不带样本。心跳可以省略统计，仍须使用 DM2 签名。

```json
{"ready":true,"resourceReports":true,"migrationSupported":true,"powerActions":true,"metrics":[{"workloadId":"0123456789abcdef0123456789abcdef","revision":3,"cpuPercent":125.5,"memoryBytes":67108864,"networkRxBytes":0,"networkTxBytes":4096}]}
```

每项六个字段均必填。重复实例、缺失计数、负数或超限返回 400。主控仅采纳属于该节点、修订一致且已确认运行的样本。每次成功心跳替换节点整份内存快照，省略或空数组会清空。单实例详情中的统计示例如下。

```json
{"metrics":{"cpuPercent":125.5,"memoryBytes":67108864,"networkRxBytes":0,"networkTxBytes":4096,"sampledAt":"2026-12-13T12:00:00Z"}}
```

CPU 单核为 100%，内存为工作集字节数，网络为容器各接口累计收发字节，重建后可归零。`sampledAt` 为主控收到心跳的 UTC 时间。超过 30 秒、节点未就绪、修订变化、运行未确认或主控重启后省略 `metrics`。采样不落库，不参与调度或升配确认。工作负载列表和 Agent 拉取接口不返回采样。

## 错误处理

- 400：参数、JSON 或幂等键不合法；415：不是 `application/json`。
- 401/403：凭证、会话或浏览器来源不合法。
- 404 表示资源不存在或不可见。备份删除对不存在的记录返回成功。409 表示容量不足或身份、状态、幂等冲突。
- 422：资源升级已持久拒绝，同键迟到请求不会执行。
- 429：登录频率过高；500/503：控制面或存储错误。

根 `/` 提供构建后的管理员面板。控制面为单活，部署与数据备份约束见 [架构](architecture.md) 和 [README](../README.md)。

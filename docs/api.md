# DockerManager API

所有管理与执行接口位于主控根地址的 `/api/v1`。请求和响应使用 JSON；错误为 `{"error":"原因"}`，HTTP 状态保留实际错误。`/healthz` 公开返回 `{"status":"ok"}`，存储不可用时返回 503。

## 身份与会话

| 凭证 | 允许访问 |
| --- | --- |
| 管理员 `DM_ADMIN_TOKEN` | 节点、集群、工作负载管理 |
| 服务 `DM_SERVICE_TOKEN` | 读取节点/集群、创建/查询/操作工作负载 |
| 节点 token | 仅 `/agent/*`，且只能领取和报告分配给该节点的工作负载 |

服务和 Agent 使用 `Authorization: Bearer <凭证>`。管理员浏览器通过 `POST /session` 提交 `{"token":"<管理员凭证>"}`，成功后取得 8 小时有效的 HttpOnly、SameSite=Strict cookie；HTTPS 时设置 Secure。浏览器登录和修改请求的 `Origin` 必须匹配 `DM_PUBLIC_URL`。`DELETE /session` 退出。不要把管理员或服务凭证写入前端配置。

## 节点与集群

| 方法与相对路径 | 请求/响应 |
| --- | --- |
| `GET /nodes` | 节点数组，包括容量、资源预留、`enabled`、`ready`、`lastSeen` |
| `POST /nodes` | 管理员创建，返回 `{"node":{...},"token":"..."}`，token 仅本次可见 |
| `PATCH /nodes/{id}` | 管理员提交 `{"enabled":true}` 或 `false` |
| `GET /clusters` | 集群数组 |
| `POST /clusters` | 管理员提交名称与成员数组，返回集群 |

创建节点示例：

```json
{"name":"node-1","publicHost":"node.example.com","cpuMillis":4000,"memoryMiB":8192,"maxWorkloads":20,"portStart":25000,"portEnd":26000,"enabled":true}
```

`enabled` 省略时为 false。先配置扣除系统开销后的容量，再将一次性 token 安全交给对应 Agent。`publicHost` 是玩家连接的主机名或 IP，不含协议/端口。

创建集群示例：

```json
{"name":"games-cn","members":[{"nodeId":"<节点ID>","priority":10,"weight":2},{"nodeId":"<另一节点ID>","priority":10,"weight":1}]}
```

调度先选有容量的最高优先级，同级按正权重随机分配；节点跨集群共享物理资源额度。节点禁用、未注册、Docker 未就绪或心跳超过 45 秒不接受新调度。

## 工作负载与幂等

`POST /workloads` 和 `POST /workloads/{id}/state` 必须携带 `Idempotency-Key`。创建示例：

```json
{"name":"survival","clusterId":"<集群ID>","image":"registry.example.com/game@sha256:<digest>","cpuMillis":1000,"memoryMiB":2048,"dataPath":"/data","ports":[{"containerPort":25565,"protocol":"tcp"}],"command":["./server"],"env":{"MODE":"survival"}}
```

`nodeId` 与 `clusterId` 二选一。主机端口由主控分配，不得指定非零 `hostPort`。仅允许受支持的资源、命令数组和环境变量，不接受特权模式、宿主挂载或自定义 Docker 参数。

同身份范围、同接口、同幂等键和相同请求返回原结果；复用键改变内容返回 409。响应丢失后必须保留原键和原请求，不能换键重复创建。

| 方法与相对路径 | 语义 |
| --- | --- |
| `POST /workloads` | 202 返回工作负载，表示持久化受理 |
| `GET /workloads` | 返回全部工作负载 |
| `GET /workloads/{id}` | 查询指定工作负载 |
| `POST /workloads/{id}/state` | 提交 `{"state":"running"}`、`stopped` 或 `deleted`，202 返回当前记录 |

响应包含 `id`、`spec`、`nodeId`、`publicHost`、`desiredState`、`observedState`、`revision`、`observedRevision` 和执行错误。只有观察状态与期望状态相符、修订号相等才表示节点已执行。未确认删除前继续占用容量，删除保留数据卷。执行未结束时不同启停请求返回 409，删除可抢占旧意图。

## Agent 协议

Agent 主动连接主控，使用节点 token。路径固定为 `/api/v1/agent/*`，下载包地址前缀与此路径无关。

| 方法与相对路径 | 请求/响应 |
| --- | --- |
| `POST /agent/register` | `{"engineId":"<Docker Engine ID>","ready":true}`，返回节点 |
| `POST /agent/heartbeat` | `{"ready":true}`，返回节点 |
| `GET /agent/workloads?after=<游标>` | 返回 `{"items":[...],"next":"..."}`；next 为空时结束 |
| `POST /agent/workloads/{id}/report` | `{"revision":1,"state":"running","error":""}`，返回更新后的工作负载 |

Engine 与节点身份绑定；换 Engine 不得复用节点身份重建本地数据。回报状态为 `running`、`stopped`、`deleted` 或 `error`，过期修订或不符合期望的回报被拒绝。不能报告其他节点的工作负载。网络故障、500 或身份错误不能等同于容器已删除。

## 错误处理

- 400：参数、JSON 或幂等键不合法；415：不是 `application/json`。
- 401/403：凭证、会话或浏览器来源不合法。
- 404：资源不存在；409：容量不足、身份/状态/幂等冲突。
- 429：登录频率过高；500/503：控制面或存储错误。

根 `/` 提供构建后的管理员面板。控制面为单活，部署与数据备份约束见 [架构](architecture.md) 和 [README](../README.md)。

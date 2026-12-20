# AI Gateway Kubernetes Deployment Guide

> 适用版本：当前 `main` 分支  
> 运行模式：`master`（控制平面）+ 可选外置 `agent`（数据平面）

## 1. 架构与部署策略

AI Gateway 支持两种部署形态：

1. **单实例 master（推荐起步）**
   - `master` 进程会自动拉起 embedded agent
   - 优点：部署简单、组件少、排障成本低
   - 缺点：控制面与数据面资源共享，扩展性有限

2. **master + 外置 agent**
   - 额外部署一个或多个 `agent` 副本
   - 优点：数据面可独立扩容、故障域隔离
   - 缺点：运维复杂度更高，需要管理 enrollment token 与 agent 凭据

---

## 2. 前置条件

- Kubernetes >= 1.24
- 可用镜像：`your-registry/ai-gateway:<tag>`
- 已安装 `kubectl`
- 建议配套 Ingress Controller（如 NGINX Ingress）

---

## 3. Namespace 与基础配置

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: ai-gateway
```

---

## 4. 部署 master（含 embedded agent）

### 4.1 ConfigMap（master 配置）

> SQLite WAL 已支持，推荐 `db_path` 带 `_pragma=journal_mode(WAL)`。

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: ai-gateway-master-config
  namespace: ai-gateway
data:
  config.yaml: |
    role: master
    listen: ":8140"
    log_level: info

    master:
      core_db_path: "/data/core.db?_pragma=journal_mode(WAL)"
      log_db_path: "/data/log.db?_pragma=journal_mode(WAL)"
      legacy_db_path: "/data/master.db?_pragma=journal_mode(WAL)"
      jwt_secret: "replace-with-strong-secret"
      enrollment_token_ttl: 3600
      admin_user: "admin"
      admin_password: "change-this-password"

    agent:
      listen: ":8139"
      master_url: "http://127.0.0.1:8140"
      enrollment_token: ""
      credentials_file: "/data/agent_credentials.json"
      full_sync_interval: 300
      report_buffer_size: 1000
      report_flush_interval: 5
      heartbeat_interval: 30

    relay:
      timeout: 300
      max_idle_conns: 100
      max_idle_conns_per_host: 10

    eventbus:
      type: memory
```

### 4.2 PVC（SQLite 持久化）

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ai-gateway-master-pvc
  namespace: ai-gateway
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 10Gi
```

### 4.3 Deployment

**外置 agent 和 master 内嵌的 agent 都可以在 Deployment 滚动升级时接管旧 Pod 的用量。** 新旧 Pod 需要同时挂载同一个持久化凭据目录；下例只运行一个长期副本，升级时短暂并存。用量接管不代表 master 已支持多副本高可用。

- `agent.instance_name` 默认使用主机名（Kubernetes 中通常为 Pod 名）。并存进程必须各用不同的名字，只能是单层目录名，不能以 `.copy` 结尾。同一 Pod 重启后继续使用自己的目录。
- 凭据目录下的 `usage/<实例名>/` 分别存放 `jetstream/` 和 `request-bodies/`。新实例只复制旧队列，PVC 要在正常用量之外再预留一份队列的空间（每份最多 1 GiB）。旧布局的两个目录不会自动迁移或清理。
- 共用 `ReadWriteOnce` 卷时，用节点亲和性让新旧 Pod 落在同一节点，否则新 Pod 可能一直 Pending。外置 agent 跨节点共享数据可使用 `ReadWriteMany` 卷；不要把 SQLite WAL 放到跨节点网络文件系统上。
- master 的 LLM 用量账本保留期不得短于队列的 72 小时。重复上报靠账本中的 `request_id` 去重；通用 API 用量只有内存去重，master 重启或记录被挤出后可能重复扣费。

`agent.takeover_wait_seconds` 默认 300 秒。启动时扫描一次，之后每隔这段时间扫描一次。旧目录空闲超过这段时间才会被复制并补传，正常情况下最长接近两轮。master 不可用时继续退避重试，多个旧目录依次处理。复制或补传中断后，过期的 `.copy` 会被删除并从原目录重做。

**限制：**

- 修改时间不是存活信号。长时间没写入的活实例也可能被接管并删除目录，之后写入会失败，需重启。不要让多个长期副本共用同一用量目录树。
- 复制期间仍在写入的少量用量可能丢失；若副本恢复成空流，整份积压都可能丢失。独立 agent 收到 SIGTERM 时不会主动排空，未确认的用量靠重投补传。
- 外置 agent 共用同一份凭据时，master 只保留同一个 AgentID 最新的控制连接，新旧 Pod 会互相挤掉连接并重连。

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ai-gateway-master
  namespace: ai-gateway
spec:
  replicas: 1
  strategy:
    type: RollingUpdate
  selector:
    matchLabels:
      app: ai-gateway-master
  template:
    metadata:
      labels:
        app: ai-gateway-master
    spec:
      containers:
        - name: ai-gateway
          image: your-registry/ai-gateway:latest
          imagePullPolicy: IfNotPresent
          args: ["master", "--config", "/app/config.yaml"]
          ports:
            - containerPort: 8140
          volumeMounts:
            - name: config
              mountPath: /app/config.yaml
              subPath: config.yaml
              readOnly: true
            - name: data
              mountPath: /data
          readinessProbe:
            httpGet:
              path: /ping
              port: 8140
            initialDelaySeconds: 5
            periodSeconds: 10
          livenessProbe:
            httpGet:
              path: /ping
              port: 8140
            initialDelaySeconds: 15
            periodSeconds: 20
      volumes:
        - name: config
          configMap:
            name: ai-gateway-master-config
        - name: data
          persistentVolumeClaim:
            claimName: ai-gateway-master-pvc
```

### 4.4 Service

```yaml
apiVersion: v1
kind: Service
metadata:
  name: ai-gateway-master
  namespace: ai-gateway
spec:
  selector:
    app: ai-gateway-master
  ports:
    - name: http
      port: 8140
      targetPort: 8140
```

### 4.5 Ingress（可选）

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: ai-gateway
  namespace: ai-gateway
spec:
  rules:
    - host: ai-gateway.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: ai-gateway-master
                port:
                  number: 8140
```

---

## 5. 部署外置 agent（可选）

## 5.1 先生成 enrollment token

先登录 master 并创建 enrollment token（TTL 例子为 1 小时）：

```bash
ADMIN_TOKEN=$(curl -s http://ai-gateway.example.com/api/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"change-this-password"}' | jq -r '.token')

ENROLLMENT_TOKEN=$(curl -s http://ai-gateway.example.com/api/agents/enrollment-token \
  -X POST \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"ttl":3600}' | jq -r '.enrollment_token')

echo "${ENROLLMENT_TOKEN}"
```

### 5.2 ConfigMap（agent 配置）

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: ai-gateway-agent-config
  namespace: ai-gateway
data:
  agent.yaml: |
    role: agent
    listen: ":8139"
    log_level: info

    master:
      core_db_path: "/tmp/unused.db"
      jwt_secret: "unused"
      enrollment_token_ttl: 3600
      admin_user: "unused"
      admin_password: "unused"

    agent:
      listen: ":8139"
      master_url: "http://ai-gateway-master.ai-gateway.svc.cluster.local:8140"
      enrollment_token: "REPLACE_WITH_GENERATED_TOKEN"
      credentials_file: "/data/agent_credentials.json"
      full_sync_interval: 300
      report_buffer_size: 1000
      report_flush_interval: 5
      heartbeat_interval: 30

    relay:
      timeout: 300
      max_idle_conns: 100
      max_idle_conns_per_host: 10

    eventbus:
      type: memory
```

### 5.3 Deployment（外置 agent）

下例的两个长期副本各用自己的 `emptyDir`，Pod 删除后无法接管积压。需要滚动升级补传时，按 4.3 节为每个长期副本单独部署一个 `replicas: 1` 的 Deployment，并把 `/data` 改为该 Deployment 新旧 Pod 共用的 PVC。

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ai-gateway-agent
  namespace: ai-gateway
spec:
  replicas: 2
  selector:
    matchLabels:
      app: ai-gateway-agent
  template:
    metadata:
      labels:
        app: ai-gateway-agent
    spec:
      containers:
        - name: ai-gateway-agent
          image: your-registry/ai-gateway:latest
          imagePullPolicy: IfNotPresent
          args: ["agent", "--config", "/app/agent.yaml"]
          ports:
            - containerPort: 8139
          volumeMounts:
            - name: config
              mountPath: /app/agent.yaml
              subPath: agent.yaml
              readOnly: true
            - name: data
              mountPath: /data
          readinessProbe:
            httpGet:
              path: /ping
              port: 8139
            initialDelaySeconds: 5
            periodSeconds: 10
      volumes:
        - name: config
          configMap:
            name: ai-gateway-agent-config
        - name: data
          emptyDir: {}
```

> 生产建议：首次注册成功后，去掉 `enrollment_token`，并改为持久卷保存 agent 凭据，避免 Pod 重建后重复注册。

---

## 6. Prometheus metrics（可选）

metrics 默认完全关闭。配置 `metrics.token` 后，`/metrics` 才会启用，并要求 `Authorization: Bearer <token>`：

- 只配置 `token`：共享业务监听端口，master 抓取 `8140`，agent 抓取 `8139`。
- 同时配置 `listen: ":9091"`：使用独立监听端口；业务端口不再注册 `/metrics`。

独立模式可在 Pod 中增加端口，但不要把它加入上面的公网 Ingress：

```yaml
metrics:
  token: "replace-with-at-least-32-random-bytes"
  listen: ":9091"

# Deployment container ports
ports:
  - name: http
    containerPort: 8140
  - name: metrics
    containerPort: 9091
```

为独立端口创建仅供集群内部使用的 Service：

```yaml
apiVersion: v1
kind: Service
metadata:
  name: ai-gateway-master-metrics
  namespace: ai-gateway
spec:
  type: ClusterIP
  selector:
    app: ai-gateway-master
  ports:
    - name: metrics
      port: 9091
      targetPort: metrics
```

把同一个 token 存入 Kubernetes Secret，并在 Prometheus Pod 中以文件方式挂载。Prometheus 抓取配置使用 `credentials_file`，避免把 token 直接写进抓取配置：

```yaml
scrape_configs:
  - job_name: ai-gateway-master
    scheme: http
    metrics_path: /metrics
    static_configs:
      - targets:
          - ai-gateway-master-metrics.ai-gateway.svc.cluster.local:9091
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/secrets/ai-gateway-metrics/token
```

共享模式将 target 改为 `ai-gateway-master.ai-gateway.svc.cluster.local:8140`。Gateway 自身的 `metrics.token` 也应由同一个 Secret 渲染进配置文件，不要提交真实 token。

---

## 7. 升级与回滚

### 升级镜像

```bash
kubectl -n ai-gateway set image deploy/ai-gateway-master ai-gateway=your-registry/ai-gateway:<new-tag>
kubectl -n ai-gateway rollout status deploy/ai-gateway-master
```

### 回滚

```bash
kubectl -n ai-gateway rollout undo deploy/ai-gateway-master
```

---

## 8. 常见问题与排查

### 8.1 Agent 未注册

- 检查 master 是否可达：`kubectl -n ai-gateway logs deploy/ai-gateway-agent`
- 检查 token 是否过期
- 检查 `agent.master_url` 是否为集群内可访问地址

### 8.2 SQLite 文件权限问题

- 确认 `/data` 挂载正常
- 确认容器运行用户对挂载目录有写权限

### 8.3 WebSocket 连接不稳定

- 检查集群网络策略
- 检查 Ingress/网关超时配置（如果通过网关转发 WS）

---

## 9. 生产建议

- 将 `master.jwt_secret` 与管理员密码改为 Secret 注入
- 给 API 配置 TLS（Ingress + cert-manager）
- 使用 NetworkPolicy 限制访问范围
- 为 master 配置资源请求/限制与监控告警

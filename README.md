# K8s-Inspection-Operator

Kubernetes 集群巡检与连通性拨测 Operator | Go + Kubebuilder + controller-runtime + CRD | 声明式巡检策略 + ConfigMap 规则热更新 + 飞书告警 + Prometheus 自监控 + Readiness Gate 摘流候选

---

## 项目简介

K8s-Inspection-Operator 是一个基于 Kubernetes Operator 机制的集群巡检组件，定位是 **Prometheus 时序指标与 kubelet readinessProbe 之间的补充**：

1. **指标盲区**：Pod 频繁重启、镜像拉取失败、节点未就绪等 `Spec/Status` 层的隐性异常，无法直接由 Prometheus 指标捕获；
2. **就绪指针盲区**：`readinessProbe` 只检查 Pod 自身（进程 / 端口 / HTTP），当 Pod `Ready=True` 但 Service → EndpointSlice → kube-proxy 链路不通时，传统探针完全看不见。

针对第二类问题，项目引入**内置 Service 连通性拨测 → EndpointSlice 就绪后端核算 → Readiness Gate 摘流/恢复**的闭环：Operator 不直接修改 Service、iptables 或 EndpointSlice，只拨动 Pod 上一条自定义 `PodCondition`，由 K8s 原生控制器完成摘流与回切。

项目通过自定义资源 `InspectionPolicy` 实现声明式策略管理，支持 ConfigMap 规则热更新、TTL 告警降噪、飞书通知与 Prometheus 自监控。

---

## 运行效果

### 规则巡检告警链路验证

当 Pod 发生 **CrashLoopBackOff** 时，Operator 检测异常，经冷却降噪后推送至飞书：

![飞书告警](docs/alert.png)

**链路验证**：`故障注入 (CrashLoopBackOff)` → `Operator 检测日志` → `飞书实时告警`

![故障注入](docs/event.png)
![验证效果](docs/drain-restore.jpg)

---

## 项目架构

![系统架构图](docs/architestrue.jpg)

### 核心模块

| 模块 | 职责 |
|---|---|
| **CRD（InspectionPolicy）** | 声明式配置巡检范围、规则来源、周期、冷却、拨测目标与摘流开关；Status 记录巡检统计、影响面与拨测诊断结论 |
| **Controller** | `Reconcile` 驱动周期巡检 + 事件触发；`GenerationChangedPredicate` 过滤 Status 回写，避免自循环 |
| **RuleEngine**（`pkg/rules`） | 从 ConfigMap 加载 YAML 规则，`ParseRules` 解析、`MatchPod` 匹配；规则外置支持热更新 |
| **Notifier**（`pkg/notifier`） | 飞书 Webhook 通知；发送成功才写冷却，失败留待下轮重试 |
| **CooldownCache**（`pkg/cooldown`） | 基于内存 TTL 的冷却降噪，`sync.Mutex` 保证并发安全；规则告警与拨测告警使用不同 key 前缀 |
| **Metrics**（`pkg/metrics`） | 暴露 `inspection_total`、`anomaly_detected_total`、`list_error_total`、`notify_error_total` 等 Prometheus 指标 |
| **连通性拨测**（Controller 内置） | 解析 `namespace/service:path`，在集群内通过 ClusterIP DNS 拨测 Service HTTP 端点，仅 2xx 判定健康 |
| **摘流安全边界 + Readiness Gate** | 以 EndpointSlice `ready` 后端数核算摘流风险；通过 `pods/status` 子资源写 `PodCondition`，交给 K8s 原生摘流 |

### 巡检闭环流程

```text
        ┌─ 检查线 A：规则巡检 ────────────────────────────────────┐
        │ List Pod → MatchPod(ConfigMap 规则) → 影响面评估        │
        │ → 冷却判断 → 飞书告警 → 指标/Status 回写                 │
        └────────────────────────────────────────────────────────┘
                                    │
Reconcile ──┤
                                    │
        ┌─ 检查线 B：连通性闭环 ──────────────────────────────────┐
        │ parseProbeTarget → probeService(拨测 Service)           │
        │   失败 → countReadyEndpoints(核算 ready 后端数)          │
        │       ├─ listErr / ready <= 1 → 拒绝摘流               │
        │       └─ ready >= 2 → 允许摘流候选，写 DiagnosisSummary │
        │ setReadiness(写 connectivity-ready Condition)        │
        │   → kubelet 重算 Pod Ready → EndpointSlice 摘流/回切    │
        └────────────────────────────────────────────────────────┘
```

### 关键设计决策

- **以 EndpointSlice 为准，而非 Pod Ready**：EndpointSlice 的 `Endpoints[].Conditions.Ready` 已经综合了 `readinessProbe` 与所有 `readinessGates`，是 kube-proxy 实际转发的依据。
- **唯一后端拒绝摘流**：`ready <= 1` 或后端核算失败时一律拒绝摘流，保证摘流动作本身不会制造 0 可用后端。
- **不直接改 Service / iptables / EndpointSlice**：Operator 只写 Pod 的一条 `PodCondition`；`Pod Ready = readinessProbe AND 所有 readinessGates`，后续摘流与回切全部由 K8s 原生控制器联动完成。
- **`EnableDrain` 零值安全**：Go `bool` 零值为 `false`，默认只诊断不摘流；显式设置 `enableDrain: true` 才允许实际写 Condition。
- **`DeepCopy` + `MergeFrom` + `Status().Patch`**：先 `r.Get` 读最新对象，`DeepCopy` 留「改前」独立快照，再生成 JSON Merge Patch 只提交 `status` 子资源的差异，避免浅拷贝导致空补丁及覆盖 kubelet 并发写入的字段。
- **防自循环**：`For(&InspectionPolicy{}, GenerationChangedPredicate{})`，Status 回写不改变 generation，不会触发新一轮 Reconcile。

---

## 项目部署

### 环境要求

- Go 1.24+
- kubectl 1.27+
- Kubernetes 1.27+ 集群（kubeadm / Kind 均可）
- Helm 3.12+（可选）
- Make

### 前置准备

```bash
kubectl create namespace inspection-system

cat > /tmp/rules.yaml <<'EOF'
rules:
- name: pod-crashloop
  resource: pod
  condition:
    field: restartCount
    op: ">"
    value: 5
  severity: critical
  message: "Pod 频繁重启"
EOF

kubectl create configmap inspection-rules \
  --from-file=rules.yaml=/tmp/rules.yaml \
  -n default
```

### Helm 部署

```yaml
# helm/inspection-operator/values.yaml
image:
  repository: crpi-d78jk9v69c8g3p1f.cn-hangzhou.personal.cr.aliyuncs.com/k3s-sre/inspection-operator
  tag: latest
  pullPolicy: IfNotPresent
```

```bash
helm install inspection-operator ./helm/inspection-operator -n inspection-system
```

### Make 部署

```bash
make install                        # 安装 CRD
make deploy IMG=controller:latest   # 部署 Manager
kubectl apply -k config/samples/    # 创建示例 CR
```

### 卸载

```bash
kubectl delete inspectionpolicy --all
make uninstall
make undeploy
```

---

## 配置项说明

### InspectionPolicy Spec

| 字段 | 说明 | 必需 |
|---|---|---|
| `targetNamespaces` | 巡检哪些 namespace | 是 |
| `rulesConfigMap` | 规则所在 ConfigMap 名称 | 是 |
| `intervalSeconds` | 巡检周期（秒），最小 10 | 否，默认 60 |
| `alertCooldown` | 相同异常告警冷却时间（秒） | 否，默认 300 |
| `notifierWebhook` | 飞书 Webhook URL | 否 |
| `probeTargets` | 内置拨测目标，格式 `namespace/service:path`，path 省略时默认 `/` | 否 |
| `enableDrain` | 是否允许实际通过 Readiness Gate 摘流 | 否，默认 `false`（只诊断） |

### InspectionPolicy Status

| 字段 | 说明 |
|---|---|
| `lastInspectionTime` | 最近一次巡检时间 |
| `totalInspections` | 累计巡检次数 |
| `totalAnomalies` | 累计发现异常数 |
| `impactSummary` | 规则异常的影响面（关联 Service 与 ready/total 后端数） |
| `diagnosisSummary` | 最近一次拨测诊断结论（失败原因 + 摘流决策） |

### 规则 ConfigMap

| 字段 | 说明 | 必需 |
|---|---|---|
| `name` | 规则名称 | 是 |
| `resource` | 资源类型（目前支持 Pod） | 是 |
| `condition.field` | 检测字段（restartCount / phase） | 是 |
| `condition.op` | 操作符（`>` / `>=` / `==` / `<` / `<=`） | 是 |
| `condition.value` | 比较值 | 是 |
| `severity` | 严重等级（critical / warning / info） | 是 |
| `message` | 告警消息 | 是 |

---

## 使用示例

### 1. 规则巡检策略

```yaml
apiVersion: inspection.example.com/v1alpha1
kind: InspectionPolicy
metadata:
  name: cluster-health-check
  namespace: default
spec:
  targetNamespaces: [default, kube-system]
  rulesConfigMap: inspection-rules
  intervalSeconds: 30
  alertCooldown: 300
  notifierWebhook: "https://open.feishu.cn/open-apis/bot/v2/hook/xxx"
```

### 2. 连通性拨测 + Readiness Gate（Demo）

被巡检的 Pod 需要在 `spec.readinessGates` 中声明自定义门禁，并监听对应条件：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: demo-pod
  labels:
    app: demo
spec:
  readinessGates:
    - conditionType: example.com/connectivity-ready
  containers:
    - name: demo
      image: nginx:alpine
      ports:
        - containerPort: 80
---
apiVersion: v1
kind: Service
metadata:
  name: demo-svc
spec:
  selector:
    app: demo
  ports:
    - name: http
      port: 80
      targetPort: 80
```

在策略中开启拨测：

```yaml
spec:
  probeTargets:
    - "default/demo-svc:/"
  enableDrain: true   # 省略或 false 时只诊断不摘流
```

验证拨测诊断结论与后端数：

```bash
kubectl get inspectionpolicy cluster-health-check -o yaml | grep -A3 diagnosisSummary
kubectl get endpointslices -n default --show-labels
kubectl get pod demo-pod -o jsonpath='{.status.conditions}'
```

### 3. 模拟异常 Pod

```bash
kubectl run crash-pod --image=registry.k8s.io/pause:3.6 --restart=Always \
  --command -- /nonexistent-command
```

### 4. 查看巡检指标

```bash
kubectl -n inspection-operator-system port-forward deploy/inspection-operator-controller-manager 8080:8080
curl localhost:8080/metrics

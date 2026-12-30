/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	inspectionv1alpha1 "github.com/xinzhemo/inspection-operator/api/v1alpha1"
	"github.com/xinzhemo/inspection-operator/pkg/cooldown"
	"github.com/xinzhemo/inspection-operator/pkg/metrics"
	"github.com/xinzhemo/inspection-operator/pkg/notifier"
	"github.com/xinzhemo/inspection-operator/pkg/rules"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const defaultIntervalSeconds = 60

// InspectionPolicyReconciler reconciles a InspectionPolicy object
type InspectionPolicyReconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	CooldownCache *cooldown.CooldownCache
}

// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inspection.example.com,resources=inspectionpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=inspection.example.com,resources=inspectionpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inspection.example.com,resources=inspectionpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch

// Reconcile 按 InspectionPolicy.spec 定义的周期与规则巡检目标 namespace，
// 命中异常后经冷却降噪推送飞书，并把巡检统计回写 Status。
func (r *InspectionPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("reconcile被触发", "namespace", req.Namespace, "name", req.Name)
	metrics.InspectionTotal.Inc()

	var policy inspectionv1alpha1.InspectionPolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !policy.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	interval := time.Duration(policy.Spec.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = defaultIntervalSeconds * time.Second
	}
	cooldownDuration := time.Duration(policy.Spec.AlertCooldown) * time.Second
	if cooldownDuration < 0 {
		cooldownDuration = 0
	}

	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: policy.Namespace,
		Name:      policy.Spec.RulesConfigMap,
	}, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("规则 ConfigMap 不存在，等待下一周期重试", "configmap", policy.Spec.RulesConfigMap)
			return ctrl.Result{RequeueAfter: interval}, nil
		}
		return ctrl.Result{RequeueAfter: interval}, err
	}
	rulesYaml, ok := cm.Data["rules.yaml"]
	if !ok {
		logger.Error(nil, "configmap里没有 rules.yaml", "configmap", cm.Name)
		return ctrl.Result{RequeueAfter: interval}, nil
	}
	rulesConfig, err := rules.ParseRules(rulesYaml)
	if err != nil {
		logger.Error(err, "解析规则失败")
		return ctrl.Result{RequeueAfter: interval}, err
	}

	var anomalyCount int64
	var listErrs []error
	var impactSummaries []string
	for _, ns := range policy.Spec.TargetNamespaces {
		var podList corev1.PodList
		if err := r.List(ctx, &podList, client.InNamespace(ns)); err != nil {
			logger.Error(err, "无法列出Pod", "namespace", ns)
			metrics.ListErrorTotal.Inc()
			listErrs = append(listErrs, fmt.Errorf("list pods in namespace %s: %w", ns, err))
			continue
		}
		for _, pod := range podList.Items {
			for _, anomaly := range rules.MatchPod(pod, rulesConfig.Rules) {
				anomalyCount++
				metrics.AnomalyDetectedTotal.WithLabelValues(anomaly.Namespace, anomaly.Severity).Inc()
				impact := "未关联service"
				var svcList corev1.ServiceList
				if err := r.List(ctx, &svcList, client.InNamespace(anomaly.Namespace)); err != nil {
					logger.Error(err, "查询service失败", "namespace", anomaly.Namespace)
					metrics.ListErrorTotal.Inc()
					var impacts []string
					impacts = append(impacts, "影响面查询失败")
				} else {
					for _, svc := range svcList.Items {
						if len(svc.Spec.Selector) == 0 {
							continue
						}
						if !labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(pod.Labels)) {
							continue
						}
						var sliceList discoveryv1.EndpointSliceList
						if err := r.List(ctx, &sliceList, client.InNamespace(anomaly.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: svc.Name}); err != nil {
							logger.Error(err, "查询endpointslice失败", "service", svc.Name)
							metrics.ListErrorTotal.Inc()
							impact = "影响面查询失败"
							continue
						}
						ready, total := 0, 0
						for _, slice := range sliceList.Items {
							for _, ep := range slice.Endpoints {
								total++
								if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
									ready++
								}
							}
						}
						impact = fmt.Sprintf("%s(%d/%d)", svc.Name, ready, total)
					}
				}
				impactSummaries = append(impactSummaries, fmt.Sprintf("%s:%s", anomaly.PodName, impact))
				anomalyKey := fmt.Sprintf("%s/%s/%s", anomaly.Namespace, anomaly.PodName, anomaly.RuleName)
				if !r.CooldownCache.ShouldAlert(anomalyKey, cooldownDuration) {
					continue
				}
				if policy.Spec.NotifierWebhook == "" {
					continue
				}
				message := fmt.Sprintf(
					"[告警]K8S巡检异常\nNamespace: %s\nPod: %s\n规则: %s\n严重等级: %s\n异常值: %d\n影响面:%s",
					anomaly.Namespace, anomaly.PodName, anomaly.Message, anomaly.Severity, anomaly.Value, impact,
				)
				if err := notifier.SendFeishuAlert(policy.Spec.NotifierWebhook, message); err != nil {
					metrics.NotifyErrorTotal.Inc()
					logger.Error(err, "飞书告警失败，不写入冷却以便下轮重试", "pod", anomaly.PodName)
					continue
				}
				// 只有真正发送成功才写冷却
				r.CooldownCache.MarkAlerted(anomalyKey, cooldownDuration)
			}
		}
	}
	var probeFailures []string
	for _, target := range policy.Spec.ProbeTargets {
		ns, svc, path, err := parseProbeTarget(target)
		if err != nil {
			logger.Error(err, "拨测格式错误", "target", target)
			continue
		}
		if err := r.probeService(ctx, ns, svc, path); err != nil {
			ready, listErr := r.countReadyEndpoints(ctx, ns, svc)
			var decision string
			switch {
			case listErr != nil:
				decision = fmt.Sprintf("后端核算失败,拒绝摘流%v", listErr)
				logger.Error(listErr, "统计endpointslice就绪后端失败", "namespace", ns, "service", svc)
			case ready <= 1:
				decision = fmt.Sprintf("可用后端%d个,拒绝摘流", ready)
			default:
				decision = fmt.Sprintf("可用后端%d个,允许摘流", ready)
			}
			probeFailures = append(probeFailures, fmt.Sprintf("%s/%s:%s (%v) %s", ns, svc, path, err, decision))
			logger.Info("拨测失败", "namespace", ns, "service", svc, "path", path, "err", err)
			if policy.Spec.EnableDrain && listErr == nil && ready >= 2 {
				badPod, findErr := r.findUnhealthyPod(ctx, ns, svc, path)
				if findErr != nil {
					logger.Error(findErr, "定位不健康pod失败", "namespace", ns, "service", svc)
				} else if badPod != nil {
					drainErr := r.setReadiness(ctx, badPod, false, "connectivityProbefailed", fmt.Sprintf("service%s/%s probe %s failed: %v", ns, svc, path, err))
					if drainErr != nil {
						logger.Error(drainErr, "写入摘流门禁失败", "pod", badPod.Namespace+"/"+badPod.Name)
					} else {
						logger.Info("一摘除不健康Pod", "pod", badPod.Namespace+"/"+badPod.Name, "service", ns+"/"+svc)
					}
				}
			}
			anomalyKey := fmt.Sprintf("probe/%s/%s", ns, svc)
			if !r.CooldownCache.ShouldAlert(anomalyKey, cooldownDuration) {
				continue
			}
			if policy.Spec.NotifierWebhook == "" {
				continue
			}
			message := fmt.Sprintf("[告警]K8s的连通性失败\nNamespace: %s\nService: %s\nPath: %s\n原因:%v\n处置:%s", ns, svc, path, err, decision)
			if err := notifier.SendFeishuAlert(policy.Spec.NotifierWebhook, message); err != nil {
				metrics.NotifyErrorTotal.Inc()
				logger.Error(err, "拨测告警发送失败,不写入冷却", "service", svc)
				continue
			}
			r.CooldownCache.MarkAlerted(anomalyKey, cooldownDuration)
		} else if policy.Spec.EnableDrain {
			if err := r.restorePodReadiness(ctx, ns, svc, path); err != nil {
				logger.Error(err, "恢复pod门禁失败", "namespace", ns, "service", svc)
			}
		}
	}
	r.CooldownCache.Clean()

	base := policy.DeepCopy()
	now := metav1.Now()
	policy.Status.LastInspectionTime = &now
	policy.Status.TotalInspections++
	policy.Status.TotalAnomalies += anomalyCount
	policy.Status.ImpactSummary = strings.Join(impactSummaries, "|")
	policy.Status.DiagnosisSummary = strings.Join(probeFailures, "|")
	if err := r.Status().Patch(ctx, &policy, client.MergeFrom(base)); err != nil {
		logger.Error(err, "回写 InspectionPolicy Status 失败")
		return ctrl.Result{RequeueAfter: interval}, err
	}

	if len(listErrs) > 0 {
		return ctrl.Result{RequeueAfter: interval}, errors.Join(listErrs...)
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *InspectionPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&inspectionv1alpha1.InspectionPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}
func parseProbeTarget(target string) (namespace, service, path string, err error) {
	parts := strings.SplitN(target, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", fmt.Errorf("指针打印的格式为ns/svc:path,实际为%q", target)
	}
	namespace = parts[0]
	svcPath := strings.SplitN(parts[1], ":", 2)
	service = svcPath[0]
	if service == "" {
		return "", "", "", fmt.Errorf("缺少服务名称: %q", target)
	}
	path = "/"
	if len(svcPath) == 2 && svcPath[1] != "" {
		path = svcPath[1]
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return namespace, service, path, nil
}

const (
	probePortName  = "http"
	probeBodyLimit = 4 << 10
)

var probeHttpClient = &http.Client{
	Timeout: 3 * time.Second,
	Transport: &http.Transport{
		DisableKeepAlives: true,
	}}

func (r *InspectionPolicyReconciler) probeService(ctx context.Context, namespace, service, path string) error {
	var svc corev1.Service
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: service}, &svc); err != nil {
		return fmt.Errorf("获取服务失败: %w", err)
	}
	switch {
	case svc.Spec.Type == corev1.ServiceTypeExternalName:
		return fmt.Errorf("服务 %s/%s 是 ExternalName 类型，无法在集群内拨测", namespace, service)
	case svc.Spec.ClusterIP == "":
		return fmt.Errorf("服务 %s/%s 尚未分配 ClusterIP", namespace, service)
	case svc.Spec.ClusterIP == corev1.ClusterIPNone:
		return fmt.Errorf("服务 %s/%s 是 Headless Service(ClusterIP=None)", namespace, service)
	}
	if len(svc.Spec.Ports) == 0 {
		return fmt.Errorf("服务%s/%s未定义端口", namespace, service)
	}
	port := svc.Spec.Ports[0].Port
	for _, p := range svc.Spec.Ports {
		if p.Name == probePortName {
			port = p.Port
			break
		}
	}
	u := url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("%s.%s.svc.cluster.local:%d", service, namespace, port),
		Path:   path,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	resp, err := probeHttpClient.Do(req)
	if err != nil {
		return fmt.Errorf("拨测请求失败: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeBodyLimit))
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("拨测返回状态码%d", resp.StatusCode)
	}
	return nil
}

// 判断存活后端
func (r *InspectionPolicyReconciler) countReadyEndpoints(ctx context.Context, namespace, service string) (int, error) {
	var sliceList discoveryv1.EndpointSliceList
	if err := r.List(ctx, &sliceList, client.InNamespace(namespace), client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		return 0, fmt.Errorf("列出endpointslice切片失败:%w", err)
	}
	ready := 0
	for _, slice := range sliceList.Items {
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
				ready++
			}
		}
	}
	return ready, nil
}

const connectivityReadycond = "example.com/connectivity-ready"

func (r *InspectionPolicyReconciler) setReadiness(ctx context.Context, pod *corev1.Pod, ready bool, reason, message string) error {
	declared := false
	for _, gate := range pod.Spec.ReadinessGates {
		if gate.ConditionType == connectivityReadycond {
			declared = true
			break
		}
	}
	if !declared {
		return nil
	}
	var current corev1.Pod
	if err := r.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &current); err != nil {
		return fmt.Errorf("获取Pod %s/%s失败:%w", pod.Namespace, pod.Name, err)
	}
	base := current.DeepCopy()
	desired := corev1.ConditionFalse
	if ready {
		desired = corev1.ConditionTrue
	}
	found := false
	for i := range current.Status.Conditions {
		c := &current.Status.Conditions[i]
		if c.Type == connectivityReadycond {
			found = true
			//状态与信息都没变就返回 true
			if c.Status == desired && c.Reason == reason && c.Message == message {
				return nil
			}
			//只有真正状态翻转才刷新时间
			if c.Status != desired {
				c.Status = desired
				c.LastTransitionTime = metav1.Now()
			}
			c.Reason = reason
			c.Message = message
			break
		}
	}
	if !found {
		current.Status.Conditions = append(current.Status.Conditions, corev1.PodCondition{
			Type:               connectivityReadycond,
			Status:             desired,
			Reason:             reason,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		})
	}
	return r.Status().Patch(ctx, &current, client.MergeFrom(base))
}
func (r *InspectionPolicyReconciler) findUnhealthyPod(ctx context.Context, namespeace, service, path string) (*corev1.Pod, error) {
	var sliceList discoveryv1.EndpointSliceList
	if err := r.List(ctx, &sliceList, client.InNamespace(namespeace), client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		return nil, fmt.Errorf("列出endpointslice失败: %w", err)
	}
	for _, slice := range sliceList.Items {
		var port *int32
		for i := range slice.Ports {
			if slice.Ports[i].Port == nil {
				continue
			}
			if slice.Ports[i].Name != nil && *slice.Ports[i].Name == probePortName {
				port = slice.Ports[i].Port
				break
			}
			if port == nil {
				port = slice.Ports[i].Port
			}
		}
		if port == nil {
			continue
		}
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			if ep.TargetRef == nil || len(ep.Addresses) == 0 || ep.TargetRef.Name == "" || ep.TargetRef.Kind != "Pod" {
				continue
			}
			u := url.URL{
				Scheme: "http",
				Host:   fmt.Sprintf("%s:%d", ep.Addresses[0], *port),
				Path:   path,
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if err != nil {
				return nil, fmt.Errorf("构造pod拨测请求失败:%w", err)
			}
			resp, err := probeHttpClient.Do(req)
			if err != nil {
				return r.getPodByRef(ctx, namespeace, ep.TargetRef.Name)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeBodyLimit))
			resp.Body.Close()
			if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
				return r.getPodByRef(ctx, namespeace, ep.TargetRef.Name)
			}
		}
	}
	return nil, nil
}
func (r *InspectionPolicyReconciler) getPodByRef(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	var pod corev1.Pod
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pod); err != nil {
		return nil, fmt.Errorf("获取Pod %s/%s失败:%w", namespace, name, err)
	}
	return &pod, nil
}
func (r *InspectionPolicyReconciler) restorePodReadiness(ctx context.Context, namespace, service, path string) error {
	var sliceList discoveryv1.EndpointSliceList
	if err := r.List(ctx, &sliceList, client.InNamespace(namespace), client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		return fmt.Errorf("列出endpointslice失败:%w", err)
	}
	for _, slice := range sliceList.Items {
		for _, ep := range slice.Endpoints {
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" || ep.TargetRef.Name == "" {
				continue
			}
			var pod corev1.Pod
			if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ep.TargetRef.Name}, &pod); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("获取pod %s/%s失败:%w", namespace, ep.TargetRef.Name, err)
			}
			drained := false
			for _, c := range pod.Status.Conditions {
				if c.Type == connectivityReadycond && c.Status == corev1.ConditionFalse {
					drained = true
					break
				}
			}
			if !drained {
				continue
			}
			//回切前直连pod ip 验证是否恢复
			var port *int32
			for i := range slice.Ports {
				if slice.Ports[i].Port == nil {
					continue
				}
				if slice.Ports[i].Name != nil && *slice.Ports[i].Name == probePortName {
					port = slice.Ports[i].Port
					break
				}
				if port == nil {
					port = slice.Ports[i].Port
				}
			}
			if port == nil || len(ep.Addresses) == 0 {
				continue
			}
			u := url.URL{
				Scheme: "http",
				Host:   fmt.Sprintf("%s:%d", ep.Addresses[0], *port),
				Path:   path,
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if err != nil {
				return fmt.Errorf("构造回切验证请求失败: %w", err)
			}
			resp, err := probeHttpClient.Do(req)
			if err != nil {
				continue //未恢复则不回切
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeBodyLimit))
			resp.Body.Close()
			if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
				continue //还未恢复
			}
			if err := r.setReadiness(ctx, &pod, true, "connectivityProbeREcovered", fmt.Sprintf("service%s/%s probe recoverd", namespace, service)); err != nil {
				return fmt.Errorf("恢复pod%s/%s 门禁失败:%w", namespace, pod.Name, err)
			}
		}
	}
	return nil
}

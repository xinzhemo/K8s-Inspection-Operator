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
					impact = "查询影响面失败"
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
						impact = fmt.Sprintf("%s(%d%d)", svc.Name, ready, total)
						break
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
					"【告警】K8S巡检异常\nNamespace: %s\nPod: %s\n规则: %s\n严重等级: %s\n异常值: %d\n影响面：%s",
					anomaly.Namespace, anomaly.PodName, anomaly.Message, anomaly.Severity, anomaly.Value, impact,
				)
				if err := notifier.SendFeishuAlert(policy.Spec.NotifierWebhook, message); err != nil {
					metrics.NotifyErrorTotal.Inc()
					logger.Error(err, "飞书告警失败，不写入冷却以便下轮重试", "pod", anomaly.PodName)
					continue
				}
				// 只有真正发送成功才写冷却
				r.CooldownCache.MarkAlerted(anomalyKey)
			}
		}
	}
	r.CooldownCache.Clean(cooldownDuration)

	now := metav1.Now()
	policy.Status.LastInspectionTime = &now
	policy.Status.TotalInspections++
	policy.Status.TotalAnomalies += anomalyCount
	policy.Status.ImpactSummary = strings.Join(impactSummaries, "|")
	if err := r.Status().Update(ctx, &policy); err != nil {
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

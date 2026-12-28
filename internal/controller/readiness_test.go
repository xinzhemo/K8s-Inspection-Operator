package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSetReadinessDrainAndRestore(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
		Spec: corev1.PodSpec{
			ReadinessGates: []corev1.PodReadinessGate{{ConditionType: connectivityReadycond}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(pod).WithStatusSubresource(&corev1.Pod{}).Build()
	r := &InspectionPolicyReconciler{Client: c, Scheme: scheme}
	key := types.NamespacedName{Name: "demo", Namespace: "default"}
	ctx := context.Background()

	// 第一次：摘流，condition 不存在走 append
	if err := r.setReadiness(ctx, pod, false, "ProbeFailed", "down"); err != nil {
		t.Fatal(err)
	}
	var got corev1.Pod
	_ = c.Get(ctx, key, &got)
	if len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Status != corev1.ConditionFalse {
		t.Fatalf("摘流失败: %+v", got.Status.Conditions)
	}

	// 第二次：恢复，走「condition 已存在」
	if err := r.setReadiness(ctx, &got, true, "ProbeRecovered", "up"); err != nil {
		t.Fatal(err)
	}
	_ = c.Get(ctx, key, &got)
	if got.Status.Conditions[0].Status != corev1.ConditionTrue ||
		got.Status.Conditions[0].Reason != "ProbeRecovered" {
		t.Fatalf("恢复失败: %+v", got.Status.Conditions)
	}
}

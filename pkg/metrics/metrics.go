package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	InspectionTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "inspection_total",
			Help: "集群巡检次数",
		},
	)
	AnomalyDetectedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "anomaly_detected_total",
			Help: "集群巡检异常总数",
		},
		[]string{"namespace", "severity"},
	)
	ListErrorTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "inspection_list_error_total",
			Help: "巡检过程中List k8s对象失败次数",
		},
	)
	NotifyErrorTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "inspection_notify_error_total",
			Help: "告知通知发送失败的次数",
		},
	)
)

func init() {
	metrics.Registry.MustRegister(InspectionTotal)
	metrics.Registry.MustRegister(AnomalyDetectedTotal)
	metrics.Registry.MustRegister(ListErrorTotal)
	metrics.Registry.MustRegister(NotifyErrorTotal)
}

package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
)

// RecommendRecorder emits recommender telemetry. Labels are bounded enums
// (status, role, stage, kind, result); never asset or person IDs.
type RecommendRecorder struct {
	candidates   *prometheus.GaugeVec
	qualified    prometheus.Gauge
	selection    *prometheus.GaugeVec
	drift        *prometheus.GaugeVec
	inference    *prometheus.CounterVec
	inferenceLat *prometheus.HistogramVec
	queue        *prometheus.GaugeVec
	queueAge     prometheus.Gauge
	jobs         *prometheus.CounterVec
	scans        *prometheus.CounterVec
	batchItems   *prometheus.CounterVec
	batchDur     *prometheus.HistogramVec
	swapWait     *prometheus.CounterVec
	deferred     *prometheus.CounterVec

	inferenceOTel otelmetric.Int64Counter
	jobsOTel      otelmetric.Int64Counter
}

// NewRecommend registers recommender collectors.
func NewRecommend(registry *prometheus.Registry) (*RecommendRecorder, error) {
	ns, sub := namespace, "recommend"
	r := &RecommendRecorder{
		candidates: prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub, Name: "candidates",
			Help: "Discovered assets by recommendation status."}, []string{"status"}),
		qualified: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub, Name: "qualified_candidates",
			Help: "Metadata-qualified assets (desired candidate-tag members)."}),
		selection: prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub, Name: "selection",
			Help: "Global selection: target, desired, observed publish-tag members and shortfall."}, []string{"kind"}),
		drift: prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub, Name: "tag_drift",
			Help: "Managed tag drift by role: desired-but-missing and unexpected members."}, []string{"role", "kind"}),
		inference: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub, Name: "inference_total",
			Help: "Analysis stage outcomes."}, []string{"stage", "result"}),
		inferenceLat: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Subsystem: sub, Name: "inference_duration_seconds",
			Help: "Analyzer call latency.", Buckets: []float64{.25, .5, 1, 2.5, 5, 10, 30, 60, 120}}, []string{"stage"}),
		queue: prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub, Name: "queue_depth",
			Help: "Per-asset work queue depth."}, []string{"kind"}),
		queueAge: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Subsystem: sub, Name: "queue_oldest_age_seconds",
			Help: "Age of the oldest pending work item."}),
		jobs: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub, Name: "jobs_total",
			Help: "Control-plane jobs by kind and status transition."}, []string{"kind", "status"}),
		scans: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub, Name: "scans_total",
			Help: "Discovery scans by kind and result."}, []string{"kind", "result"}),
		batchItems: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub, Name: "batch_items_total",
			Help: "Assets run through a batch phase."}, []string{"phase"}),
		batchDur: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Subsystem: sub, Name: "batch_phase_seconds",
			Help: "Batch phase duration (a proxy for GPU time).", Buckets: []float64{1, 5, 15, 60, 300, 900, 1800, 3600}}, []string{"phase"}),
		swapWait: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub, Name: "batch_swap_wait_seconds_total",
			Help: "Time spent waiting for model swaps or gateway throttling."}, []string{"phase"}),
		deferred: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Subsystem: sub, Name: "batch_deferred_total",
			Help: "Assets returned to the queue unanalyzed (wait allowance or deadline exhausted)."}, []string{"phase"}),
	}
	for _, c := range []prometheus.Collector{r.candidates, r.qualified, r.selection, r.drift, r.inference, r.inferenceLat, r.queue, r.queueAge, r.jobs, r.scans, r.batchItems, r.batchDur, r.swapWait, r.deferred} {
		if err := registry.Register(c); err != nil {
			return nil, err
		}
	}
	m := otel.Meter(meterName)
	var err error
	if r.inferenceOTel, err = m.Int64Counter("immich_skylight.recommend.inference"); err != nil {
		return nil, err
	}
	if r.jobsOTel, err = m.Int64Counter("immich_skylight.recommend.jobs"); err != nil {
		return nil, err
	}
	return r, nil
}

// RecommendCandidates records candidate counts.
func (r *RecommendRecorder) RecommendCandidates(byStatus map[string]int, qualified int) {
	r.candidates.Reset()
	for s, n := range byStatus {
		r.candidates.WithLabelValues(s).Set(float64(n))
	}
	r.qualified.Set(float64(qualified))
}

// RecommendSelection records global selection counts.
func (r *RecommendRecorder) RecommendSelection(target, desired, observed, shortfall int) {
	r.selection.WithLabelValues("target").Set(float64(target))
	r.selection.WithLabelValues("desired").Set(float64(desired))
	r.selection.WithLabelValues("observed").Set(float64(observed))
	r.selection.WithLabelValues("shortfall").Set(float64(shortfall))
}

// RecommendTagDrift records managed tag drift.
func (r *RecommendRecorder) RecommendTagDrift(role string, missing, unexpected int) {
	r.drift.WithLabelValues(role, "missing").Set(float64(missing))
	r.drift.WithLabelValues(role, "unexpected").Set(float64(unexpected))
}

// RecommendBatch records one batch phase (phase duration is a GPU-time proxy).
func (r *RecommendRecorder) RecommendBatch(phase string, items int, d, swapWait time.Duration, deferred int) {
	r.batchItems.WithLabelValues(phase).Add(float64(items))
	r.batchDur.WithLabelValues(phase).Observe(d.Seconds())
	r.swapWait.WithLabelValues(phase).Add(swapWait.Seconds())
	r.deferred.WithLabelValues(phase).Add(float64(deferred))
}

// RecommendInference records one stage outcome.
func (r *RecommendRecorder) RecommendInference(stage, result string, d time.Duration) {
	r.inference.WithLabelValues(stage, result).Inc()
	if d > 0 {
		r.inferenceLat.WithLabelValues(stage).Observe(d.Seconds())
	}
	r.inferenceOTel.Add(context.Background(), 1, otelmetric.WithAttributes(attribute.String("stage", stage), attribute.String("result", result)))
}

// RecommendQueue records queue depth.
func (r *RecommendRecorder) RecommendQueue(pendingIngest, pendingAnalysis int, oldest time.Duration) {
	r.queue.WithLabelValues("ingest").Set(float64(pendingIngest))
	r.queue.WithLabelValues("analyze").Set(float64(pendingAnalysis))
	r.queueAge.Set(oldest.Seconds())
}

// RecommendJob records a job status transition.
func (r *RecommendRecorder) RecommendJob(kind, status string) {
	r.jobs.WithLabelValues(kind, status).Inc()
	r.jobsOTel.Add(context.Background(), 1, otelmetric.WithAttributes(attribute.String("kind", kind), attribute.String("status", status)))
}

// RecommendScan records a scan result.
func (r *RecommendRecorder) RecommendScan(kind, result string) {
	r.scans.WithLabelValues(kind, result).Inc()
}

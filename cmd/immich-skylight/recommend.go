package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/jfroy/immich-skylight/internal/api"
	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/httpx"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/inference"
	"github.com/jfroy/immich-skylight/internal/managed"
	"github.com/jfroy/immich-skylight/internal/metrics"
	"github.com/jfroy/immich-skylight/internal/recommend"
	"github.com/jfroy/immich-skylight/internal/state"
	isync "github.com/jfroy/immich-skylight/internal/sync"
)

// newRecommender builds the recommender from configuration. Invalid
// manifests or analyzer settings fail startup without any network
// call or write.
func newRecommender(cfg *config.Config, st *state.State, log *slog.Logger, registry *prometheus.Registry, rec *metrics.Recorder) (*recommend.Service, error) {
	rc := cfg.Recommend
	im, err := immich.New(immich.Options{
		BaseURL: cfg.ImmichURL, APIKey: cfg.ImmichAPIKey,
		HTTPClient: httpx.NewClient(rec, func(*http.Request) string { return "immich" }, 5*time.Minute),
		UserAgent:  "immich-skylight/" + version,
	})
	if err != nil {
		return nil, err
	}
	o := recommend.Options{Config: cfg, State: st, Immich: im, Logger: log, Version: version, ImmichURL: cfg.ImmichURL}
	if m, err := metrics.NewRecommend(registry); err == nil {
		o.Metrics = m
	} else {
		return nil, fmt.Errorf("registering recommender metrics: %w", err)
	}
	if rc.Inference.Enabled() {
		if o.Manifest, err = inference.LoadManifest(rc.Inference.PipelineFile, rc.Inference.Architecture); err != nil {
			return nil, err
		}
		vlm, err := inference.NewOpenAI(inference.OpenAIOptions{
			BaseURL: rc.Inference.BaseURL, APIKey: rc.Inference.APIKey, Model: rc.Inference.Model, Revision: rc.Inference.ModelRevision,
			Timeout: rc.Inference.Timeout, Local: rc.Inference.Local(),
			Transport: inferenceTransport(rec, "inference"),
		})
		if err != nil {
			return nil, err
		}
		o.VLM = vlm
		for _, spec := range o.Manifest.Classifiers() {
			g, err := inference.NewPolicyClassifier(spec, inference.PolicyClassifierOptions{
				BaseURL: rc.Inference.BaseURL, APIKey: rc.Inference.APIKey, Transport: inferenceTransport(rec, "guard"),
			})
			if err != nil {
				return nil, err
			}
			o.Guards = append(o.Guards, g)
		}
	}
	return recommend.New(o)
}

// newControlServer builds the authenticated control-plane listener,
// separate from metrics/health and workflow ingress.
func newControlServer(cfg *config.Config, rs *recommend.Service, st *state.State, log *slog.Logger) (*http.Server, error) {
	c := cfg.Recommend.Control
	h, err := api.NewServer(api.ServerOptions{
		Handler: api.NewHandler(rs, c.ReadToken, c.WriteToken, log), Audit: st, DocsEnabled: c.DocsEnabled, Logger: log,
	})
	if err != nil {
		return nil, err
	}
	return &http.Server{
		Addr: c.Addr, Handler: h,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}, nil
}

// syncView exposes the (possibly not yet constructed) sync engine's status
// and nudge to the recommender without any Skylight operations.
type syncView struct{ p *atomic.Pointer[isync.Syncer] }

func (v syncView) Report() managed.SyncReport {
	if s := v.p.Load(); s != nil {
		return s.Report()
	}
	return managed.SyncReport{}
}

func (v syncView) Trigger() {
	if s := v.p.Load(); s != nil {
		s.Trigger()
	}
}

// inferenceTransport is the instrumented transport for analyzer calls. It
// has no response-header timeout: a model-pool router holds requests while it
// loads a model (up to its swap budget); INFERENCE_TIMEOUT and the stage
// timeouts bound each call instead.
func inferenceTransport(rec httpx.Metrics, target string) http.RoundTripper {
	return httpx.NewTransport(httpx.DefaultBase(0), rec, func(*http.Request) string { return target })
}

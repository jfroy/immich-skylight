package sync

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/managed"
	"github.com/jfroy/immich-skylight/internal/media"
	"github.com/jfroy/immich-skylight/internal/metrics"
	"github.com/jfroy/immich-skylight/internal/state"
)

type fakeGate struct {
	mu          sync.Mutex
	sel         managed.Selection
	reanalysis  []string
	checkUpload func(context.Context, string, string) (bool, error)
}

func (g *fakeGate) CheckUpload(ctx context.Context, id, digest string) (bool, error) {
	if g.checkUpload != nil {
		return g.checkUpload(ctx, id, digest)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_, denied := g.sel.Denied[id]
	return !denied && g.sel.Approved[id] == digest, nil
}

func (g *fakeGate) Selection(context.Context) (managed.Selection, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sel, nil
}

func (g *fakeGate) RequestReanalysis(_ context.Context, id, _ string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reanalysis = append(g.reanalysis, id)
}

var mediaOpts = media.Options{MaxEdge: 128, MaxPixels: 1 << 22, MinEdge: 8}

func newRecorder(t *testing.T) (*metrics.Recorder, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	rec, err := metrics.New(reg)
	if err != nil {
		t.Fatal(err)
	}
	return rec, reg
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func now() time.Time { return time.Now() }

func jpegOf(shade uint8) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = shade, shade/2, 255-shade, 255
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, nil)
	return b.Bytes()
}

func digestOf(t *testing.T, b []byte) (string, []byte) {
	t.Helper()
	r, err := media.Prepare(b, mediaOpts)
	if err != nil {
		t.Fatal(err)
	}
	return r.Digest, r.JPEG
}

func managedSetup(t *testing.T) (*fakeImmich, *fakeSkylight, *Syncer, *fakeGate, *state.State) {
	t.Helper()
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.Favorites = false
		c.Tags = []string{"Skylight/Publish"}
		c.RemoveUnselected = true
		c.Recommend = &config.Recommend{PublishTag: "Skylight/Publish"}
	})
	fi.byTag = map[string][]map[string]any{}
	fi.images = map[string][]byte{}
	gate := &fakeGate{sel: managed.Selection{TagID: "pub", Approved: map[string]string{}, Denied: map[string]string{},
		Pairs: map[string]string{}, Known: map[string]bool{}, Rendition: "preview", Media: mediaOpts}}
	rec, reg := newRecorder(t)
	_ = reg
	s, err := New(context.Background(), Options{Config: cfg, State: st, Logger: testLogger(), Metrics: rec, SkylightBaseURL: skyBase + "/api", Gate: gate})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(s.tags) != 0 {
		t.Fatalf("publish tag resolved by name: %v", s.tags)
	}
	return fi, fs, s, gate, st
}

func TestManagedGateDelivery(t *testing.T) {
	fi, fs, s, gate, st := managedSetup(t)
	ctx := context.Background()
	imgA, imgManual := jpegOf(10), jpegOf(200)
	fi.images["a"], fi.images["manual"] = imgA, imgManual
	fi.byTag["pub"] = []map[string]any{asset("a", "image/jpeg", "IMAGE"), asset("manual", "image/jpeg", "IMAGE")}

	// Not ready (no completed projection): nothing managed is delivered.
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fs.uploads) != 0 {
		t.Fatalf("uploaded before a completed projection: %v", fs.uploads)
	}

	digest, sanitized := digestOf(t, imgA)
	gate.sel.Ready, gate.sel.Generation = true, 1
	gate.sel.Approved["a"] = digest
	gate.sel.Known["a"] = true
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fs.uploads) != 1 {
		t.Fatalf("uploads = %d (manual tag insertion must not deliver)", len(fs.uploads))
	}
	for _, body := range fs.uploads {
		if body != string(sanitized) {
			t.Fatal("uploaded bytes differ from the approved sanitized rendition")
		}
	}
	rep := s.Report()
	if !rep.ManagedReady || rep.Approved != 1 || len(rep.Frames) != 1 || rep.Frames[0].Tracked != 1 {
		t.Fatalf("report: %+v", rep)
	}
	// No unknown outcomes after a clean upload.
	if ops, _ := st.UnknownSyncOps(ctx); len(ops) != 0 {
		t.Fatalf("journal left entries: %+v", ops)
	}
}

func TestManagedDigestMismatchBlocks(t *testing.T) {
	fi, fs, s, gate, _ := managedSetup(t)
	fi.images["a"] = jpegOf(10)
	fi.byTag["pub"] = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	gate.sel.Ready = true
	gate.sel.Approved["a"] = "digest-of-other-bytes"
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.uploads) != 0 {
		t.Fatal("unchecked bytes uploaded")
	}
	if len(gate.reanalysis) != 1 || gate.reanalysis[0] != "a" {
		t.Fatalf("reanalysis not requested: %v", gate.reanalysis)
	}
	if s.Report().Blocked != 1 {
		t.Fatalf("blocked count: %+v", s.Report())
	}
}

func TestManagedPhotoOutsideTimelineNotUploaded(t *testing.T) {
	// Every Immich 4 response states the visibility, so an asset without one
	// is not assumed to be in the timeline.
	for name, visibility := range map[string]any{"archived": "archive", "locked": "locked", "unstated": nil} {
		t.Run(name, func(t *testing.T) {
			fi, fs, s, gate, _ := managedSetup(t)
			img := jpegOf(10)
			fi.images["a"] = img
			a := asset("a", "image/jpeg", "IMAGE")
			a["visibility"] = visibility
			fi.byTag["pub"] = []map[string]any{a}
			digest, _ := digestOf(t, img)
			gate.sel.Ready = true
			gate.sel.Approved["a"] = digest
			if err := s.Once(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(fs.uploads) != 0 {
				t.Fatal("managed asset outside the timeline uploaded")
			}
		})
	}
}

func TestManagedWritePauseStopsSync(t *testing.T) {
	fi, fs, s, gate, st := managedSetup(t)
	img := jpegOf(10)
	fi.images["a"] = img
	fi.byTag["pub"] = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	digest, _ := digestOf(t, img)
	gate.sel.Ready = true
	gate.sel.Approved["a"] = digest
	if err := st.SetPaused(context.Background(), []string{state.PauseAllWrites}, true, "pause", "operator", now()); err != nil {
		t.Fatal(err)
	}
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.uploads) != 0 {
		t.Fatal("sync uploaded while all_writes was paused")
	}
}

func TestManagedMetadataRecheckBlocksUpload(t *testing.T) {
	fi, fs, s, gate, _ := managedSetup(t)
	img := jpegOf(10)
	fi.images["a"] = img
	fi.byTag["pub"] = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	digest, _ := digestOf(t, img)
	gate.sel.Ready = true
	gate.sel.Approved["a"] = digest
	checked := false
	gate.checkUpload = func(_ context.Context, id, got string) (bool, error) {
		checked = true
		if id != "a" || got != digest {
			t.Fatalf("unexpected approval lookup: %s %s", id, got)
		}
		return false, nil // Immich metadata or people changed after search
	}
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !checked || len(fs.uploads) != 0 {
		t.Fatalf("metadata recheck=%v, uploads=%d", checked, len(fs.uploads))
	}
}

func TestManagedRemovalRules(t *testing.T) {
	fi, fs, s, gate, st := managedSetup(t)
	ctx := context.Background()
	// Tracked on the frame: routine outgoing x (paired with y), revoked r,
	// and a legacy manual photo l.
	for i, id := range []string{"x", "r", "l"} {
		if err := st.MarkSent(ctx, id, state.Sent{Messages: map[string][]int{"111": {100 + i}}}); err != nil {
			t.Fatal(err)
		}
	}
	gate.sel.Ready = true
	gate.sel.Known = map[string]bool{"x": true, "r": true, "y": true}
	gate.sel.Pairs = map[string]string{"x": "y"}
	gate.sel.Denied = map[string]string{"r": "revoked_safety"}
	// y is approved but its rendition cannot be fetched (no image): the
	// replacement fails, so x must stay on the frame.
	gate.sel.Approved = map[string]string{"y": "whatever"}
	fi.byTag["pub"] = []map[string]any{asset("y", "image/jpeg", "IMAGE")}

	_ = s.Once(ctx)
	deleted := map[int]bool{}
	for _, id := range fs.deleted {
		deleted[id] = true
	}
	if !deleted[101] {
		t.Error("urgent revocation not removed")
	}
	if deleted[100] {
		t.Error("routine outgoing photo removed before its replacement landed")
	}
	if deleted[102] {
		t.Error("legacy photo removed before the selector transition was approved")
	}
	if rep := s.Report(); rep.Frames[0].RetainedPendingReplacement != 1 || rep.LegacyRetained != 1 {
		t.Fatalf("report: %+v", rep)
	}

	// Replacement lands: the outgoing photo can go.
	img := jpegOf(77)
	fi.images["y"] = img
	d, _ := digestOf(t, img)
	gate.sel.Approved["y"] = d
	gate.sel.TransitionApproved = true
	_ = s.Once(ctx)
	deleted = map[int]bool{}
	for _, id := range fs.deleted {
		deleted[id] = true
	}
	if !deleted[100] || !deleted[102] {
		t.Fatalf("after replacement/transition: deleted %v", fs.deleted)
	}
}

func TestManagedUnknownOutcomeHolds(t *testing.T) {
	fi, fs, s, gate, st := managedSetup(t)
	ctx := context.Background()
	img := jpegOf(33)
	fi.images["a"] = img
	fi.byTag["pub"] = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	d, _ := digestOf(t, img)
	gate.sel.Ready = true
	gate.sel.Approved["a"] = d
	fs.s3Fail = true // message created, bytes not stored: unknown acceptance
	_ = s.Once(ctx)
	ops, _ := st.UnknownSyncOps(ctx)
	if len(ops) != 1 || ops[0].AssetID != "a" || ops[0].FrameID != "111" {
		t.Fatalf("unknown outcome not journaled: %+v", ops)
	}
	fs.s3Fail = false
	fs.mu.Lock()
	before := fs.nextID
	fs.mu.Unlock()
	_ = s.Once(ctx)
	fs.mu.Lock()
	after := fs.nextID
	fs.mu.Unlock()
	if after != before {
		t.Fatal("upload with unknown outcome was replayed")
	}
	// An operator's verified resolution releases the hold.
	if err := st.ResolveSyncOp(ctx, ops[0].ID, false, nil, now()); err != nil {
		t.Fatal(err)
	}
	_ = s.Once(ctx)
	if len(fs.uploads) != 1 {
		t.Fatalf("upload after verified_absent: %v", fs.uploads)
	}
}

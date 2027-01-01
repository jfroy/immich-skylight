package sync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/jfroy/immich-skylight/internal/config"
	"github.com/jfroy/immich-skylight/internal/immich"
	"github.com/jfroy/immich-skylight/internal/metrics"
	"github.com/jfroy/immich-skylight/internal/skylight"
	"github.com/jfroy/immich-skylight/internal/state"
)

// fakeImmich serves the handful of endpoints the syncer uses.
type fakeImmich struct {
	mu          sync.Mutex
	favorites   []map[string]any
	tagged      []map[string]any            // assets for tag-1 (IMMICH_TAGS)
	byTag       map[string][]map[string]any // assets for frame tags, by tag id
	tags        map[string]string           // tag id -> path
	upserts     [][]string
	renames     []string
	deletedTags []string
	downloads   int
	images      map[string][]byte // real thumbnails by asset id (managed tests)
	version     string            // server version (default 4.0.1)
	filters     []map[string]any  // search filters received, in order
}

var extByMime = map[string]string{"image/jpeg": ".jpg", "image/heic": ".heic", "image/x-canon-cr2": ".cr2", "video/mp4": ".mp4"}

func asset(id, mime, typ string) map[string]any {
	return map[string]any{
		"id": id, "type": typ, "originalMimeType": mime, "originalFileName": id + extByMime[mime],
		"checksum": "sum-" + id, "isFavorite": true, "visibility": "timeline", "fileCreatedAt": time.Now(),
		"exifInfo": map[string]any{"description": "caption " + id},
	}
}

func (f *fakeImmich) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "key" {
			http.Error(w, "nope", 401)
			return
		}
		fmt.Fprint(w, `{"email":"me@x"}`)
	})
	mux.HandleFunc("/api/tags/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/tags/")
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.tags[id]; !ok {
			http.Error(w, `{"message":"Not found or no tag.update access","statusCode":400}`, 400)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			old := f.tags[id]
			parent := ""
			if i := strings.LastIndex(old, "/"); i >= 0 {
				parent = old[:i+1]
			}
			f.tags[id] = parent + body.Name
			f.renames = append(f.renames, id+"->"+f.tags[id])
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": body.Name, "value": f.tags[id]})
		case http.MethodDelete:
			delete(f.tags, id)
			f.deletedTags = append(f.deletedTags, id)
			w.WriteHeader(204)
		default:
			http.Error(w, "method", 405)
		}
	})
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.tags == nil {
			f.tags = map[string]string{"tag-1": "Family/Skylight"}
		}
		if r.Method == http.MethodPut {
			var body struct {
				Tags []string `json:"tags"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.upserts = append(f.upserts, body.Tags)
			var out []map[string]any
			for _, p := range body.Tags {
				id := ""
				for k, v := range f.tags {
					if v == p {
						id = k
					}
				}
				if id == "" {
					id = "tag-" + strings.ToLower(strings.ReplaceAll(p, "/", "-"))
					f.tags[id] = p
				}
				out = append(out, map[string]any{"id": id, "name": p[strings.LastIndex(p, "/")+1:], "value": p})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var out []map[string]any
		for k, v := range f.tags {
			out = append(out, map[string]any{"id": k, "name": v[strings.LastIndex(v, "/")+1:], "value": v})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/api/server/version", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		v := cmp.Or(f.version, "4.0.1")
		f.mu.Unlock()
		var n [3]int
		_, _ = fmt.Sscanf(v, "%d.%d.%d", &n[0], &n[1], &n[2])
		_ = json.NewEncoder(w).Encode(map[string]int{"major": n[0], "minor": n[1], "patch": n[2]})
	})
	mux.HandleFunc("/api/search/metadata", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Like Immich: the structured filter and the deprecated flat
		// fields cannot be mixed, and this fake only speaks the former.
		for _, flat := range []string{"page", "tagIds", "isFavorite", "withDeleted", "personIds"} {
			if _, ok := body[flat]; ok {
				http.Error(w, `{"message":"deprecated field `+flat+`"}`, 400)
				return
			}
		}
		filter, _ := body["filter"].(map[string]any)
		f.mu.Lock()
		f.filters = append(f.filters, filter)
		items := f.favorites
		if tags, ok := filter["tagIds"].(map[string]any); ok {
			// tagIds.any: the union of each tag's assets.
			items = nil
			seen := map[any]bool{}
			anyOf, _ := tags["any"].([]any)
			for _, id := range anyOf {
				members := f.byTag[id.(string)]
				if id == "tag-1" {
					members = f.tagged
				}
				for _, a := range members {
					if !seen[a["id"]] {
						seen[a["id"]] = true
						items = append(items, a)
					}
				}
			}
		}
		f.mu.Unlock()
		if body["cursor"] != nil {
			items = nil
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"assets": map[string]any{"items": items, "nextCursor": nil}})
	})
	mux.HandleFunc("/api/assets/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.downloads++
		f.mu.Unlock()
		parts := strings.Split(r.URL.Path, "/")
		id := parts[3]
		switch {
		case strings.HasSuffix(r.URL.Path, "/video/playback"):
			if id == "notranscoded" {
				http.Error(w, "no playback", 404)
				return
			}
			if id == "broken" {
				http.Error(w, "disk error", 400)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			fmt.Fprint(w, "PLAYBACK-"+id)
		case strings.HasSuffix(r.URL.Path, "/original") && strings.HasPrefix(id, "big"):
			w.Header().Set("Content-Type", "image/jpeg")
			fmt.Fprint(w, strings.Repeat("B", 2000))
		case strings.HasSuffix(r.URL.Path, "/original"):
			if id == "heic" {
				w.Header().Set("Content-Type", "image/heic")
			} else {
				w.Header().Set("Content-Type", "image/jpeg")
			}
			fmt.Fprint(w, "ORIGINAL-"+id)
		default:
			f.mu.Lock()
			img, ok := f.images[id]
			f.mu.Unlock()
			if ok {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(img)
				return
			}
			if r.URL.Query().Get("size") == "fullsize" && id == "nofull" {
				http.Error(w, "not generated", 404)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			fmt.Fprintf(w, "%s-%s", strings.ToUpper(r.URL.Query().Get("size")), id)
		}
	})
	return mux
}

// fakeSkylight emulates login, frames, presigned upload and delete.
type fakeSkylight struct {
	mu          sync.Mutex
	logins      int
	refresh     int
	uploads     map[int]string // message id -> body
	uploadFrame map[int]string // message id -> frame
	deleted     []int
	deletedFrom map[string][]int
	captions    []string
	nextID      int
	expireIn    int
	revoked     string // bearer token that should be rejected
	kitchenName string // overrides frame 111 name
	s3Fail      bool   // presigned PUT fails after the message was created
}

func (f *fakeSkylight) handler(t *testing.T, self func() string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/session/new", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "skylightcloud_session", Value: "anon", Path: "/"})
		fmt.Fprint(w, `<html><meta name="csrf-token" content="CSRF123"><form><input name="authenticity_token" value="CSRF123"></form></html>`)
	})
	mux.HandleFunc("/auth/session", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("authenticity_token") != "CSRF123" || r.Form.Get("password") != "pw" {
			http.Error(w, "bad", 422)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "skylightcloud_session", Value: "authed", Path: "/"})
		w.Header().Set("Location", "/oauth/authorize")
		w.WriteHeader(302)
	})
	mux.HandleFunc("/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("skylightcloud_session")
		if err != nil || c.Value != "authed" || r.URL.Query().Get("client_id") != "skylight-mobile" {
			http.Error(w, "not logged in", 401)
			return
		}
		w.Header().Set("Location", "https://ourskylight.com/welcome?code=CODE1")
		w.WriteHeader(302)
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "CODE1" {
				http.Error(w, "bad code", 400)
				return
			}
			f.logins++
		case "refresh_token":
			// Refresh tokens are single-use.
			if r.Form.Get("refresh_token") != fmt.Sprintf("R%d", f.logins+f.refresh) {
				http.Error(w, "bad refresh", 400)
				return
			}
			f.refresh++
		}
		exp := f.expireIn
		if exp == 0 {
			exp = 3600
		}
		fmt.Fprintf(w, `{"access_token":"A%d","refresh_token":"R%d","expires_in":%d,"token_type":"Bearer"}`, f.logins+f.refresh, f.logins+f.refresh, exp)
	})
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		revoked := f.revoked
		f.mu.Unlock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !strings.HasPrefix(tok, "A") || (revoked != "" && tok == revoked) {
			http.Error(w, `{"errors":["Invalid token"]}`, 401)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/frames", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		f.mu.Lock()
		k := f.kitchenName
		f.mu.Unlock()
		if k == "" {
			k = "Kitchen"
		}
		fmt.Fprintf(w, `{"data":[{"id":"111","attributes":{"name":%q}},{"id":"222","attributes":{"name":"Office"}}]}`, k)
	})
	mux.HandleFunc("/api/upload_url", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var body struct {
			Ext      string   `json:"ext"`
			FrameIDs []string `json:"frame_ids"`
			Caption  string   `json:"caption"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if (body.Ext != "jpg" && body.Ext != "mp4" && body.Ext != "mov") || len(body.FrameIDs) != 1 || (body.FrameIDs[0] != "111" && body.FrameIDs[0] != "222") {
			t.Errorf("bad upload_url body: %+v", body)
		}
		f.mu.Lock()
		f.nextID++
		id := f.nextID
		f.captions = append(f.captions, body.Caption)
		if f.uploadFrame == nil {
			f.uploadFrame = map[int]string{}
		}
		f.uploadFrame[id] = body.FrameIDs[0]
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"url": self() + "/s3/" + fmt.Sprint(id), "message_ids": []int{id}, "frame_names": []string{"Kitchen"},
		}})
	})
	mux.HandleFunc("/s3/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "method", 405)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var id int
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/s3/"), "%d", &id)
		f.mu.Lock()
		if f.s3Fail {
			f.mu.Unlock()
			http.Error(w, "boom", 500)
			return
		}
		if f.uploads == nil {
			f.uploads = map[int]string{}
		}
		f.uploads[id] = string(b)
		f.mu.Unlock()
		w.WriteHeader(200)
	})
	for _, frame := range []string{"111", "222"} {
		frame := frame
		mux.HandleFunc("/api/frames/"+frame+"/messages/destroy_multiple", func(w http.ResponseWriter, r *http.Request) {
			if !auth(w, r) || r.Method != http.MethodDelete {
				return
			}
			var body struct {
				IDs []int `json:"message_ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.deleted = append(f.deleted, body.IDs...)
			if f.deletedFrom == nil {
				f.deletedFrom = map[string][]int{}
			}
			f.deletedFrom[frame] = append(f.deletedFrom[frame], body.IDs...)
			f.mu.Unlock()
			w.WriteHeader(204)
		})
	}
	return mux
}

func newSyncer(t *testing.T, cfg *config.Config, st *state.State) (*Syncer, error) {
	t.Helper()
	reg := prometheus.NewRegistry()
	rec, err := metrics.New(reg)
	if err != nil {
		t.Fatal(err)
	}
	return New(context.Background(), Options{
		Config: cfg, State: st, Logger: slog.Default(), Metrics: rec,
		SkylightBaseURL: skyBase + "/api",
	})
}

var skyBase string

func setup(t *testing.T, cfgMut func(*config.Config)) (*fakeImmich, *fakeSkylight, *config.Config, *state.State) {
	t.Helper()
	fi := &fakeImmich{}
	imSrv := httptest.NewServer(fi.handler(t))
	t.Cleanup(imSrv.Close)

	fs := &fakeSkylight{}
	var skySrv *httptest.Server
	skySrv = httptest.NewServer(fs.handler(t, func() string { return skySrv.URL }))
	t.Cleanup(skySrv.Close)
	skylight.SetAuthBaseURL(skySrv.URL)
	skyBase = skySrv.URL

	cfg := &config.Config{
		ImmichURL: imSrv.URL, ImmichAPIKey: "key", Favorites: true,
		ImageSource: config.SourcePreview, SkylightEmail: "e", SkylightPassword: "pw",
		FrameNames: []string{"kitchen"}, UseCaption: true, Interval: time.Hour, FrameTagTemplate: "",
		MaxUploadBytes: 25 << 20,
		StateFile:      filepath.Join(t.TempDir(), "state.db"),
	}
	if cfgMut != nil {
		cfgMut(cfg)
	}
	st, err := state.Open(context.Background(), cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return fi, fs, cfg, st
}

func TestEndToEnd(t *testing.T) {
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.Tags = []string{"Family/Skylight"}
		c.RemoveUnselected = true
	})
	fi.favorites = []map[string]any{asset("a", "image/jpeg", "IMAGE"), asset("vid", "video/mp4", "VIDEO")}
	fi.tagged = []map[string]any{asset("a", "image/jpeg", "IMAGE"), asset("b", "image/heic", "IMAGE")}

	ctx := context.Background()
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := s.frames; len(got) != 1 || got[0] != "111" {
		t.Fatalf("frame resolution = %v", got)
	}
	if err := s.Once(ctx); err != nil {
		t.Fatalf("Once: %v", err)
	}

	// a and b uploaded (video excluded); de-duplicated across favorites/tags.
	if len(fs.uploads) != 2 {
		t.Fatalf("uploads = %v", fs.uploads)
	}
	for _, body := range fs.uploads {
		if !strings.HasPrefix(body, "PREVIEW-") {
			t.Errorf("expected preview rendition, got %q", body)
		}
	}
	if len(fs.captions) != 2 || !strings.HasPrefix(fs.captions[0], "caption ") {
		t.Errorf("captions = %v", fs.captions)
	}
	if n, _ := st.Count(ctx); n != 2 {
		t.Fatalf("tracked = %d", n)
	}
	if fs.logins != 1 {
		t.Errorf("logins = %d, want 1", fs.logins)
	}

	// Second pass: nothing new, nothing re-sent.
	before := fi.downloads
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if fi.downloads != before || len(fs.uploads) != 2 {
		t.Errorf("second pass re-downloaded/re-uploaded")
	}

	// Un-favorite "a" -> it should be deleted from the frame and forgotten.
	fi.mu.Lock()
	fi.favorites = nil
	fi.tagged = []map[string]any{asset("b", "image/heic", "IMAGE")}
	fi.mu.Unlock()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Count(ctx); len(fs.deleted) != 1 || n != 1 {
		t.Errorf("deleted=%v tracked=%d", fs.deleted, n)
	}
	if _, ok, _ := st.Get(ctx, "b"); !ok {
		t.Errorf("b should remain in state")
	}

	// State persisted and reloadable with tokens.
	st.Close()
	st2, err := state.Open(ctx, cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	tk, _ := st2.GetTokens(ctx)
	n2, _ := st2.Count(ctx)
	if tk.RefreshToken != "R1" || n2 != 1 || st2.Fingerprint != st.Fingerprint {
		t.Errorf("persisted state mismatch: tokens=%+v n=%d fp=%s/%s", tk, n2, st2.Fingerprint, st.Fingerprint)
	}
	if rec, _, _ := st2.Get(ctx, "b"); len(rec.Messages["111"]) != 1 {
		t.Errorf("persisted messages mismatch: %+v", rec)
	}
}

func TestTagsMatchAny(t *testing.T) {
	// IMMICH_TAGS promises that any listed tag qualifies a photo.
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.Favorites = false
		c.Tags = []string{"Family/Skylight", "Family/Other"}
	})
	fi.tags = map[string]string{"tag-1": "Family/Skylight", "tag-2": "Family/Other"}
	fi.tagged = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	fi.byTag = map[string][]map[string]any{"tag-2": {asset("b", "image/jpeg", "IMAGE")}}
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.uploads) != 2 {
		t.Errorf("uploads = %v, want a and b", fs.uploads)
	}
	if len(fi.filters) != 1 || mustJSON(t, fi.filters[0]["tagIds"]) != `{"any":["tag-1","tag-2"]}` {
		t.Errorf("search filters = %v", fi.filters)
	}
}

func TestUnsupportedImmichChangesNothing(t *testing.T) {
	// An unsupported server might read the structured filter differently and return
	// the whole library; sync must not upload or delete anything against it.
	fi, fs, cfg, st := setup(t, func(c *config.Config) { c.RemoveUnselected = true })
	fi.favorites = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	ctx := context.Background()
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(ctx); err != nil || len(fs.uploads) != 1 {
		t.Fatalf("baseline: %v uploads=%v", err, fs.uploads)
	}

	fi.mu.Lock()
	fi.version = "3.4.3"
	fi.favorites = []map[string]any{asset("x", "image/jpeg", "IMAGE"), asset("y", "image/jpeg", "IMAGE")}
	fi.mu.Unlock()
	s2, err := newSyncer(t, cfg, st) // fresh client: no cached version
	if err != nil {
		t.Fatal(err)
	}
	searches := len(fi.filters)
	err = s2.Once(ctx)
	if !errors.Is(err, immich.ErrUnsupportedServer) {
		t.Errorf("Once on 3.4.3: %v", err)
	}
	if len(fs.uploads) != 1 || len(fs.deleted) != 0 || len(fi.filters) != searches {
		t.Errorf("changes against 3.4.3: uploads=%v deleted=%v searches=%d", fs.uploads, fs.deleted, len(fi.filters)-searches)
	}
	if n, _ := st.Count(ctx); n != 1 {
		t.Errorf("tracked = %d, want 1", n)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRenditionFallback(t *testing.T) {
	fi, fs, cfg, st := setup(t, func(c *config.Config) { c.ImageSource = config.SourceOriginal })
	fi.favorites = []map[string]any{asset("jpg", "image/jpeg", "IMAGE"), asset("heic", "image/heic", "IMAGE"), asset("nofull", "image/x-canon-cr2", "IMAGE")}

	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, b := range fs.uploads {
		bodies = append(bodies, b)
	}
	joined := strings.Join(bodies, ",")
	for _, want := range []string{"ORIGINAL-jpg", "FULLSIZE-heic", "PREVIEW-nofull"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in %v", want, bodies)
		}
	}
}

func TestTokenRefreshAndReauth(t *testing.T) {
	fi, fs, cfg, st := setup(t, nil)
	fi.favorites = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	fs.expireIn = 30 // < 1 minute safety margin -> immediately considered expired on next use

	ctx := context.Background()
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if fs.logins != 1 || fs.refresh == 0 {
		t.Errorf("expected password login once then refreshes; logins=%d refresh=%d", fs.logins, fs.refresh)
	}

	// Corrupt the refresh token and expire the session: next call must fall
	// back to password login.
	if err := st.SetTokens(ctx, state.Tokens{AccessToken: "", RefreshToken: "BAD"}); err != nil {
		t.Fatal(err)
	}
	s.sky.ExpireForTest()
	fi.favorites = append(fi.favorites, asset("b", "image/jpeg", "IMAGE"))
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if fs.logins != 2 {
		t.Errorf("expected re-login after bad refresh token; logins=%d", fs.logins)
	}
	if len(fs.uploads) != 2 {
		t.Errorf("uploads=%d", len(fs.uploads))
	}
}

// Refresh tokens are single-use: each new one must be stored, or the next
// refresh fails and falls back to a password login.
func TestRotatedRefreshTokenIsStored(t *testing.T) {
	_, fs, cfg, st := setup(t, nil)
	ctx := context.Background()
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.sky.ExpireForTest()
		if _, err := s.sky.Frames(ctx); err != nil { // scheduled refresh
			t.Fatal(err)
		}
		fs.mu.Lock()
		fs.revoked = fmt.Sprintf("A%d", fs.logins+fs.refresh)
		fs.mu.Unlock()
		if _, err := s.sky.Frames(ctx); err != nil { // refresh after a 401
			t.Fatal(err)
		}
	}
	if fs.logins != 1 || fs.refresh != 6 {
		t.Errorf("logins=%d refreshes=%d, want 1 and 6", fs.logins, fs.refresh)
	}
}

func TestSelectFrames(t *testing.T) {
	all := []skylight.Frame{{ID: "1", Name: "A"}, {ID: "2", Name: "B"}}
	if _, err := selectFrames(all, nil, nil); err == nil {
		t.Error("ambiguous frames should error")
	}
	if got, _ := selectFrames(all[:1], nil, nil); len(got) != 1 || got[0] != "1" {
		t.Errorf("single frame auto-select = %v", got)
	}
	if got, _ := selectFrames(all, []string{"2"}, []string{"a"}); len(got) != 2 {
		t.Errorf("ids+names = %v", got)
	}
	if _, err := selectFrames(all, nil, []string{"Nope"}); err == nil {
		t.Error("unknown name should error")
	}
}

func TestReauthOn401(t *testing.T) {
	fi, fs, cfg, st := setup(t, nil)
	fi.favorites = []map[string]any{asset("a", "image/jpeg", "IMAGE")}
	ctx := context.Background()
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	// Revoke the token the client currently holds (issued at login: "A1").
	fs.mu.Lock()
	fs.revoked = "A1"
	fs.mu.Unlock()
	if err := s.Once(ctx); err != nil {
		t.Fatalf("Once after revocation: %v", err)
	}
	if len(fs.uploads) != 1 {
		t.Errorf("expected upload to succeed after re-auth; uploads=%d", len(fs.uploads))
	}
	if fs.refresh == 0 {
		t.Errorf("expected a token refresh after 401")
	}
}

func TestFrameTags(t *testing.T) {
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.Favorites = true
		c.FrameNames = []string{"Kitchen", "Office"}
		c.FrameTagTemplate = "Skylight/{{ .Name }}"
		c.RemoveUnselected = true
	})
	fi.favorites = []map[string]any{asset("fav", "image/jpeg", "IMAGE")}
	fi.byTag = map[string][]map[string]any{
		"tag-skylight-kitchen": {asset("k", "image/jpeg", "IMAGE")},
		"tag-skylight-office":  {asset("o", "image/jpeg", "IMAGE"), asset("fav", "image/jpeg", "IMAGE")},
	}
	ctx := context.Background()
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if len(fi.upserts) != 1 || strings.Join(fi.upserts[0], ",") != "Skylight/Kitchen,Skylight/Office" {
		t.Fatalf("upserts = %v", fi.upserts)
	}
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	// fav -> both frames (favorite); k -> 111 only; o -> 222 only. 4 uploads.
	perFrame := map[string]int{}
	for _, f := range fs.uploadFrame {
		perFrame[f]++
	}
	if perFrame["111"] != 2 || perFrame["222"] != 2 {
		t.Fatalf("uploads per frame = %v", perFrame)
	}
	rec, _, _ := st.Get(ctx, "k")
	if len(rec.Messages) != 1 || len(rec.Messages["111"]) != 1 {
		t.Errorf("k state = %+v", rec)
	}
	rec, _, _ = st.Get(ctx, "fav")
	if len(rec.Messages) != 2 {
		t.Errorf("fav state = %+v", rec)
	}

	// Move k from Kitchen to Office: removed from 111, added to 222; fav untouched.
	fi.mu.Lock()
	fi.byTag["tag-skylight-kitchen"] = nil
	fi.byTag["tag-skylight-office"] = append(fi.byTag["tag-skylight-office"], asset("k", "image/jpeg", "IMAGE"))
	fi.mu.Unlock()
	if err := s.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fs.deletedFrom["111"]) != 1 || len(fs.deletedFrom["222"]) != 0 {
		t.Errorf("deletedFrom = %v", fs.deletedFrom)
	}
	rec, ok, _ := st.Get(ctx, "k")
	if !ok || len(rec.Messages["111"]) != 0 || len(rec.Messages["222"]) != 1 {
		t.Errorf("k after move = %+v", rec)
	}
	if n, _ := st.Count(ctx); n != 3 {
		t.Errorf("tracked = %d", n)
	}
}

func TestTriggerCoalesces(t *testing.T) {
	s := &Syncer{trigger: make(chan struct{}, 1)}
	s.Trigger()
	s.Trigger() // must not block
	select {
	case <-s.trigger:
	default:
		t.Fatal("trigger not queued")
	}
}

func TestFrameTagLifecycle(t *testing.T) {
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.Favorites = false
		c.FrameNames = []string{"Kitchen", "Office"}
		c.FrameTagTemplate = "Skylight/{{ .Name }}"
	})
	ctx := context.Background()
	if _, err := newSyncer(t, cfg, st); err != nil {
		t.Fatal(err)
	}
	ft, _ := st.FrameTags(ctx)
	if len(ft) != 2 || ft["111"].TagValue != "Skylight/Kitchen" {
		t.Fatalf("recorded frame tags = %+v", ft)
	}
	kitchenTag := ft["111"].TagID

	// Restart with no changes: no new upserts, no renames.
	if _, err := newSyncer(t, cfg, st); err != nil {
		t.Fatal(err)
	}
	if len(fi.upserts) != 1 || len(fi.renames) != 0 {
		t.Errorf("idempotent restart: upserts=%v renames=%v", fi.upserts, fi.renames)
	}

	// Frame renamed in Skylight -> tag renamed in place, same ID.
	fs.mu.Lock()
	fs.kitchenName = "Living Room"
	fs.mu.Unlock()
	cfg.FrameNames = []string{"Living Room", "Office"}
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if len(fi.renames) != 1 || fi.tags[kitchenTag] != "Skylight/Living Room" {
		t.Errorf("rename: renames=%v tags=%v", fi.renames, fi.tags)
	}
	if s.frameTags[kitchenTag] != "111" {
		t.Errorf("renamed tag not mapped to frame: %v", s.frameTags)
	}
	if len(fi.upserts) != 1 {
		t.Errorf("rename should not upsert: %v", fi.upserts)
	}

	// Template parent change -> new tag, old left in place with a warning.
	cfg.FrameTagTemplate = "Frames/{{ .Name }}"
	if _, err := newSyncer(t, cfg, st); err != nil {
		t.Fatal(err)
	}
	if _, stillThere := fi.tags[kitchenTag]; !stillThere || len(fi.upserts) != 2 {
		t.Errorf("template change: old tag present=%v upserts=%v", stillThere, fi.upserts)
	}
	ft, _ = st.FrameTags(ctx)
	if ft["111"].TagValue != "Frames/Living Room" {
		t.Errorf("record not updated: %+v", ft["111"])
	}
	officeTag := ft["222"].TagID

	// Office dropped from targets: without prune the tag stays; with prune it goes.
	cfg.FrameNames = []string{"Living Room"}
	if _, err := newSyncer(t, cfg, st); err != nil {
		t.Fatal(err)
	}
	if len(fi.deletedTags) != 0 {
		t.Errorf("deleted without prune: %v", fi.deletedTags)
	}
	cfg.PruneFrameTags = true
	if _, err := newSyncer(t, cfg, st); err != nil {
		t.Fatal(err)
	}
	if len(fi.deletedTags) != 1 || fi.deletedTags[0] != officeTag {
		t.Errorf("prune: deleted=%v want %s", fi.deletedTags, officeTag)
	}
	ft, _ = st.FrameTags(ctx)
	if _, ok := ft["222"]; ok || len(ft) != 1 {
		t.Errorf("pruned record remains: %+v", ft)
	}
}

func TestVideosAndSizeCap(t *testing.T) {
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.IncludeVideo = true
		c.ImageSource = config.SourceOriginal
		c.MaxUploadBytes = 1000
	})
	fi.favorites = []map[string]any{
		asset("vid", "video/quicktime", "VIDEO"),    // -> playback mp4
		asset("notranscoded", "video/mp4", "VIDEO"), // playback 404 -> original
		asset("big", "image/jpeg", "IMAGE"),         // original 2000B > cap -> fullsize
	}
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, b := range fs.uploads {
		bodies = append(bodies, b)
	}
	joined := strings.Join(bodies, ",")
	for _, want := range []string{"PLAYBACK-vid", "ORIGINAL-notranscoded", "FULLSIZE-big"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in %v", want, bodies)
		}
	}
	if strings.Contains(joined, "BBBB") {
		t.Error("oversized original was uploaded")
	}
}

func TestVideosSkippedWhenDisabled(t *testing.T) {
	fi, fs, cfg, st := setup(t, nil) // IncludeVideo false
	fi.favorites = []map[string]any{asset("vid", "video/mp4", "VIDEO"), asset("a", "image/jpeg", "IMAGE")}
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.uploads) != 1 {
		t.Errorf("uploads = %d, want 1 (video skipped)", len(fs.uploads))
	}
}

// A video that exceeds Skylight's limit in every rendition stays too large
// until Immich transcodes it: the pass skips it and still succeeds.
func TestOversizedAssetIsSkippedNotFailed(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	fi, fs, cfg, st := setup(t, func(c *config.Config) {
		c.IncludeVideo = true
		c.MaxUploadBytes = 10
	})
	fi.favorites = []map[string]any{asset("vid", "video/quicktime", "VIDEO")}
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.Once(context.Background()); err != nil {
			t.Fatalf("pass failed: %v", err)
		}
	}
	if len(fs.uploads) != 0 {
		t.Errorf("uploads = %d", len(fs.uploads))
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings in three passes, want 1:\n%s", n, logs.String())
	}
}

// An outage of one rendition is a failure, even when the fallback is too large.
func TestRenditionOutageIsNotOversized(t *testing.T) {
	fi, _, cfg, st := setup(t, func(c *config.Config) {
		c.IncludeVideo = true
		c.MaxUploadBytes = 10
	})
	fi.favorites = []map[string]any{asset("broken", "video/quicktime", "VIDEO")}
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Once(context.Background()); err == nil {
		t.Error("pass with an unreadable rendition succeeded")
	}
}

// Searching a deleted tag returns nothing. With REMOVE_UNSELECTED that must
// not look like "no photo is selected any more".
func TestDeletedTagRemovesNothing(t *testing.T) {
	for _, frameTag := range []bool{false, true} {
		t.Run(fmt.Sprintf("frameTag=%v", frameTag), func(t *testing.T) {
			photos := []map[string]any{asset("a", "image/jpeg", "IMAGE"), asset("b", "image/jpeg", "IMAGE")}
			fi, fs, cfg, st := setup(t, func(c *config.Config) {
				c.Favorites = false
				c.RemoveUnselected = true
				if frameTag {
					c.FrameTagTemplate = "Skylight/{{.Name}}"
				} else {
					c.Tags = []string{"Family/Skylight"}
				}
			})
			tagID := "tag-1"
			if frameTag {
				tagID = "tag-skylight-kitchen"
			}
			fi.byTag = map[string][]map[string]any{tagID: photos}
			fi.tagged = photos
			s, err := newSyncer(t, cfg, st)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Once(context.Background()); err != nil || len(fs.uploads) != 2 {
				t.Fatalf("setup: %v, %d uploads", err, len(fs.uploads))
			}
			path := fi.tags[tagID]
			delete(fi.tags, tagID)
			fi.byTag, fi.tagged = nil, nil
			if err := s.Once(context.Background()); err == nil || len(fs.deleted) != 0 {
				t.Fatalf("deleted tag: err=%v, photos removed from frame=%v", err, fs.deleted)
			}
			// Recreated under a new ID: picked up without a restart.
			fi.tags["tag-new"] = path
			fi.byTag = map[string][]map[string]any{"tag-new": photos[:1]}
			_ = s.Once(context.Background())
			if err := s.Once(context.Background()); err != nil || len(fs.deleted) != 1 {
				t.Errorf("recreated tag: err=%v, removed=%v, want one removal", err, fs.deleted)
			}
		})
	}
}

// Immich's tag cleanup job deletes tags without assets. An unused frame tag
// is simply created again.
func TestEmptyFrameTagIsRecreated(t *testing.T) {
	fi, _, cfg, st := setup(t, func(c *config.Config) {
		c.Favorites = false
		c.RemoveUnselected = true
		c.FrameTagTemplate = "Skylight/{{.Name}}"
	})
	s, err := newSyncer(t, cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	delete(fi.tags, "tag-skylight-kitchen")
	if err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fi.tags["tag-skylight-kitchen"] == "" {
		t.Error("frame tag not recreated")
	}
}

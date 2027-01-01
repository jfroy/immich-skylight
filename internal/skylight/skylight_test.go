package skylight

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type memStore struct{ access, refresh string }

func (m *memStore) Tokens() (string, string, time.Time) { return m.access, m.refresh, time.Time{} }

func (m *memStore) SaveTokens(a, r string, _ time.Time) error {
	m.access, m.refresh = a, r
	return nil
}

// An upload whose request never reached Skylight, or was refused, created
// nothing and may be retried. Anything later has an unknown outcome.
func TestUploadAmbiguity(t *testing.T) {
	for name, tc := range map[string]struct {
		refresh, uploadURL, put int // response status; 0 = drop the connection
		want                    bool
	}{
		"no session":                 {refresh: 503, uploadURL: 200, put: 200, want: false},
		"rejected, then no session":  {refresh: -1, uploadURL: 401, put: 200, want: false},
		"invalid":                    {refresh: 200, uploadURL: 422, put: 200, want: false},
		"upload_url server error":    {refresh: 200, uploadURL: 500, put: 200, want: true},
		"upload_url connection lost": {refresh: 200, uploadURL: 0, put: 200, want: true},
		"storage refused the bytes":  {refresh: 200, uploadURL: 200, put: 500, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			var refreshes, posts atomic.Int32
			reply := func(w http.ResponseWriter, status int, body string) {
				if status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(status)
				fmt.Fprint(w, body)
			}
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/token":
					n, status := refreshes.Add(1), tc.refresh
					if status == -1 { // works once
						status = 503
						if n == 1 {
							status = 200
						}
					}
					reply(w, status, `{"access_token":"A","refresh_token":"R","expires_in":3600}`)
				case "/api/upload_url":
					posts.Add(1)
					reply(w, tc.uploadURL, `{"data":{"url":"`+srv.URL+`/s3","message_ids":[1]}}`)
				case "/s3":
					reply(w, tc.put, "")
				default:
					http.Error(w, "down", 503)
				}
			}))
			defer srv.Close()
			SetAuthBaseURL(srv.URL)
			c, err := New(Options{Email: "e", Password: "p", Fingerprint: "f", Store: &memStore{refresh: "R0"}, BaseURL: srv.URL + "/api"})
			if err != nil {
				t.Fatal(err)
			}
			out := c.UploadEach(context.Background(), []string{"1"}, "jpg", []byte("x"), "")[0]
			if out.Err == nil || out.Ambiguous != tc.want {
				t.Errorf("err=%v ambiguous=%v, want %v", out.Err, out.Ambiguous, tc.want)
			}
			if n := posts.Load(); n > 1 {
				t.Errorf("upload_url posted %d times", n)
			}
		})
	}
}

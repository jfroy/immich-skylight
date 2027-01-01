package server

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
)

// RecommendWebhookMaxBody bounds /webhook/recommend bodies.
const RecommendWebhookMaxBody = 64 << 10

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Triggers that enqueue recommendation work. Tag events are acknowledged
// but ignored: the recommender's own tag writes would otherwise feed back
// into itself, and periodic discovery covers every other change.
var (
	arrivalTriggers = map[string]bool{"AssetCreate": true, "AssetMetadataExtraction": true}
	ignoredTriggers = map[string]bool{"AssetTagged": true, "AssetUntagged": true}
)

// recommendWebhookHandler strictly validates an Immich workflow webhook and
// durably records the arrival before answering 202. Only the asset ID is
// used; the asset is re-read from the configured Immich server, and no URL
// from the payload is ever fetched.
func recommendWebhookHandler(o Options) http.HandlerFunc {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get(WebhookHeader)
		if subtle.ConstantTimeCompare([]byte(got), []byte(o.WebhookSecret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			http.Error(w, "content type must be application/json", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, RecommendWebhookMaxBody))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "reading body", http.StatusBadRequest)
			return
		}
		var p webhookPayload
		dec := json.NewDecoder(bytes.NewReader(body))
		if err := dec.Decode(&p); err != nil || dec.More() {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if !strings.HasPrefix(p.Type, "Asset") || len(p.Type) > 64 {
			http.Error(w, "unsupported event type", http.StatusBadRequest)
			return
		}
		switch {
		case ignoredTriggers[p.Trigger]:
			w.WriteHeader(http.StatusAccepted)
			return
		case !arrivalTriggers[p.Trigger]:
			http.Error(w, "unsupported trigger", http.StatusBadRequest)
			return
		}
		if !uuidRE.MatchString(p.Data.Asset.ID) {
			http.Error(w, "invalid asset id", http.StatusBadRequest)
			return
		}
		if err := o.OnArrival(r.Context(), strings.ToLower(p.Data.Asset.ID)); err != nil {
			if o.IsOverloaded != nil && o.IsOverloaded(err) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "overloaded", http.StatusTooManyRequests)
				return
			}
			log.WarnContext(r.Context(), "recording arrival failed", "err", err)
			http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

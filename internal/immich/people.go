package immich

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Person mirrors PersonResponseDto.
type Person struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	IsHidden bool   `json:"isHidden"`
}

// PeoplePage is one page of GET /api/people.
type PeoplePage struct {
	People      []Person `json:"people"`
	Total       int      `json:"total"`
	HasNextPage bool     `json:"hasNextPage"`
}

// People lists recognized people (1-based page). Requires person.read.
func (c *Client) People(ctx context.Context, page, size int, withHidden bool) (PeoplePage, error) {
	var p PeoplePage
	q := url.Values{}
	q.Set("page", strconv.Itoa(max(page, 1)))
	q.Set("size", strconv.Itoa(min(max(size, 1), 1000)))
	q.Set("withHidden", strconv.FormatBool(withHidden))
	err := c.do(ctx, http.MethodGet, "/api/people?"+q.Encode(), nil, &p)
	return p, err
}

// Person reads one person. Missing or merged-away IDs return ErrNotFound
// (or ErrForbidden/ErrBadRequest depending on the server).
func (c *Client) Person(ctx context.Context, id string) (Person, error) {
	var p Person
	err := c.do(ctx, http.MethodGet, "/api/people/"+url.PathEscape(id), nil, &p)
	return p, err
}

// AssetInfo reads one asset with people and EXIF (GET /api/assets/{id}).
func (c *Client) AssetInfo(ctx context.Context, id string) (Asset, error) {
	var a Asset
	err := c.do(ctx, http.MethodGet, "/api/assets/"+url.PathEscape(id), nil, &a)
	return a, err
}

// Tag reads one tag by ID.
func (c *Client) Tag(ctx context.Context, id string) (Tag, error) {
	var t Tag
	err := c.do(ctx, http.MethodGet, "/api/tags/"+url.PathEscape(id), nil, &t)
	return t, err
}

// ServerVersion mirrors ServerVersionResponseDto.
type ServerVersion struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Patch int `json:"patch"`
}

func (v ServerVersion) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

// AtLeast reports whether v >= major.minor.
func (v ServerVersion) AtLeast(major, minor int) bool {
	return v.Major > major || v.Major == major && v.Minor >= minor
}

// Version reads the server version.
func (c *Client) Version(ctx context.Context) (ServerVersion, error) {
	var v ServerVersion
	err := c.do(ctx, http.MethodGet, "/api/server/version", nil, &v)
	return v, err
}

// Bulk-ID outcome error codes reported by Immich under HTTP 200.
const (
	BulkDuplicate    = "duplicate"
	BulkNoPermission = "no_permission"
	BulkNotFound     = "not_found"
	BulkUnknown      = "unknown"
)

// BulkResult is one per-asset outcome of a bulk membership call.
type BulkResult struct {
	ID      string `json:"id"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// ErrAmbiguous marks a request whose server-side effect is unknown (a
// transport failure or 5xx after the request may have been applied).
// Callers must read membership back rather than assume either outcome.
var ErrAmbiguous = errors.New("immich: request outcome unknown")

// MaxTagBatch bounds one membership call.
const MaxTagBatch = 500

// TagAssets adds (add=true) or removes asset IDs from a tag using
// PUT/DELETE /api/tags/{id}/assets (tag.asset permission). It never touches
// other tags. Per-asset outcomes are returned even when some failed; a
// missing entry for a requested ID is reported as BulkUnknown. Transport
// errors and 5xx are not retried (the call is not idempotent-safe to replay
// blindly without readback) and wrap ErrAmbiguous.
func (c *Client) TagAssets(ctx context.Context, tagID string, ids []string, add bool) (_ []BulkResult, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > MaxTagBatch {
		return nil, fmt.Errorf("immich: tag batch of %d exceeds %d", len(ids), MaxTagBatch)
	}
	method := http.MethodPut
	if !add {
		method = http.MethodDelete
	}
	ctx, span := tracer.Start(ctx, "immich.TagAssets", trace.WithAttributes(
		attribute.String("tag_id", tagID), attribute.Bool("add", add), attribute.Int("count", len(ids))))
	defer func() { recordErr(span, err); span.End() }()

	path := "/api/tags/" + url.PathEscape(tagID) + "/assets"
	body, _ := json.Marshal(map[string]any{"ids": ids})
	resp, err := c.roundTripOnce(ctx, method, path, body)
	if err != nil {
		var apiErr *Error
		if errors.As(err, &apiErr) && apiErr.StatusCode < 500 {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrAmbiguous, err)
	}
	defer drain(resp.Body)
	var got []BulkResult
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(&got); err != nil {
		return nil, fmt.Errorf("%w: decoding %s %s: %w", ErrAmbiguous, method, path, err)
	}
	byID := map[string]BulkResult{}
	for _, r := range got {
		byID[r.ID] = r
	}
	out := make([]BulkResult, 0, len(ids))
	for _, id := range ids {
		r, ok := byID[id]
		if !ok {
			r = BulkResult{ID: id, Error: BulkUnknown}
		}
		out = append(out, r)
	}
	return out, nil
}

// TagMembers returns the IDs of every non-trashed asset carrying tagID.
// Trashed assets are not reported; callers revoke them through metadata
// refresh rather than tag readback. When the server reports each
// asset's tags, membership is checked directly so assets reached only
// through descendant tags are excluded.
func (c *Client) TagMembers(ctx context.Context, tagID string) (map[string]bool, error) {
	out := map[string]bool{}
	cursor := ""
	for {
		p, err := c.SearchPage(ctx, Query{TagIDs: []string{tagID}}, cursor)
		if err != nil {
			return nil, err
		}
		for _, a := range p.Items {
			if a.Tags != nil && indexFunc(a.Tags, func(t Tag) bool { return t.ID == tagID }) < 0 {
				continue
			}
			out[a.ID] = true
		}
		if p.Next == "" {
			return out, nil
		}
		cursor = p.Next
	}
}

// roundTripOnce sends a single JSON request without retries.
func (c *Client) roundTripOnce(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	cc := *c
	cc.maxRetries = 0
	return cc.roundTrip(ctx, method, path, body, "application/json")
}

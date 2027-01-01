// Package immich is a small, dependency-free client for the parts of the
// Immich API this daemon uses: connectivity check, tag lookup and management,
// metadata search, and rendition download.
//
// Requests carry the API key in x-api-key. Transient failures (429, 5xx,
// transport errors) on idempotent calls are retried with exponential backoff
// and jitter, honoring Retry-After. Non-2xx responses surface as *Error with
// the server's message; errors.Is(err, ErrUnauthorized) etc. work through
// wrapping.
package immich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("github.com/jfroy/immich-skylight/internal/immich")

// Sentinel errors matched via errors.Is against *Error.
var (
	ErrUnauthorized = errors.New("immich: unauthorized")
	ErrForbidden    = errors.New("immich: forbidden")
	ErrNotFound     = errors.New("immich: not found")
	// ErrUnsupportedServer is returned before any search on a server older
	// than MinServerVersion.
	ErrUnsupportedServer = errors.New("immich: unsupported server version")
)

// Error is a non-2xx response.
type Error struct {
	Method, Path string
	StatusCode   int
	// Message is Immich's error message when the body was its standard
	// {"message","error","statusCode"} shape, else the (truncated) raw body.
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("immich: %s %s: %d %s", e.Method, e.Path, e.StatusCode, e.Message)
}

// Is maps responses onto the sentinel errors. Immich answers 400, not 404,
// for an entity that does not exist or that the key's user cannot reach; a
// key that lacks a permission gets 403 instead.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrUnauthorized:
		return e.StatusCode == http.StatusUnauthorized
	case ErrForbidden:
		return e.StatusCode == http.StatusForbidden
	case ErrNotFound:
		return e.StatusCode == http.StatusNotFound || e.StatusCode == http.StatusBadRequest && missingEntity(e.Message)
	}
	return false
}

// missingEntity recognizes Immich's messages for an absent or inaccessible
// entity: "Not found or no <permission> access" and "<Entity> not found".
func missingEntity(msg string) bool {
	return strings.HasPrefix(msg, "Not found or no ") || strings.HasSuffix(msg, " not found")
}

// Options configures New.
type Options struct {
	// BaseURL is the server root, e.g. https://photos.example.com.
	BaseURL string
	APIKey  string
	// HTTPClient is used for all requests. Its Transport may add tracing and
	// metrics. If nil, a client with sane timeouts is created.
	HTTPClient *http.Client
	// UserAgent is sent with every request.
	UserAgent string
	// MaxRetries bounds retries of transient failures (default 3).
	MaxRetries int
	// MaxDownloadBytes caps a single rendition download (default 512 MiB).
	MaxDownloadBytes int64
}

// Client talks to one Immich server.
type Client struct {
	base       *url.URL
	apiKey     string
	http       *http.Client
	ua         string
	maxRetries int
	maxBytes   int64
	// searchOK is set once the server is known to support the structured
	// search filter. An unsupported server is re-checked on the next search,
	// so upgrading Immich recovers without a restart.
	searchOK *atomic.Bool
}

// New validates options and returns a client. No network calls are made.
func New(o Options) (*Client, error) {
	if o.APIKey == "" {
		return nil, errors.New("immich: API key is required")
	}
	base, err := url.Parse(strings.TrimRight(o.BaseURL, "/"))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("immich: invalid base URL %q", o.BaseURL)
	}
	hc := o.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Client{
		base:       base,
		apiKey:     o.APIKey,
		http:       hc,
		ua:         cmpOr(o.UserAgent, "immich-skylight"),
		maxRetries: cmpOr(o.MaxRetries, 3),
		maxBytes:   cmpOr(o.MaxDownloadBytes, 512<<20),
		searchOK:   new(atomic.Bool),
	}, nil
}

func cmpOr[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

// Asset is the subset of AssetResponseDto the sync and recommender need.
type Asset struct {
	ID               string  `json:"id"`
	Type             string  `json:"type"` // IMAGE or VIDEO
	OriginalMimeType string  `json:"originalMimeType"`
	OriginalFileName string  `json:"originalFileName"`
	Checksum         string  `json:"checksum"`
	Thumbhash        *string `json:"thumbhash"`
	IsFavorite       bool    `json:"isFavorite"`
	IsTrashed        bool    `json:"isTrashed"`
	IsArchived       bool    `json:"isArchived"`
	IsOffline        bool    `json:"isOffline"`
	// Visibility is timeline, archive, hidden or locked.
	Visibility       string    `json:"visibility"`
	FileCreatedAt    time.Time `json:"fileCreatedAt"`
	LocalDateTime    time.Time `json:"localDateTime"`
	UpdatedAt        time.Time `json:"updatedAt"`
	LivePhotoVideoID *string   `json:"livePhotoVideoId"`
	DuplicateID      *string   `json:"duplicateId"`
	// People is present when requested (withPeople) or on detail reads; nil
	// means the server did not report people, not that none were recognized.
	People   []AssetPerson `json:"people"`
	Stack    *AssetStack   `json:"stack"`
	ExifInfo struct {
		Description      string     `json:"description"`
		DateTimeOriginal *time.Time `json:"dateTimeOriginal"`
		TimeZone         *string    `json:"timeZone"`
		ExifImageWidth   *float64   `json:"exifImageWidth"`
		ExifImageHeight  *float64   `json:"exifImageHeight"`
	} `json:"exifInfo"`
}

// AssetPerson is a recognized person on an asset.
type AssetPerson struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	IsHidden bool   `json:"isHidden"`
}

// AssetStack describes stack membership.
type AssetStack struct {
	ID             string `json:"id"`
	PrimaryAssetID string `json:"primaryAssetId"`
	AssetCount     int    `json:"assetCount"`
}

// Description returns the user-visible caption, if any.
func (a Asset) Description() string { return strings.TrimSpace(a.ExifInfo.Description) }

// Tag mirrors TagResponseDto.
type Tag struct {
	ID       string `json:"id"`
	Name     string `json:"name"`  // leaf
	Value    string `json:"value"` // full path, e.g. "Skylight/Kitchen"
	ParentID string `json:"parentId"`
}

// User is the subset of UserResponseDto used by Me.
type User struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Rendition identifies a downloadable version of an asset.
type Rendition string

const (
	RenditionOriginal Rendition = "original"
	RenditionFullsize Rendition = "fullsize"
	RenditionPreview  Rendition = "preview"
	// RenditionPlayback is Immich's transcoded video (H.264 MP4 by default),
	// falling back to the original when no transcode exists.
	RenditionPlayback Rendition = "playback"
)

// Blob is a downloaded rendition.
type Blob struct {
	Data        []byte
	ContentType string // media type without parameters, e.g. "image/jpeg"
}

// Me returns the user owning the API key; use it as a connectivity check.
func (c *Client) Me(ctx context.Context) (User, error) {
	var u User
	err := c.do(ctx, http.MethodGet, "/api/users/me", nil, &u)
	return u, err
}

// Tags lists all tags visible to the key.
func (c *Client) Tags(ctx context.Context) ([]Tag, error) {
	var tags []Tag
	err := c.do(ctx, http.MethodGet, "/api/tags", nil, &tags)
	return tags, err
}

// ResolveTags maps names or full paths to tag IDs, case-insensitively.
func (c *Client) ResolveTags(ctx context.Context, wanted []string) ([]string, error) {
	if len(wanted) == 0 {
		return nil, nil
	}
	tags, err := c.Tags(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(wanted))
	for _, w := range wanted {
		found := false
		for _, t := range tags {
			if strings.EqualFold(t.Value, w) || strings.EqualFold(t.Name, w) {
				ids = append(ids, t.ID)
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("immich: tag %q not found", w)
		}
	}
	return ids, nil
}

// UpsertTags creates hierarchical tags by path if missing and returns them in
// input order.
func (c *Client) UpsertTags(ctx context.Context, paths []string) ([]Tag, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	ctx, span := tracer.Start(ctx, "immich.UpsertTags", trace.WithAttributes(attribute.StringSlice("paths", paths)))
	defer span.End()
	var got []Tag
	if err := c.do(ctx, http.MethodPut, "/api/tags", map[string]any{"tags": paths}, &got); err != nil {
		return nil, recordErr(span, err)
	}
	out := make([]Tag, 0, len(paths))
	for _, p := range paths {
		i := indexFunc(got, func(t Tag) bool { return strings.EqualFold(t.Value, p) })
		if i < 0 {
			return nil, recordErr(span, fmt.Errorf("immich: upsert did not return tag %q", p))
		}
		out = append(out, got[i])
	}
	return out, nil
}

// RenameTag changes a tag's leaf name; its parent cannot change. PATCH works
// on every supported server; Immich has deprecated PUT for removal in v5.
func (c *Client) RenameTag(ctx context.Context, id, name string) error {
	if strings.Contains(name, "/") {
		return fmt.Errorf("immich: tag name %q must not contain '/'", name)
	}
	ctx, span := tracer.Start(ctx, "immich.RenameTag", trace.WithAttributes(attribute.String("tag_id", id), attribute.String("name", name)))
	defer span.End()
	return recordErr(span, c.do(ctx, http.MethodPatch, "/api/tags/"+url.PathEscape(id), map[string]any{"name": name}, nil))
}

// DeleteTag deletes a tag; Immich unlinks it from its assets. Deleting a tag
// that is already gone is not an error.
func (c *Client) DeleteTag(ctx context.Context, id string) error {
	ctx, span := tracer.Start(ctx, "immich.DeleteTag", trace.WithAttributes(attribute.String("tag_id", id)))
	defer span.End()
	err := c.do(ctx, http.MethodDelete, "/api/tags/"+url.PathEscape(id), nil, nil)
	if errors.Is(err, ErrNotFound) {
		err = nil
	}
	return recordErr(span, err)
}

// Query selects assets for Assets. Zero-valued fields are omitted.
type Query struct {
	IsFavorite bool
	// TagIDs matches assets carrying any of these tags (or their
	// descendants).
	TagIDs []string
	// IncludeVideo keeps VIDEO assets; IMAGE assets are always included.
	IncludeVideo bool

	// PersonIDs matches assets showing any of these people.
	PersonIDs []string
	// Type restricts results server-side ("IMAGE"); results are still
	// validated locally.
	Type string
	// Visibility restricts results server-side (e.g. "timeline").
	Visibility string
	// UpdatedAfter/UpdatedBefore bound the server-side update time
	// (inclusive).
	UpdatedAfter, UpdatedBefore time.Time
	// WithPeople requests recognized people on each asset.
	WithPeople bool
	// Unstacked restricts results to assets outside any stack. Results never
	// carry Asset.Stack, so this is how a search tells stack members apart.
	Unstacked bool
	// Size is the page size (default 1000).
	Size int
}

// MinServerVersion is the oldest Immich server the client searches: 3.2
// introduced the structured search filter, and an older server could ignore
// it and return the whole library.
var MinServerVersion = ServerVersion{Major: 3, Minor: 2}

// body is the MetadataSearchDto for q, in the structured (Immich >= 3.2)
// shape. The deprecated flat fields are never sent: the server rejects
// requests that mix the two.
func (q Query) body(cursor string) map[string]any {
	// Unlike the flat fields, the structured filter includes trashed assets
	// unless asked not to.
	filter := map[string]any{"trashedAt": map[string]any{"eq": nil}}
	if q.IsFavorite {
		filter["isFavorite"] = map[string]any{"eq": true}
	}
	if len(q.TagIDs) > 0 {
		filter["tagIds"] = map[string]any{"any": q.TagIDs}
	}
	if len(q.PersonIDs) > 0 {
		filter["personIds"] = map[string]any{"any": q.PersonIDs}
	}
	if q.Type != "" {
		filter["type"] = map[string]any{"eq": q.Type}
	}
	if q.Visibility != "" {
		filter["visibility"] = map[string]any{"eq": q.Visibility}
	}
	if !q.UpdatedAfter.IsZero() || !q.UpdatedBefore.IsZero() {
		updated := map[string]any{}
		if !q.UpdatedAfter.IsZero() {
			updated["gte"] = q.UpdatedAfter.UTC().Format(time.RFC3339Nano)
		}
		if !q.UpdatedBefore.IsZero() {
			updated["lte"] = q.UpdatedBefore.UTC().Format(time.RFC3339Nano)
		}
		filter["updatedAt"] = updated
	}
	body := map[string]any{"size": cmpOr(q.Size, 1000), "withExif": true, "filter": filter}
	if cursor != "" {
		body["cursor"] = cursor
	}
	if q.WithPeople {
		body["withPeople"] = true
	}
	if q.Unstacked {
		body["withStacked"] = false
	}
	return body
}

// Page is one page of search results.
type Page struct {
	Items []Asset
	// Next is Immich's opaque cursor for the following page; "" at the end.
	Next string
}

// checkSearch fails with ErrUnsupportedServer unless the server supports
// the structured search filter. A supported version is cached.
func (c *Client) checkSearch(ctx context.Context) error {
	if c.searchOK.Load() {
		return nil
	}
	v, err := c.Version(ctx)
	if err != nil {
		return fmt.Errorf("immich: reading server version: %w", err)
	}
	if !v.AtLeast(MinServerVersion.Major, MinServerVersion.Minor) {
		return fmt.Errorf("%w: Immich %s, need >= %d.%d", ErrUnsupportedServer, v, MinServerVersion.Major, MinServerVersion.Minor)
	}
	c.searchOK.Store(true)
	return nil
}

// SearchPage fetches one page of metadata-search results. cursor is "" for
// the first page or a previous Page.Next. Items are returned unfiltered.
func (c *Client) SearchPage(ctx context.Context, q Query, cursor string) (Page, error) {
	if err := c.checkSearch(ctx); err != nil {
		return Page{}, err
	}
	var p struct {
		Assets struct {
			Items      []Asset `json:"items"`
			NextCursor *string `json:"nextCursor"`
		} `json:"assets"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/search/metadata", q.body(cursor), &p); err != nil {
		return Page{}, err
	}
	out := Page{Items: p.Assets.Items}
	if p.Assets.NextCursor != nil {
		out.Next = *p.Assets.NextCursor
	}
	return out, nil
}

// Assets streams every non-trashed asset matching q, newest first, fetching
// pages lazily. Iteration stops at the first error, which is yielded with a
// zero Asset.
func (c *Client) Assets(ctx context.Context, q Query) iter.Seq2[Asset, error] {
	return func(yield func(Asset, error) bool) {
		ctx, span := tracer.Start(ctx, "immich.Assets", trace.WithAttributes(
			attribute.Bool("favorites", q.IsFavorite), attribute.Int("tag_count", len(q.TagIDs))))
		defer span.End()

		cursor, total := "", 0
		for {
			p, err := c.SearchPage(ctx, q, cursor)
			if err != nil {
				yield(Asset{}, recordErr(span, err))
				return
			}
			for _, a := range p.Items {
				if a.IsTrashed || (a.Type == "VIDEO" && !q.IncludeVideo) {
					continue
				}
				total++
				if !yield(a, nil) {
					span.SetAttributes(attribute.Int("yielded", total))
					return
				}
			}
			if p.Next == "" {
				span.SetAttributes(attribute.Int("yielded", total))
				return
			}
			cursor = p.Next
		}
	}
}

// Collect drains an Assets iterator into a slice.
func Collect(seq iter.Seq2[Asset, error]) ([]Asset, error) {
	var out []Asset
	for a, err := range seq {
		if err != nil {
			return out, err
		}
		out = append(out, a)
	}
	return out, nil
}

// ErrTooLarge is returned by Download when a rendition exceeds MaxDownloadBytes
// (or the per-call limit). Callers can errors.Is against it to fall through
// to a smaller rendition.
var ErrTooLarge = errors.New("immich: rendition exceeds size limit")

// Download fetches a rendition. Images other than the original are served
// from /thumbnail?size=...; Immich may redirect fullsize to the original.
// limit, if > 0, caps this download below MaxDownloadBytes.
func (c *Client) Download(ctx context.Context, id string, r Rendition, limit int64) (_ *Blob, err error) {
	ctx, span := tracer.Start(ctx, "immich.Download", trace.WithAttributes(
		attribute.String("asset_id", id), attribute.String("rendition", string(r))))
	defer func() { recordErr(span, err); span.End() }()

	maxBytes := c.maxBytes
	if limit > 0 && limit < maxBytes {
		maxBytes = limit
	}
	base := "/api/assets/" + url.PathEscape(id)
	var path string
	switch r {
	case RenditionOriginal:
		path = base + "/original"
	case RenditionPlayback:
		path = base + "/video/playback"
	default:
		path = base + "/thumbnail?size=" + url.QueryEscape(string(r))
	}
	resp, err := c.roundTrip(ctx, http.MethodGet, path, nil, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	defer drain(resp.Body)

	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: asset %s rendition %s is %d bytes, limit %d", ErrTooLarge, id, r, resp.ContentLength, maxBytes)
	}
	data, err := io.ReadAll(http.MaxBytesReader(nil, resp.Body, maxBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, fmt.Errorf("%w: asset %s rendition %s exceeds %d bytes", ErrTooLarge, id, r, maxBytes)
		}
		return nil, fmt.Errorf("immich: reading %s: %w", path, err)
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	span.SetAttributes(attribute.Int("bytes", len(data)), attribute.String("content_type", ct))
	return &Blob{Data: data, ContentType: ct}, nil
}

// do performs a JSON request and decodes a JSON response into out (if non-nil).
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return fmt.Errorf("immich: encoding %s %s: %w", method, path, err)
		}
	}
	resp, err := c.roundTrip(ctx, method, path, body, "application/json")
	if err != nil {
		return err
	}
	defer drain(resp.Body)
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("immich: decoding %s %s: %w", method, path, err)
	}
	return nil
}

// roundTrip sends one request with retries and returns a 2xx response whose
// body the caller must close. Non-2xx responses become *Error.
func (c *Client) roundTrip(ctx context.Context, method, path string, body []byte, accept string) (*http.Response, error) {
	u := c.base.JoinPath()
	u.Path, u.RawQuery = splitPath(path)
	u.Path = c.base.Path + u.Path

	var lastErr error
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", c.apiKey)
		req.Header.Set("Accept", accept)
		req.Header.Set("User-Agent", c.ua)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.http.Do(req)
		var delay time.Duration
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("immich: %s %s: %w", method, path, err)
		case resp.StatusCode/100 == 2:
			return resp, nil
		default:
			apiErr := newError(method, path, resp)
			drain(resp.Body)
			if !retryable(resp.StatusCode) || attempt >= c.maxRetries {
				return nil, apiErr
			}
			lastErr = apiErr
			delay = retryAfter(resp)
		}
		if attempt >= c.maxRetries {
			return nil, lastErr
		}
		if delay == 0 {
			delay = backoff(attempt)
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), lastErr)
		case <-time.After(delay):
		}
	}
}

func newError(method, path string, resp *http.Response) *Error {
	e := &Error{Method: method, Path: path, StatusCode: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	var body struct {
		Message any `json:"message"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Message != nil {
		switch m := body.Message.(type) {
		case string:
			e.Message = m
		case []any:
			parts := make([]string, 0, len(m))
			for _, p := range m {
				parts = append(parts, fmt.Sprint(p))
			}
			e.Message = strings.Join(parts, "; ")
		}
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(raw))
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
	}
	return e
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}

func retryAfter(resp *http.Response) time.Duration {
	v := resp.Header.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return min(time.Duration(secs)*time.Second, 30*time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), 30*time.Second)
	}
	return 0
}

// backoff returns 250ms·2^attempt with ±25% jitter, capped at 10s.
func backoff(attempt int) time.Duration {
	d := min(250*time.Millisecond<<attempt, 10*time.Second)
	jitter := time.Duration(rand.Int64N(int64(d)/2)) - d/4
	return d + jitter
}

func splitPath(p string) (path, query string) {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i], p[i+1:]
	}
	return p, ""
}

func drain(rc io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64<<10))
	_ = rc.Close()
}

func indexFunc[S ~[]E, E any](s S, f func(E) bool) int {
	for i := range s {
		if f(s[i]) {
			return i
		}
	}
	return -1
}

func recordErr(span trace.Span, err error) error {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

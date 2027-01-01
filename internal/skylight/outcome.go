package skylight

import (
	"context"
	"errors"
	"fmt"

	"github.com/sebrandon1/go-skylight/lib"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// FrameOutcome is the result of uploading to one frame.
type FrameOutcome struct {
	FrameID    string
	MessageIDs []int
	Err        error
	// Ambiguous is true when the remote side may have accepted the upload
	// even though an error was returned (see Ambiguous).
	Ambiguous bool
}

// UploadEach uploads to each frame and reports every frame's outcome
// separately, classifying failures by whether remote acceptance is known.
func (c *Client) UploadEach(ctx context.Context, frameIDs []string, ext string, data []byte, caption string) []FrameOutcome {
	ctx, span := tracer.Start(ctx, "skylight.UploadEach", trace.WithAttributes(
		attribute.String("ext", ext), attribute.Int("bytes", len(data)), attribute.StringSlice("frame_ids", frameIDs)))
	defer span.End()
	out := make([]FrameOutcome, 0, len(frameIDs))
	for _, fid := range frameIDs {
		var res *lib.PhotoUploadResponse
		err := c.withAuthRetry(ctx, func(lc *lib.Client) error {
			var err error
			res, err = lc.UploadPhoto(ctx, fid, ext, data, caption)
			return err
		})
		if err != nil {
			recordErr(span, err)
			out = append(out, FrameOutcome{FrameID: fid, Err: fmt.Errorf("frame %s: %w", fid, err), Ambiguous: Ambiguous(err)})
			continue
		}
		out = append(out, FrameOutcome{FrameID: fid, MessageIDs: res.MessageIDs})
	}
	return out
}

// Ambiguous reports whether a failed upload may nevertheless have created a
// message on the frame.
//
// Audit of go-skylight v0.2.14: UploadPhoto first POSTs /upload_url, which
// creates the message. The library retries that request only after a 429 and
// replays it once after a 401 and a token refresh; withAuthRetry may replay it
// once more after a 401. It then PUTs the bytes to a presigned URL (not
// retried). A definite rejection of the first request (4xx, including 401 and
// 429 after retries), or no session to send it with, created nothing.
// Everything else — transport errors, 5xx, cancellation, or
// any failure of the byte upload after the message was created — has an
// unknown remote outcome and must not be blindly replayed.
func Ambiguous(err error) bool {
	if err == nil {
		return false
	}
	var sess *sessionError
	var auth *lib.AuthError
	var val *lib.ValidationError
	var nf *lib.NotFoundError
	var rl *lib.RateLimitError
	var he *lib.HTTPError
	switch {
	case errors.As(err, &sess), errors.As(err, &auth), errors.As(err, &val), errors.As(err, &nf), errors.As(err, &rl):
		return false
	case errors.As(err, &he):
		return he.StatusCode >= 500
	}
	return true
}

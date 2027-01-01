// Package media prepares the sanitized image rendition shared by the
// recommender and the sync engine. The same bytes that receive safety
// clearance are the bytes sync uploads: Prepare is deterministic for a given
// source and Options, strips all metadata by re-encoding decoded pixels, and
// reports a digest that sync compares with the approved digest before any
// upload.
//
// Decoding is bounded: the header is inspected first and images whose pixel
// count exceeds Options.MaxPixels are rejected before full decode.
package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png" // registered decoder
	"math"
	"math/bits"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // registered decoder
)

// PreprocessVersion identifies the preparation algorithm. Any change to
// decoding, orientation, resampling or encoding must bump it: it is part of
// every analysis cache key.
const PreprocessVersion = "prep-v1"

// Options bound and parameterize preparation.
type Options struct {
	// MaxEdge bounds the long edge of the upload rendition.
	MaxEdge int
	// MaxPixels bounds decoded source pixels (decompression-bomb guard).
	MaxPixels int64
	// MaxBytes bounds the encoded source size.
	MaxBytes int64
	// MinEdge rejects sources whose short edge is smaller.
	MinEdge int
	// Quality is the JPEG quality of the rendition (default 90).
	Quality int
}

// Errors.
var (
	ErrTooLarge    = errors.New("media: image exceeds size bounds")
	ErrTooSmall    = errors.New("media: image is below the minimum dimensions")
	ErrUnsupported = errors.New("media: unsupported or undecodable image")
	ErrCoverage    = errors.New("media: required views exceed the configured maximum")
)

// Rendition is the sanitized upload image.
type Rendition struct {
	JPEG          []byte
	Digest        string // sha256 hex of JPEG
	Width, Height int
	img           *image.RGBA
	// SourceWidth/SourceHeight are the oriented source dimensions.
	SourceWidth, SourceHeight int
}

// MemoryBytes is the storage retained for this prepared rendition. Temporary
// decode/resize buffers and analyzer views need separate worker headroom.
func (r *Rendition) MemoryBytes() int64 {
	return int64(cap(r.JPEG)) + int64(cap(r.img.Pix))
}

// Prepare decodes src, applies EXIF orientation, bounds and resizes it, and
// re-encodes it as a metadata-free JPEG.
func Prepare(src []byte, o Options) (*Rendition, error) {
	if o.Quality == 0 {
		o.Quality = 90
	}
	if o.MaxBytes > 0 && int64(len(src)) > o.MaxBytes {
		return nil, fmt.Errorf("%w: %d bytes", ErrTooLarge, len(src))
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, ErrUnsupported
	}
	if o.MaxPixels > 0 && int64(cfg.Width)*int64(cfg.Height) > o.MaxPixels {
		return nil, fmt.Errorf("%w: %dx%d", ErrTooLarge, cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	orientation := 1
	if format == "jpeg" {
		orientation = jpegOrientation(src)
	}
	oriented := orient(toRGBA(img), orientation)
	sw, sh := oriented.Bounds().Dx(), oriented.Bounds().Dy()
	if o.MinEdge > 0 && min(sw, sh) < o.MinEdge {
		return nil, fmt.Errorf("%w: %dx%d", ErrTooSmall, sw, sh)
	}
	out := oriented
	if o.MaxEdge > 0 && max(sw, sh) > o.MaxEdge {
		out = resize(oriented, o.MaxEdge)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: o.Quality}); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(buf.Bytes())
	return &Rendition{
		JPEG: buf.Bytes(), Digest: hex.EncodeToString(sum[:]),
		Width: out.Bounds().Dx(), Height: out.Bounds().Dy(), img: out,
		SourceWidth: sw, SourceHeight: sh,
	}, nil
}

// toRGBA converts any image to RGBA, compositing transparency over white.
func toRGBA(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

func resize(src *image.RGBA, maxEdge int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	var nw, nh int
	if w >= h {
		nw, nh = maxEdge, max(1, int(math.Round(float64(h)*float64(maxEdge)/float64(w))))
	} else {
		nh, nw = maxEdge, max(1, int(math.Round(float64(w)*float64(maxEdge)/float64(h))))
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst
}

// orient applies an EXIF orientation (1..8) transform.
func orient(src *image.RGBA, o int) *image.RGBA {
	if o < 2 || o > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			i, j := src.PixOffset(x, y), dst.PixOffset(dx, dy)
			copy(dst.Pix[j:j+4], src.Pix[i:i+4])
		}
	}
	return dst
}

// jpegOrientation extracts the EXIF orientation tag from a JPEG, returning 1
// when absent or malformed.
func jpegOrientation(b []byte) int {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 1
	}
	i := 2
	for i+4 <= len(b) {
		if b[i] != 0xFF {
			return 1
		}
		marker := b[i+1]
		if marker == 0xDA || marker == 0xD9 { // start of scan / end
			return 1
		}
		size := int(b[i+2])<<8 | int(b[i+3])
		if size < 2 || i+2+size > len(b) {
			return 1
		}
		seg := b[i+4 : i+2+size]
		if marker == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return tiffOrientation(seg[6:])
		}
		i += 2 + size
	}
	return 1
}

func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var u16 func([]byte) int
	var u32 func([]byte) int
	switch string(t[:2]) {
	case "II":
		u16 = func(p []byte) int { return int(p[0]) | int(p[1])<<8 }
		u32 = func(p []byte) int { return int(p[0]) | int(p[1])<<8 | int(p[2])<<16 | int(p[3])<<24 }
	case "MM":
		u16 = func(p []byte) int { return int(p[1]) | int(p[0])<<8 }
		u32 = func(p []byte) int { return int(p[3]) | int(p[2])<<8 | int(p[1])<<16 | int(p[0])<<24 }
	default:
		return 1
	}
	off := u32(t[4:8])
	if off < 8 || off+2 > len(t) {
		return 1
	}
	n := u16(t[off:])
	for k := 0; k < n; k++ {
		e := off + 2 + 12*k
		if e+12 > len(t) {
			return 1
		}
		if u16(t[e:]) == 0x0112 {
			v := u16(t[e+8:])
			if v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// View is one image view sent to an analyzer.
type View struct {
	Kind   string  `json:"kind"` // whole|tile
	X      int     `json:"x"`    // region in rendition pixels
	Y      int     `json:"y"`
	W      int     `json:"w"`
	H      int     `json:"h"`
	Scale  float64 `json:"scale"` // view pixels per rendition pixel
	JPEG   []byte  `json:"-"`
	Digest string  `json:"digest"`
}

// Coverage summarizes which rendition pixels the views examine at native
// or better resolution.
type Coverage struct {
	Views    int  `json:"views"`
	Complete bool `json:"complete"` // every rendition pixel covered at scale >= 1
	Tiles    int  `json:"tiles"`
}

// Views returns a whole-image context view bounded by maxEdge plus, when
// the rendition is larger, overlapping native-resolution tiles covering it
// entirely. ErrCoverage is returned when more than maxViews would be needed;
// callers must hold rather than analyze a downsampled image alone.
func (r *Rendition) Views(maxEdge, maxViews int) ([]View, Coverage, error) {
	w, h := r.Width, r.Height
	whole := r.img
	scale := 1.0
	if max(w, h) > maxEdge {
		whole = resize(r.img, maxEdge)
		scale = float64(whole.Bounds().Dx()) / float64(w)
	}
	views := []View{encodeView("whole", 0, 0, w, h, scale, whole)}
	cov := Coverage{Views: 1, Complete: scale >= 1}
	if scale >= 1 {
		return views, cov, nil
	}
	overlap := maxEdge / 10
	step := maxEdge - overlap
	xs, ys := tileStarts(w, maxEdge, step), tileStarts(h, maxEdge, step)
	if 1+len(xs)*len(ys) > maxViews {
		return nil, cov, fmt.Errorf("%w: %d tiles needed for %dx%d at %d px, max views %d", ErrCoverage, len(xs)*len(ys), w, h, maxEdge, maxViews)
	}
	for _, y := range ys {
		for _, x := range xs {
			tw, th := min(maxEdge, w-x), min(maxEdge, h-y)
			sub := image.NewRGBA(image.Rect(0, 0, tw, th))
			draw.Draw(sub, sub.Bounds(), r.img, image.Pt(x, y), draw.Src)
			views = append(views, encodeView("tile", x, y, tw, th, 1, sub))
		}
	}
	cov.Views, cov.Tiles, cov.Complete = len(views), len(views)-1, true
	return views, cov, nil
}

func tileStarts(total, size, step int) []int {
	if total <= size {
		return []int{0}
	}
	var out []int
	for x := 0; ; x += step {
		if x+size >= total {
			out = append(out, total-size)
			return out
		}
		out = append(out, x)
	}
}

func encodeView(kind string, x, y, w, h int, scale float64, img *image.RGBA) View {
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	sum := sha256.Sum256(buf.Bytes())
	return View{Kind: kind, X: x, Y: y, W: w, H: h, Scale: scale, JPEG: buf.Bytes(), Digest: hex.EncodeToString(sum[:])}
}

// Diagnostics are inexpensive whole-image measurements. They corroborate
// model observations; they never approve safety and never reject by
// themselves (night scenes and bokeh are legitimate).
type Diagnostics struct {
	MeanLuma      float64 `json:"mean_luma"`      // 0..1
	DarkClipped   float64 `json:"dark_clipped"`   // fraction of pixels < 2%
	BrightClipped float64 `json:"bright_clipped"` // fraction of pixels > 98%
	Sharpness     float64 `json:"sharpness"`      // Laplacian variance on a 256px view
}

// Diagnose measures exposure and sharpness.
func (r *Rendition) Diagnose() Diagnostics {
	small := r.img
	if max(r.Width, r.Height) > 256 {
		small = resize(r.img, 256)
	}
	b := small.Bounds()
	w, h := b.Dx(), b.Dy()
	g := make([]float64, w*h)
	var sum float64
	var dark, bright int
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := small.PixOffset(x, y)
			l := (0.2126*float64(small.Pix[i]) + 0.7152*float64(small.Pix[i+1]) + 0.0722*float64(small.Pix[i+2])) / 255
			g[y*w+x] = l
			sum += l
			if l < 0.02 {
				dark++
			}
			if l > 0.98 {
				bright++
			}
		}
	}
	n := float64(w * h)
	var lsum, lsq float64
	var ln int
	for y := 1; y < h-1; y++ {
		for x := 1; x < w-1; x++ {
			v := 4*g[y*w+x] - g[y*w+x-1] - g[y*w+x+1] - g[(y-1)*w+x] - g[(y+1)*w+x]
			lsum += v
			lsq += v * v
			ln++
		}
	}
	d := Diagnostics{MeanLuma: sum / n, DarkClipped: float64(dark) / n, BrightClipped: float64(bright) / n}
	if ln > 0 {
		m := lsum / float64(ln)
		d.Sharpness = lsq/float64(ln) - m*m
	}
	return d
}

// PerceptualHash returns a 64-bit difference hash (hex). Near-duplicates
// have small Hamming distances; a hash match never transfers safety
// clearance between different pixels.
func (r *Rendition) PerceptualHash() string {
	dst := image.NewRGBA(image.Rect(0, 0, 9, 8))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), r.img, r.img.Bounds(), draw.Src, nil)
	var h uint64
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			a, b := dst.PixOffset(x, y), dst.PixOffset(x+1, y)
			la := int(dst.Pix[a])*2126 + int(dst.Pix[a+1])*7152 + int(dst.Pix[a+2])*722
			lb := int(dst.Pix[b])*2126 + int(dst.Pix[b+1])*7152 + int(dst.Pix[b+2])*722
			h <<= 1
			if la > lb {
				h |= 1
			}
		}
	}
	return fmt.Sprintf("%016x", h)
}

// HashDistance returns the Hamming distance between two PerceptualHash
// values, or 64 when either is malformed.
func HashDistance(a, b string) int {
	var x, y uint64
	if _, err := fmt.Sscanf(a, "%x", &x); err != nil || len(a) != 16 {
		return 64
	}
	if _, err := fmt.Sscanf(b, "%x", &y); err != nil || len(b) != 16 {
		return 64
	}
	return bits.OnesCount64(x ^ y)
}

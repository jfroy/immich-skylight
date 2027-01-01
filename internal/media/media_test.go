package media

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// gradient returns a deterministic test image.
func gradient(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x * 255 / max(w-1, 1)), uint8(y * 255 / max(h-1, 1)), uint8((x + y) % 256), 255})
		}
	}
	return img
}

func encodeJPEG(t testing.TB, img image.Image) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// withOrientation inserts a minimal EXIF APP1 segment with an orientation.
func withOrientation(jpg []byte, o byte) []byte {
	tiff := []byte{'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, o, 0, 0, 0, 0, 0, 0}
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := []byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg...)
	out = append(out, payload...)
	return append(out, jpg[2:]...)
}

func TestPrepareDeterministicAndStripped(t *testing.T) {
	src := withOrientation(encodeJPEG(t, gradient(800, 600)), 1)
	o := Options{MaxEdge: 400, MaxPixels: 10_000_000, MinEdge: 10}
	a, err := Prepare(src, o)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Prepare(src, o)
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest != b.Digest || !bytes.Equal(a.JPEG, b.JPEG) {
		t.Fatal("preparation is not deterministic")
	}
	if a.Width != 400 || a.Height != 300 {
		t.Errorf("resized to %dx%d", a.Width, a.Height)
	}
	if bytes.Contains(a.JPEG, []byte("Exif")) {
		t.Error("metadata not stripped")
	}
	// Different pixels give different digests.
	c, _ := Prepare(encodeJPEG(t, gradient(801, 600)), o)
	if c.Digest == a.Digest {
		t.Error("digest collision on different input")
	}
}

func TestPrepareOrientation(t *testing.T) {
	src := encodeJPEG(t, gradient(300, 100))
	r, err := Prepare(withOrientation(src, 6), Options{MaxEdge: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if r.Width != 100 || r.Height != 300 {
		t.Errorf("orientation 6 should rotate to 100x300, got %dx%d", r.Width, r.Height)
	}
	r, _ = Prepare(withOrientation(src, 3), Options{MaxEdge: 1000})
	if r.Width != 300 || r.Height != 100 {
		t.Errorf("orientation 3 keeps dimensions, got %dx%d", r.Width, r.Height)
	}
}

func TestPrepareBounds(t *testing.T) {
	src := encodeJPEG(t, gradient(200, 200))
	if _, err := Prepare(src, Options{MaxPixels: 100 * 100}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("pixel bound: %v", err)
	}
	if _, err := Prepare(src, Options{MaxBytes: 10}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("byte bound: %v", err)
	}
	if _, err := Prepare(src, Options{MinEdge: 500}); !errors.Is(err, ErrTooSmall) {
		t.Errorf("min edge: %v", err)
	}
	if _, err := Prepare([]byte("not an image"), Options{}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("garbage: %v", err)
	}
	// A PNG header claiming a huge canvas is rejected before full decode.
	var pb bytes.Buffer
	_ = png.Encode(&pb, image.NewGray(image.Rect(0, 0, 1, 1)))
	bomb := pb.Bytes()
	bomb[16], bomb[17], bomb[18], bomb[19] = 0, 1, 0, 0 // width 65536
	bomb[20], bomb[21], bomb[22], bomb[23] = 0, 1, 0, 0 // height 65536
	if _, err := Prepare(bomb, Options{MaxPixels: 50_000_000}); err == nil {
		t.Error("decompression bomb accepted")
	}
}

func TestViewsCoverage(t *testing.T) {
	r, err := Prepare(encodeJPEG(t, gradient(2000, 1500)), Options{MaxEdge: 2000})
	if err != nil {
		t.Fatal(err)
	}
	views, cov, err := r.Views(2000, 4)
	if err != nil || len(views) != 1 || !cov.Complete || views[0].Scale != 1 {
		t.Fatalf("native whole view: %v %+v %v", len(views), cov, err)
	}
	views, cov, err = r.Views(1000, 16)
	if err != nil {
		t.Fatal(err)
	}
	if !cov.Complete || cov.Tiles == 0 || views[0].Kind != "whole" || views[0].Scale >= 1 {
		t.Fatalf("tiled coverage: %+v", cov)
	}
	// Tiles cover every rendition pixel at native scale.
	covered := make([]bool, r.Width*r.Height)
	for _, v := range views[1:] {
		if v.Scale != 1 || v.W > 1000 || v.H > 1000 {
			t.Fatalf("tile %+v", v)
		}
		for y := v.Y; y < v.Y+v.H; y++ {
			for x := v.X; x < v.X+v.W; x++ {
				covered[y*r.Width+x] = true
			}
		}
	}
	for i, c := range covered {
		if !c {
			t.Fatalf("pixel %d not covered", i)
		}
	}
	if _, _, err := r.Views(500, 3); !errors.Is(err, ErrCoverage) {
		t.Errorf("insufficient view budget must fail: %v", err)
	}
}

func TestPerceptualHashAndDiagnostics(t *testing.T) {
	a, _ := Prepare(encodeJPEG(t, gradient(640, 480)), Options{})
	b, _ := Prepare(encodeJPEG(t, gradient(641, 481)), Options{})
	inv := image.NewRGBA(image.Rect(0, 0, 640, 480))
	g := gradient(640, 480)
	for i := range g.Pix {
		inv.Pix[i] = 255 - g.Pix[i]
		if i%4 == 3 {
			inv.Pix[i] = 255
		}
	}
	c, _ := Prepare(encodeJPEG(t, inv), Options{})
	if d := HashDistance(a.PerceptualHash(), b.PerceptualHash()); d > 6 {
		t.Errorf("near duplicate distance %d", d)
	}
	if d := HashDistance(a.PerceptualHash(), c.PerceptualHash()); d < 20 {
		t.Errorf("different image distance %d", d)
	}
	if HashDistance("zz", a.PerceptualHash()) != 64 {
		t.Error("malformed hash should be maximally distant")
	}
	d := a.Diagnose()
	if d.MeanLuma <= 0 || d.MeanLuma >= 1 || d.Sharpness < 0 {
		t.Errorf("diagnostics %+v", d)
	}
}

func FuzzPrepare(f *testing.F) {
	f.Add(encodeJPEG(f, gradient(32, 32)))
	f.Add(withOrientation(encodeJPEG(f, gradient(16, 8)), 8))
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x02})
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := Prepare(b, Options{MaxEdge: 64, MaxPixels: 1 << 20, MaxBytes: 1 << 20})
		if err == nil && (r.Width > 64 || r.Height > 64) {
			t.Fatalf("bound violated: %dx%d", r.Width, r.Height)
		}
	})
}

package gui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func makeTestPNG(c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestComparePNGBytes(t *testing.T) {
	a := makeTestPNG(color.RGBA{R: 255, A: 255})
	b := makeTestPNG(color.RGBA{G: 255, A: 255})

	same, err := comparePNGBytes(a, a)
	if err != nil || same != 0 {
		t.Fatalf("expected 0%% diff for identical images, got %.2f (err=%v)", same, err)
	}
	diff, err := comparePNGBytes(a, b)
	if err != nil || diff != 100 {
		t.Fatalf("expected 100%% diff for different images, got %.2f (err=%v)", diff, err)
	}
}

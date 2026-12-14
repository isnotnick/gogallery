package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"sort"
	"testing"

	"github.com/isnotnick/gogallery/internal/store"
)

func TestKindOf(t *testing.T) {
	cases := map[string]string{
		"a.JPG": store.KindImage, "b.webp": store.KindImage, "c.MKV": store.KindVideo,
		"d.mp4": store.KindVideo, "e.txt": "", "noext": "",
	}
	for name, want := range cases {
		if got := KindOf(name); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestRefineOrder(t *testing.T) {
	for _, n := range []int{1, 2, 7, 100} {
		got := refineOrder(n)
		if len(got) != n || got[0] != 0 {
			t.Fatalf("refineOrder(%d) = %v", n, got)
		}
		s := append([]int(nil), got...)
		sort.Ints(s)
		for i, v := range s {
			if v != i {
				t.Fatalf("refineOrder(%d) is not a permutation: %v", n, got)
			}
		}
	}
	if got := refineOrder(8); got[1] != 4 || got[2] != 2 || got[3] != 6 {
		t.Errorf("refineOrder(8) not coarse-to-fine: %v", got)
	}
}

func TestNativePlayable(t *testing.T) {
	cases := []struct {
		m    store.Media
		want bool
	}{
		{store.Media{Name: "a.mp4", VCodec: "h264", PixFmt: "yuv420p", ACodec: "aac"}, true},
		{store.Media{Name: "a.mp4", VCodec: "h264", PixFmt: "yuv420p10le", ACodec: "aac"}, false},
		{store.Media{Name: "a.mp4", VCodec: "hevc", PixFmt: "yuv420p", ACodec: "aac"}, false},
		{store.Media{Name: "a.mp4", VCodec: "h264", PixFmt: "yuv420p", ACodec: "ac3"}, false},
		{store.Media{Name: "a.mkv", VCodec: "h264", PixFmt: "yuv420p", ACodec: "aac"}, false},
		{store.Media{Name: "a.webm", VCodec: "vp9", ACodec: "opus"}, true},
		{store.Media{Name: "a.mov"}, true}, // not probed: let the browser try
		{store.Media{Name: "a.avi"}, false},
	}
	for _, c := range cases {
		if got := NativePlayable(c.m); got != c.want {
			t.Errorf("NativePlayable(%+v) = %v, want %v", c.m, got, c.want)
		}
	}
}

// exifJPEG builds the start of a JPEG whose EXIF block holds an orientation tag.
func exifJPEG(order binary.ByteOrder, orientation uint16) []byte {
	var tiff bytes.Buffer
	if order == binary.LittleEndian {
		tiff.WriteString("II")
	} else {
		tiff.WriteString("MM")
	}
	binary.Write(&tiff, order, uint16(42))
	binary.Write(&tiff, order, uint32(8))
	binary.Write(&tiff, order, uint16(2)) // two entries
	// An unrelated tag first.
	binary.Write(&tiff, order, uint16(0x010F))
	binary.Write(&tiff, order, uint16(2))
	binary.Write(&tiff, order, uint32(4))
	tiff.WriteString("abc\x00")
	binary.Write(&tiff, order, uint16(0x0112))
	binary.Write(&tiff, order, uint16(3))
	binary.Write(&tiff, order, uint32(1))
	binary.Write(&tiff, order, orientation)
	tiff.Write([]byte{0, 0})
	binary.Write(&tiff, order, uint32(0))

	seg := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xD8})
	b.Write([]byte{0xFF, 0xE0, 0x00, 0x04, 0x00, 0x00}) // a dummy APP0
	b.Write([]byte{0xFF, 0xE1})
	binary.Write(&b, binary.BigEndian, uint16(len(seg)+2))
	b.Write(seg)
	b.Write([]byte{0xFF, 0xDA, 0x00, 0x02})
	return b.Bytes()
}

func TestJPEGOrientation(t *testing.T) {
	for _, o := range []uint16{1, 3, 6, 8} {
		for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
			if got := jpegOrientation(exifJPEG(order, o)); got != int(o) {
				t.Errorf("orientation %d (%v): got %d", o, order, got)
			}
		}
	}
	if got := jpegOrientation([]byte("not a jpeg")); got != 1 {
		t.Errorf("non-JPEG: got %d", got)
	}
	if got := jpegOrientation(exifJPEG(binary.BigEndian, 6)[:20]); got != 1 {
		t.Errorf("truncated: got %d", got)
	}
}

func TestOrient(t *testing.T) {
	// A 2x1 image: red then blue.
	src := image.NewRGBA(image.Rect(0, 0, 2, 1))
	red, blue := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 0, 255, 255}
	src.Set(0, 0, red)
	src.Set(1, 0, blue)
	// Orientation 6 means the image must be turned 90° clockwise to display:
	// the result is 1x2 with red on top.
	got := orient(src, 6)
	if b := got.Bounds(); b.Dx() != 1 || b.Dy() != 2 {
		t.Fatalf("bounds %v", b)
	}
	if got.At(0, 0) != red || got.At(0, 1) != blue {
		t.Errorf("orientation 6: got %v / %v", got.At(0, 0), got.At(0, 1))
	}
	got = orient(src, 8)
	if got.At(0, 0) != blue || got.At(0, 1) != red {
		t.Errorf("orientation 8: got %v / %v", got.At(0, 0), got.At(0, 1))
	}
	got = orient(src, 3)
	if got.At(0, 0) != blue || got.At(1, 0) != red {
		t.Errorf("orientation 3: got %v / %v", got.At(0, 0), got.At(1, 0))
	}
}

func TestFit(t *testing.T) {
	cases := [][5]int{{4000, 3000, 400, 400, 300}, {3000, 4000, 400, 300, 400}, {100, 50, 400, 100, 50}}
	for _, c := range cases {
		w, h := fit(c[0], c[1], c[2])
		if w != c[3] || h != c[4] {
			t.Errorf("fit(%d,%d,%d) = %d,%d want %d,%d", c[0], c[1], c[2], w, h, c[3], c[4])
		}
	}
}

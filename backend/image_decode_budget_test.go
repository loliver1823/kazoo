package backend

// Blocker 6 (AUD-004/AUD-019): the decode budget must be substantiated.
// These tests measure what Go's decoders actually allocate (TotalAlloc
// delta around image.Decode) for every memory model decodeCost knows and
// check that the estimate is an upper bound, that an image near the budget
// is accepted and stays under it, that over-budget images are rejected
// before any pixel buffer is allocated, that decodes are concurrency-
// bounded, and that toEmbeddable decodes once.
//
// testdata/webp/*.webp were produced with Pillow 11.3 (Go has no WebP
// encoder): Image.new("RGB",(N,N),(40,90,160)).save(f,"WEBP",lossless=True)
// for lossless-flat-{2048,6000}; an RGB linear gradient saved lossless
// (lossless-gradient-2048) and at quality 50 (lossy-2048); the gradient
// with an alpha channel at quality 50, alpha_quality 100 (lossy-alpha-2048).

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// --- synthetic JPEG -------------------------------------------------------

type jpegSpec struct {
	w, h        int
	sampling    [][2]int // per component (H, V)
	ids         []byte   // component IDs; default 1..n
	progressive bool
	jfif        bool
	adobe       int // APP14 transform, or -1 for no APP14 segment
}

// makeSyntheticJPEG writes a valid flat-grey JPEG of any size, component
// count and sampling. Every block is coded with one-symbol Huffman tables
// (DC difference 0, then EOB for baseline), so the file is tiny while the
// decoder still allocates exactly what a real image of that shape needs.
// Progressive files carry one interleaved DC scan, which Go's decoder
// reconstructs at EOI like any other progressive image.
func makeSyntheticJPEG(s jpegSpec) []byte {
	n := len(s.sampling)
	ids := s.ids
	if ids == nil {
		for i := 1; i <= n; i++ {
			ids = append(ids, byte(i))
		}
	}
	var b bytes.Buffer
	seg := func(marker byte, payload []byte) {
		b.Write([]byte{0xFF, marker})
		binary.Write(&b, binary.BigEndian, uint16(len(payload)+2))
		b.Write(payload)
	}
	b.Write([]byte{0xFF, 0xD8})
	if s.jfif {
		seg(0xE0, []byte{'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1, 0, 1, 0, 0})
	}
	if s.adobe >= 0 {
		seg(0xEE, []byte{'A', 'd', 'o', 'b', 'e', 0, 100, 0, 0, 0, 0, byte(s.adobe)})
	}
	dqt := append([]byte{0x00}, bytes.Repeat([]byte{1}, 64)...)
	seg(0xDB, dqt)
	sof := []byte{8, byte(s.h >> 8), byte(s.h), byte(s.w >> 8), byte(s.w), byte(n)}
	for i, hv := range s.sampling {
		sof = append(sof, ids[i], byte(hv[0]<<4|hv[1]), 0)
	}
	sofMarker := byte(0xC0)
	if s.progressive {
		sofMarker = 0xC2
	}
	seg(sofMarker, sof)
	oneSymbol := func(class byte) []byte {
		t := []byte{class << 4, 1}
		t = append(t, make([]byte, 15)...)
		return append(t, 0x00)
	}
	seg(0xC4, oneSymbol(0))
	if !s.progressive {
		seg(0xC4, oneSymbol(1))
	}
	sos := []byte{byte(n)}
	for i := range n {
		sos = append(sos, ids[i], 0x00)
	}
	if s.progressive {
		sos = append(sos, 0, 0, 0) // DC first scan
	} else {
		sos = append(sos, 0, 63, 0)
	}
	seg(0xDA, sos)

	hmax, vmax := 1, 1
	for _, hv := range s.sampling {
		hmax, vmax = max(hmax, hv[0]), max(vmax, hv[1])
	}
	var blocks int
	if n == 1 {
		blocks = ((s.w + 7) / 8) * ((s.h + 7) / 8)
	} else {
		mcus := ((s.w + 8*hmax - 1) / (8 * hmax)) * ((s.h + 8*vmax - 1) / (8 * vmax))
		for _, hv := range s.sampling {
			blocks += mcus * hv[0] * hv[1]
		}
	}
	bitsPerBlock := 2 // DC code + EOB
	if s.progressive {
		bitsPerBlock = 1
	}
	bits := blocks * bitsPerBlock
	b.Write(make([]byte, bits/8))
	if rem := bits % 8; rem != 0 {
		b.WriteByte(0xFF >> rem) // pad the last byte with 1-bits
	}
	b.Write([]byte{0xFF, 0xD9})
	return b.Bytes()
}

// --- synthetic PNG --------------------------------------------------------

// makeSyntheticPNG streams an all-zero PNG of the given shape without
// allocating the image, including Adam7 pass layout when interlaced.
func makeSyntheticPNG(w, h int, depth, colorType byte, interlace bool) []byte {
	var b bytes.Buffer
	b.Write([]byte("\x89PNG\r\n\x1a\n"))
	chunk := func(typ string, data []byte) {
		binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		c := crc32.NewIEEE()
		c.Write([]byte(typ))
		c.Write(data)
		binary.Write(&b, binary.BigEndian, c.Sum32())
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8], ihdr[9] = depth, colorType
	if interlace {
		ihdr[12] = 1
	}
	chunk("IHDR", ihdr)
	if colorType == 3 {
		chunk("PLTE", []byte{0, 0, 0, 255, 255, 255})
	}
	channels := map[byte]int{0: 1, 2: 3, 3: 1, 4: 2, 6: 4}[colorType]
	bitsPerPixel := channels * int(depth)
	rowBytes := func(pw int) int { return (pw*bitsPerPixel + 7) / 8 }

	var idat bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&idat, zlib.BestSpeed)
	writeRows := func(pw, ph int) {
		if pw == 0 || ph == 0 {
			return
		}
		row := make([]byte, 1+rowBytes(pw))
		for range ph {
			zw.Write(row)
		}
	}
	if !interlace {
		writeRows(w, h)
	} else {
		passes := [7][4]int{{0, 0, 8, 8}, {4, 0, 8, 8}, {0, 4, 4, 8}, {2, 0, 4, 4}, {0, 2, 2, 4}, {1, 0, 2, 2}, {0, 1, 1, 2}}
		for _, p := range passes {
			writeRows((w-p[0]+p[2]-1)/p[2], (h-p[1]+p[3]-1)/p[3])
		}
	}
	zw.Close()
	chunk("IDAT", idat.Bytes())
	chunk("IEND", nil)
	return b.Bytes()
}

func readWebPFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "webp", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// measureAlloc reports the bytes allocated while fn runs.
func measureAlloc(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// rawDecodeAlloc measures Go's decoder itself, bypassing Kazoo's checks.
func rawDecodeAlloc(t *testing.T, data []byte) uint64 {
	t.Helper()
	var decodeErr error
	n := measureAlloc(func() {
		img, _, err := image.Decode(bytes.NewReader(data))
		decodeErr = err
		runtime.KeepAlive(img)
	})
	if decodeErr != nil {
		t.Fatalf("fixture does not decode: %v", decodeErr)
	}
	return n
}

type budgetCase struct {
	name string
	data func(t *testing.T) []byte
}

func budgetCases() []budgetCase {
	jpg := func(s jpegSpec) func(*testing.T) []byte {
		return func(*testing.T) []byte { return makeSyntheticJPEG(s) }
	}
	pngc := func(w, h int, d, ct byte, il bool) func(*testing.T) []byte {
		return func(*testing.T) []byte { return makeSyntheticPNG(w, h, d, ct, il) }
	}
	webp := func(name string) func(*testing.T) []byte {
		return func(t *testing.T) []byte { return readWebPFixture(t, name) }
	}
	s420 := [][2]int{{2, 2}, {1, 1}, {1, 1}}
	s444 := [][2]int{{1, 1}, {1, 1}, {1, 1}}
	s422 := [][2]int{{2, 1}, {1, 1}, {1, 1}}
	s4444 := [][2]int{{1, 1}, {1, 1}, {1, 1}, {1, 1}}
	const W, H = 1601, 1203 // odd sizes exercise MCU padding
	return []budgetCase{
		{"jpeg go-encoder 4:2:0", func(*testing.T) []byte { return makeJPEG(W, H) }},
		{"jpeg go-encoder gray", func(*testing.T) []byte {
			var buf bytes.Buffer
			jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, W, H)), nil)
			return buf.Bytes()
		}},
		{"jpeg baseline 4:4:4 jfif", jpg(jpegSpec{w: W, h: H, sampling: s444, jfif: true, adobe: -1})},
		{"jpeg baseline 4:2:2 jfif", jpg(jpegSpec{w: W, h: H, sampling: s422, jfif: true, adobe: -1})},
		{"jpeg progressive 4:2:0", jpg(jpegSpec{w: W, h: H, sampling: s420, progressive: true, jfif: true, adobe: -1})},
		{"jpeg progressive 4:4:4", jpg(jpegSpec{w: W, h: H, sampling: s444, progressive: true, jfif: true, adobe: -1})},
		{"jpeg progressive gray", jpg(jpegSpec{w: W, h: H, sampling: [][2]int{{1, 1}}, progressive: true, adobe: -1})},
		{"jpeg baseline RGB (Adobe 0)", jpg(jpegSpec{w: W, h: H, sampling: s444, adobe: 0})},
		{"jpeg progressive RGB (ids R,G,B)", jpg(jpegSpec{w: W, h: H, sampling: s444, ids: []byte("RGB"), progressive: true, adobe: -1})},
		{"jpeg baseline CMYK (Adobe 0)", jpg(jpegSpec{w: W, h: H, sampling: s4444, adobe: 0})},
		{"jpeg progressive YCCK (Adobe 2)", jpg(jpegSpec{w: W, h: H, sampling: s4444, progressive: true, adobe: 2})},
		{"png rgba 8-bit", pngc(W, H, 8, 6, false)},
		{"png rgba 16-bit", pngc(W, H, 16, 6, false)},
		{"png rgb 8-bit interlaced", pngc(W, H, 8, 2, true)},
		{"png rgba 16-bit interlaced", pngc(W, H, 16, 6, true)},
		{"png gray 16-bit", pngc(W, H, 16, 0, false)},
		{"png paletted", pngc(W, H, 8, 3, false)},
		{"webp lossless flat (color-index transform)", webp("lossless-flat-2048.webp")},
		{"webp lossless gradient", webp("lossless-gradient-2048.webp")},
		{"webp lossy", webp("lossy-2048.webp")},
		{"webp lossy + alpha (VP8X)", webp("lossy-alpha-2048.webp")},
		{"gif", func(*testing.T) []byte { return makeGIF(W, H) }},
	}
}

// decodeCost is an upper bound on what each decoder memory model really
// allocates.
func TestDecodeCost_UpperBoundsMeasuredDecoderAllocation(t *testing.T) {
	for _, tc := range budgetCases() {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.data(t)
			cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			est, err := decodeCost(data, cfg, format)
			if err != nil {
				t.Fatal(err)
			}
			got := rawDecodeAlloc(t, data)
			t.Logf("%dx%d %s: measured %6.1f MiB, estimate %6.1f MiB (%.2fx)",
				cfg.Width, cfg.Height, format, float64(got)/(1<<20), float64(est)/(1<<20), float64(est)/float64(got))
			if got > uint64(est) {
				t.Fatalf("decoder allocated %d bytes, more than the %d byte estimate", got, est)
			}
		})
	}
}

// Images just under the budget are accepted and decode within it.
func TestDecodeBudget_NearLimitImagesAcceptedAndStayUnderBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("decodes ~250 MiB images")
	}
	cases := map[string][]byte{
		// 33.6 MP progressive 4:2:0: 50.5 M samples + 4 B coefficients each.
		"jpeg progressive 4:2:0 5800x5800": makeSyntheticJPEG(jpegSpec{w: 5800, h: 5800, sampling: [][2]int{{2, 2}, {1, 1}, {1, 1}}, progressive: true, jfif: true, adobe: -1}),
		// 31.4 MP at 8 B/px.
		"png rgba 16-bit 5600x5600": makeSyntheticPNG(5600, 5600, 16, 6, false),
		// 36 MP (the pixel limit) baseline 4:2:0: far under budget.
		"jpeg baseline 4:2:0 6000x6000": makeSyntheticJPEG(jpegSpec{w: 6000, h: 6000, sampling: [][2]int{{2, 2}, {1, 1}, {1, 1}}, jfif: true, adobe: -1}),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var verr error
			got := measureAlloc(func() { _, _, verr = ValidateImageBytes(data) })
			if verr != nil {
				t.Fatalf("rejected: %v", verr)
			}
			t.Logf("ValidateImageBytes allocated %.1f MiB (budget %d MiB)", float64(got)/(1<<20), MaxImageDecodeBytes>>20)
			if got > uint64(MaxImageDecodeBytes) {
				t.Fatalf("allocated %d bytes, over MaxImageDecodeBytes", got)
			}
		})
	}
}

// Over-budget images within the pixel limit are rejected from the header,
// before the decoder allocates anything.
func TestDecodeBudget_OverBudgetRejectedBeforeAllocation(t *testing.T) {
	cases := map[string][]byte{
		"jpeg progressive 4:4:4 6000x6000 (~540 MiB)": makeSyntheticJPEG(jpegSpec{w: 6000, h: 6000, sampling: [][2]int{{1, 1}, {1, 1}, {1, 1}}, progressive: true, jfif: true, adobe: -1}),
		"jpeg progressive CMYK 6000x6000 (~720 MiB)":  makeSyntheticJPEG(jpegSpec{w: 6000, h: 6000, sampling: [][2]int{{1, 1}, {1, 1}, {1, 1}, {1, 1}}, progressive: true, adobe: 0}),
		"png rgba 16-bit interlaced 6000x6000":        makeSyntheticPNG(6000, 6000, 16, 6, true),
		"webp lossless 6000x6000":                     readWebPFixture(t, "lossless-flat-6000.webp"),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckImageConfig(cfg); err != nil {
				t.Fatalf("fixture must pass the pixel limit to test the decode budget: %v", err)
			}
			var verr error
			got := measureAlloc(func() { _, _, verr = ValidateImageBytes(data) })
			if verr == nil || !strings.Contains(verr.Error(), "too costly to decode") {
				t.Fatalf("err = %v, want decode-budget rejection", verr)
			}
			if got > 1<<20 {
				t.Fatalf("rejection allocated %d bytes; the check must run before any pixel buffer", got)
			}
		})
	}
}

// At most maxConcurrentDecodes decodes run at once: with all slots held a
// validation waits, and proceeds once one is released.
func TestDecodeSlots_BoundConcurrentDecodes(t *testing.T) {
	for range maxConcurrentDecodes {
		decodeSlots <- struct{}{}
	}
	released := 0
	defer func() {
		for ; released < maxConcurrentDecodes; released++ {
			<-decodeSlots
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, _, err := ValidateImageBytes(makePNG(16, 16))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("decode ran while all %d slots were held (err=%v)", maxConcurrentDecodes, err)
	case <-time.After(200 * time.Millisecond):
	}
	<-decodeSlots
	released++
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("decode did not proceed after a slot was released")
	}
}

// toEmbeddable re-encodes WebP/GIF from the image it already decoded.
func TestToEmbeddable_DecodesOnce(t *testing.T) {
	for name, data := range map[string][]byte{"webp": readWebPFixture(t, "lossy-2048.webp"), "gif": makeGIF(64, 64), "png": makePNG(64, 64)} {
		before := imageDecodes.Load()
		if _, _, err := toEmbeddable(data, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := imageDecodes.Load() - before; n != 1 {
			t.Fatalf("%s: toEmbeddable decoded %d times, want 1", name, n)
		}
	}
}

// End to end, GetImageInfo on a near-limit file allocates the decode plus
// the encoded bytes twice (read buffer, then the 4/3-size data URL built in
// one buffer): at most decodeCost + 3 x size.
func TestGetImageInfo_TotalAllocationBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("encodes a ~25 MiB PNG")
	}
	const side = 2900
	img := image.NewNRGBA(image.Rect(0, 0, side, side))
	rand.New(rand.NewSource(1)).Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	if int64(len(data)) > MaxImageFileBytes {
		t.Fatalf("fixture is %d bytes, over the file limit", len(data))
	}
	p := writeTemp(t, "big.png", data)
	cfg, format, _ := image.DecodeConfig(bytes.NewReader(data))
	est, err := decodeCost(data, cfg, format)
	if err != nil {
		t.Fatal(err)
	}
	img, buf = nil, bytes.Buffer{}

	var info ImageInfo
	got := measureAlloc(func() { info, err = GetImageInfo(p) })
	if err != nil {
		t.Fatal(err)
	}
	bound := uint64(est) + 3*uint64(len(data))
	t.Logf("%.1f MiB file: GetImageInfo allocated %.1f MiB, bound %.1f MiB", float64(len(data))/(1<<20), float64(got)/(1<<20), float64(bound)/(1<<20))
	if got > bound {
		t.Fatalf("allocated %d bytes, over decodeCost + 3 x size = %d", got, bound)
	}
	runtime.KeepAlive(info)
}

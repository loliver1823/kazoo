package backend

// Blocker 4 (AUD-019): downloaded images keep their validated format under a
// matching extension, every MIME type comes from the validated format, and
// HTTP responses must satisfy the Content-Type policy. All tests drive the
// production functions against httptest servers and temp dirs.

import (
	"bytes"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"kazoo/backend/internal/taglib"
)

// imageServer serves body with the given Content-Type. contentType "-"
// suppresses the header entirely (net/http would otherwise sniff one).
// The returned counter records how many requests were served.
func imageServer(t *testing.T, contentType string, body []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if contentType == "-" {
			w.Header()["Content-Type"] = nil
		} else {
			w.Header().Set("Content-Type", contentType)
		}
		w.Write(body)
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestCheckImageContentType_Policy(t *testing.T) {
	accepted := map[string]string{
		"":                                 "",
		"application/octet-stream":         "",
		"binary/octet-stream":              "",
		"image/jpeg":                       "jpeg",
		"image/jpg":                        "jpeg",
		"image/pjpeg":                      "jpeg",
		"IMAGE/PNG; charset=binary":        "png",
		"image/x-png":                      "png",
		"image/webp":                       "webp",
		"image/gif":                        "gif",
		"application/octet-stream; q=0.5":  "",
		"image/jpeg ; name=\"cover.jpg\"":  "jpeg",
		"  image/webp  ":                   "webp",
		"application/OCTET-STREAM":         "",
		"image/gif;charset=utf-8":          "gif",
		"image/png;foo=bar;charset=binary": "png",
	}
	for header, want := range accepted {
		got, err := checkImageContentType(header)
		if err != nil || got != want {
			t.Errorf("%q: got (%q, %v), want (%q, nil)", header, got, err, want)
		}
	}
	for _, header := range []string{
		"text/html", "text/html; charset=utf-8", "text/plain", "application/json",
		"image/svg+xml", "image/tiff", "image/bmp", "image/avif", "image/heic",
		"multipart/form-data; boundary=x", "video/mp4", ";;;", "image/",
	} {
		if got, err := checkImageContentType(header); err == nil {
			t.Errorf("%q: accepted as %q, want rejection", header, got)
		}
	}
}

// Every accepted format is installed byte-for-byte under its own extension,
// whatever extension the caller asked for.
func TestDownloadAndValidateImage_PreservesFormatWithMatchingExtension(t *testing.T) {
	cases := []struct {
		name, contentType, wantExt string
		body                       []byte
	}{
		{"jpeg", "image/jpeg", ".jpg", makeJPEG(32, 32)},
		{"png", "image/png", ".png", makePNG(32, 32)},
		{"webp", "image/webp", ".webp", makeWebP()},
		{"gif", "image/gif", ".gif", makeGIF(8, 8)},
		{"png without Content-Type", "-", ".png", makePNG(16, 16)},
		{"png as octet-stream", "application/octet-stream", ".png", makePNG(16, 16)},
		{"jpeg as image/jpg alias", "image/jpg", ".jpg", makeJPEG(16, 16)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := imageServer(t, tc.contentType, tc.body)
			dir := t.TempDir()
			saved, err := DownloadAndValidateImage(ts.Client(), ts.URL, filepath.Join(dir, "cover.jpg"))
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(dir, "cover"+tc.wantExt); saved != want {
				t.Fatalf("saved to %q, want %q", saved, want)
			}
			got, err := os.ReadFile(saved)
			if err != nil || !bytes.Equal(got, tc.body) {
				t.Fatalf("installed bytes differ from the served image (err=%v)", err)
			}
			if names := dirEntries(t, dir); len(names) != 1 {
				t.Fatalf("directory holds %v, want only %s", names, filepath.Base(saved))
			}
		})
	}
}

// A ".jpeg" request for a JPEG keeps the caller's spelling.
func TestDownloadAndValidateImage_KeepsMatchingJPEGSpelling(t *testing.T) {
	ts, _ := imageServer(t, "image/jpeg", makeJPEG(8, 8))
	want := filepath.Join(t.TempDir(), "cover.jpeg")
	saved, err := DownloadAndValidateImage(ts.Client(), ts.URL, want)
	if err != nil || saved != want {
		t.Fatalf("saved %q, err %v; want %q", saved, err, want)
	}
}

func TestDownloadAndValidateImage_ContentTypePolicyRejections(t *testing.T) {
	cases := []struct {
		name, contentType string
		body              []byte
	}{
		{"html page with a valid JPEG body", "text/html; charset=utf-8", makeJPEG(16, 16)},
		{"json", "application/json", makePNG(16, 16)},
		{"svg", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"declared png, actually jpeg", "image/png", makeJPEG(16, 16)},
		{"declared jpeg, actually webp", "image/jpeg", makeWebP()},
		{"declared gif, actually png", "image/gif", makePNG(16, 16)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := imageServer(t, tc.contentType, tc.body)
			dir := t.TempDir()
			existing := filepath.Join(dir, "cover.jpg")
			if err := os.WriteFile(existing, []byte("keep me"), 0o644); err != nil {
				t.Fatal(err)
			}
			saved, err := DownloadAndValidateImage(ts.Client(), ts.URL, existing)
			if err == nil {
				t.Fatalf("accepted and saved %q", saved)
			}
			if names := dirEntries(t, dir); len(names) != 1 || names[0] != "cover.jpg" {
				t.Fatalf("directory holds %v after a rejected download", names)
			}
			if got, _ := os.ReadFile(existing); string(got) != "keep me" {
				t.Fatal("existing file was modified by a rejected download")
			}
		})
	}
}

func TestReadImageBytes_HTTPContentTypePolicy(t *testing.T) {
	ts, _ := imageServer(t, "text/html", makePNG(8, 8))
	if data, err := ReadImageBytes(ts.URL, MaxImageDownloadBytes); err == nil {
		t.Fatalf("accepted %d bytes served as text/html", len(data))
	}
	mismatch, _ := imageServer(t, "image/webp", makePNG(8, 8))
	if info, err := GetImageInfo(mismatch.URL); err == nil {
		t.Fatalf("GetImageInfo accepted a PNG declared as WebP: %+v", info)
	}
}

func TestCoverClient_DownloadCover_SavesValidatedFormatAndDetectsExisting(t *testing.T) {
	png := makePNG(64, 64)
	ts, hits := imageServer(t, "image/png", png)
	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	req := CoverDownloadRequest{
		CoverURL: ts.URL, TrackName: "Song", ArtistName: "Band",
		OutputDir: dir, FilenameFormat: "title-artist",
	}

	resp, err := client.DownloadCover(req)
	if err != nil || !resp.Success {
		t.Fatalf("DownloadCover: resp=%+v err=%v", resp, err)
	}
	if filepath.Ext(resp.File) != ".png" || filepath.Dir(resp.File) != dir {
		t.Fatalf("saved as %q, want a .png in %s", resp.File, dir)
	}
	if got, _ := os.ReadFile(resp.File); !bytes.Equal(got, png) {
		t.Fatal("saved cover differs from the served PNG")
	}
	if names := dirEntries(t, dir); len(names) != 1 {
		t.Fatalf("directory holds %v, want just the cover", names)
	}

	again, err := client.DownloadCover(req)
	if err != nil || !again.AlreadyExists || again.File != resp.File {
		t.Fatalf("second DownloadCover: resp=%+v err=%v; want AlreadyExists for %s", again, err, resp.File)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("server hit %d times; the existing .png should have short-circuited", n)
	}
}

func TestCoverClient_DownloadCover_RejectsNonImageResponse(t *testing.T) {
	ts, _ := imageServer(t, "text/html", []byte("<html>rate limited</html>"))
	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	resp, err := client.DownloadCover(CoverDownloadRequest{CoverURL: ts.URL, TrackName: "Song", ArtistName: "Band", OutputDir: dir})
	if err == nil || resp.Success {
		t.Fatalf("resp=%+v err=%v; want failure", resp, err)
	}
	if names := dirEntries(t, dir); len(names) != 0 {
		t.Fatalf("files written for a rejected cover: %v", names)
	}
}

func TestCoverClient_DownloadHeader_SavesValidatedFormat(t *testing.T) {
	webp := makeWebP()
	ts, _ := imageServer(t, "image/webp", webp)
	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()

	resp, err := client.DownloadHeader(HeaderDownloadRequest{HeaderURL: ts.URL, ArtistName: "Band", OutputDir: dir})
	if err != nil || !resp.Success {
		t.Fatalf("DownloadHeader: resp=%+v err=%v", resp, err)
	}
	if want := filepath.Join(dir, "Band", "Band_Header.webp"); resp.File != want {
		t.Fatalf("saved as %q, want %q", resp.File, want)
	}
	if got, _ := os.ReadFile(resp.File); !bytes.Equal(got, webp) {
		t.Fatal("saved header differs from the served WebP")
	}
	again, err := client.DownloadHeader(HeaderDownloadRequest{HeaderURL: ts.URL, ArtistName: "Band", OutputDir: dir})
	if err != nil || !again.AlreadyExists || again.File != resp.File {
		t.Fatalf("second DownloadHeader: resp=%+v err=%v", again, err)
	}
}

func TestCoverClient_DownloadHeader_RejectsTruncatedImage(t *testing.T) {
	full := makeJPEG(300, 100)
	ts, _ := imageServer(t, "image/jpeg", full[:len(full)/2])
	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	resp, err := client.DownloadHeader(HeaderDownloadRequest{HeaderURL: ts.URL, ArtistName: "Band", OutputDir: dir})
	if err == nil || resp.Success {
		t.Fatalf("resp=%+v err=%v; want failure", resp, err)
	}
	if names := dirEntries(t, filepath.Join(dir, "Band")); len(names) != 0 {
		t.Fatalf("files written for a rejected header: %v", names)
	}
}

func TestCoverClient_DownloadAvatarAndGallery_SaveValidatedFormat(t *testing.T) {
	png := makePNG(50, 50)
	ts, _ := imageServer(t, "image/png", png)
	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()

	avatar, err := client.DownloadAvatar(AvatarDownloadRequest{AvatarURL: ts.URL, ArtistName: "Band", OutputDir: dir})
	if err != nil || avatar.File != filepath.Join(dir, "Band", "Band_Avatar.png") {
		t.Fatalf("DownloadAvatar: resp=%+v err=%v", avatar, err)
	}
	gallery, err := client.DownloadGalleryImage(GalleryImageDownloadRequest{ImageURL: ts.URL, ArtistName: "Band", ImageIndex: 2, OutputDir: dir})
	if err != nil || gallery.File != filepath.Join(dir, "Band", "Band_Gallery_3.png") {
		t.Fatalf("DownloadGalleryImage: resp=%+v err=%v", gallery, err)
	}
	for _, p := range []string{avatar.File, gallery.File} {
		if got, _ := os.ReadFile(p); !bytes.Equal(got, png) {
			t.Fatalf("%s differs from the served PNG", p)
		}
	}
}

func TestCoverClient_DownloadCoverToPath_ReturnsFormatPath(t *testing.T) {
	ts, _ := imageServer(t, "image/png", makePNG(20, 20))
	client := &CoverClient{httpClient: ts.Client()}
	dir := t.TempDir()
	saved, err := client.DownloadCoverToPath(ts.URL, filepath.Join(dir, "track.flac.cover.jpg"), false)
	if err != nil || saved != filepath.Join(dir, "track.flac.cover.png") {
		t.Fatalf("saved %q, err %v", saved, err)
	}
}

// GetEmbeddedCover labels embedded and sidecar art with the validated
// format's MIME type, not a JPEG default or the tag's own claim.
func TestGetEmbeddedCover_UsesValidatedFormatMIME(t *testing.T) {
	dir := t.TempDir()
	tagged := audioFixture(t, dir, "eg.mp3")
	// The APIC frame claims image/jpeg; the data is WebP.
	if err := embedCoverMp3Bytes(tagged, makeWebP(), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	got, err := GetEmbeddedCover(tagged)
	if err != nil || !strings.HasPrefix(got, "data:image/webp;base64,") {
		t.Fatalf("embedded WebP served as %.40q (err %v)", got, err)
	}

	sidecarDir := t.TempDir()
	bare := audioFixture(t, sidecarDir, "eg.ogg")
	if err := os.WriteFile(filepath.Join(sidecarDir, "cover.jpg"), makePNG(10, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = GetEmbeddedCover(bare)
	if err != nil || !strings.HasPrefix(got, "data:image/png;base64,") {
		t.Fatalf("PNG sidecar named cover.jpg served as %.40q (err %v)", got, err)
	}
}

func TestArtistImageDataURL_UsesValidatedFormatMIME(t *testing.T) {
	p := writeTemp(t, "artist.jpg", makePNG(12, 12))
	if got := artistImageDataURL(p); !strings.HasPrefix(got, "data:image/png;base64,") {
		t.Fatalf("PNG stored as .jpg served as %.40q", got)
	}
	bad := writeTemp(t, "artist.png", makePNGHeader(12, 12))
	if got := artistImageDataURL(bad); got != "" {
		t.Fatal("served a header-only PNG")
	}
}

func TestReadImageDataURL_ValidatesAndUsesFormatMIME(t *testing.T) {
	if got, err := ReadImageDataURL(writeTemp(t, "c.jpg", makeGIF(4, 4))); err != nil || !strings.HasPrefix(got, "data:image/gif;base64,") {
		t.Fatalf("GIF named .jpg: %.40q, err %v", got, err)
	}
	full := makeJPEG(100, 100)
	if got, err := ReadImageDataURL(writeTemp(t, "t.jpg", full[:len(full)/2])); err == nil || got != "" {
		t.Fatal("served a truncated JPEG")
	}
}

func TestToEmbeddable_EmbeddingFormatPolicy(t *testing.T) {
	jpg, png := makeJPEG(10, 10), makePNG(10, 10)
	if out, mime, err := toEmbeddable(jpg, "jpeg"); err != nil || mime != "image/jpeg" || !bytes.Equal(out, jpg) {
		t.Fatalf("JPEG: mime %q err %v (want unchanged bytes)", mime, err)
	}
	if out, mime, err := toEmbeddable(png, ""); err != nil || mime != "image/png" || !bytes.Equal(out, png) {
		t.Fatalf("PNG: mime %q err %v (want unchanged bytes)", mime, err)
	}
	out, mime, err := toEmbeddable(makeWebP(), "")
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("WebP: mime %q err %v; want transcoded JPEG", mime, err)
	}
	if _, format, err := image.DecodeConfig(bytes.NewReader(out)); err != nil || format != "jpeg" {
		t.Fatalf("WebP transcode produced %q (err %v)", format, err)
	}
	if _, _, err := toEmbeddable(jpg, "png"); err == nil {
		t.Fatal("accepted a JPEG that the server declared as PNG")
	}
}

// writeTagImage applies the same policy: a downloaded WebP cover is
// embedded as JPEG with a JPEG MIME type.
func TestWriteTagImage_TranscodesWebPAndLabelsByFormat(t *testing.T) {
	dir := t.TempDir()
	track := audioFixture(t, dir, "eg.mp3")
	cover := writeTemp(t, "cover.jpg", makeWebP())

	if err := writeTagImage(track, cover); err != nil {
		t.Fatal(err)
	}
	data, err := readEmbeddedImage(track)
	if err != nil {
		t.Fatal(err)
	}
	if _, format, err := image.DecodeConfig(bytes.NewReader(data)); err != nil || format != "jpeg" {
		t.Fatalf("embedded art is %q (err %v), want jpeg", format, err)
	}
	props, err := taglib.ReadProperties(track)
	if err != nil || len(props.Images) == 0 || props.Images[0].MIMEType != "image/jpeg" {
		t.Fatalf("tag MIME = %+v (err %v), want image/jpeg", props.Images, err)
	}
}

package backend

// Cover-art handling for the library: detect folder covers (cover.jpg/folder.jpg),
// embed image bytes into FLAC/MP3 (FFmpeg fallback for the rest), and load an
// image from a local path or URL with its resolution for the editor.

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	_ "image/gif"
	_ "image/png"

	"github.com/bogem/id3v2/v2"
	"github.com/go-flac/flacpicture"
	flac "github.com/go-flac/go-flac"
	_ "golang.org/x/image/webp"
	"golang.org/x/text/unicode/norm"
	"kazoo/backend/internal/taglib"
)

type ImageInfo struct {
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Format  string `json:"format"`
	DataURL string `json:"dataUrl"`
}

var coverFileNames = []string{"cover", "folder", "front", "album", "albumart", "albumartsmall"}
var coverExts = []string{".jpg", ".jpeg", ".png", ".webp"}

// folderCoverPath returns a sidecar cover image in the track's directory, if any.
func folderCoverPath(trackPath string) string {
	dir := filepath.Dir(trackPath)
	for _, name := range coverFileNames {
		for _, ext := range coverExts {
			p := filepath.Join(dir, name+ext)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
			// also try a capitalised first letter (Cover.jpg, Folder.png)
			p2 := filepath.Join(dir, strings.ToUpper(name[:1])+name[1:]+ext)
			if fi, err := os.Stat(p2); err == nil && !fi.IsDir() {
				return p2
			}
		}
	}
	return ""
}

// loadImageBytes reads an image from a local path or http(s) URL. Both paths
// enforce the byte limit (oversized inputs are rejected, not truncated) and
// HTTP responses must pass the Content-Type policy (checkImageContentType).
// It also returns the format an HTTP server declared ("" otherwise), which
// the caller passes on so the decoded format can be checked against it
// (AUD-004/AUD-019). The bytes are not decoded here.
func loadImageBytes(source string) ([]byte, string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, "", fmt.Errorf("no image source")
	}
	return readImageSource(norm.NFC.String(source), MaxImageDownloadBytes)
}

// toEmbeddable returns image bytes suitable for embedding in audio tags plus
// their MIME type. The embedding policy is deliberate (AUD-019): JPEG and PNG
// are kept byte-for-byte; every other accepted format (WebP, GIF) is
// transcoded to JPEG because tag readers support it poorly. ALL formats are
// fully decoded via SafeDecode first, so a header-valid but truncated image
// is rejected, and when declared is non-empty (an HTTP Content-Type) the
// decoded format must match it.
func toEmbeddable(data []byte, declared string) ([]byte, string, error) {
	var transcoded []byte
	_, format, err := withDecodedImage(data, func(img image.Image, format string) error {
		if err := checkDeclaredFormat(declared, format); err != nil {
			return err
		}
		if format == "jpeg" || format == "png" {
			return nil
		}
		// WebP/GIF: encode the image decoded above; no second decode.
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
			return err
		}
		transcoded = buf.Bytes()
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if transcoded != nil {
		return transcoded, "image/jpeg", nil
	}
	return data, ImageFormatMIME(format), nil
}

// GetImageInfo loads an image (path or URL) and returns its resolution, format,
// and a data URL for preview. The bytes are fully decoded (ValidateImageBytes)
// before anything is returned, so a header-valid but truncated or corrupt
// image is rejected instead of being sent to the WebView, and the data URL's
// MIME type is the validated format's (AUD-004/AUD-019).
func GetImageInfo(source string) (ImageInfo, error) {
	data, declared, err := loadImageBytes(source)
	if err != nil {
		return ImageInfo{}, err
	}
	cfg, format, err := ValidateImageBytes(data)
	if err != nil {
		return ImageInfo{}, err
	}
	if err := checkDeclaredFormat(declared, format); err != nil {
		return ImageInfo{}, err
	}
	return ImageInfo{
		Width:   cfg.Width,
		Height:  cfg.Height,
		Format:  strings.ToUpper(format),
		DataURL: imageDataURL(format, data),
	}, nil
}

// embedCoverBytes writes cover art into a single audio file (merge — other tags
// preserved). FLAC and MP3 are handled natively; other formats via FFmpeg.
func embedCoverBytes(filePath string, imgData []byte, mime string) error {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".flac":
		return embedCoverFlac(filePath, imgData, mime)
	case ".mp3":
		return embedCoverMp3Bytes(filePath, imgData, mime)
	default:
		return embedCoverFFmpeg(filePath, imgData, mime)
	}
}

func embedCoverFlac(filePath string, imgData []byte, mime string) (err error) {
	// go-flac panics on some malformed input (a FLAC with no audio frames
	// indexes an empty slice); the library scan reaches this through
	// EmbedFolderCover, so turn that into an error instead of a crash.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("parse FLAC %q: %v", filePath, r)
		}
	}()
	f, err := flac.ParseFile(filePath)
	if err != nil {
		return err
	}
	pic, err := flacpicture.NewFromImageData(flacpicture.PictureTypeFrontCover, "Front cover", imgData, mime)
	if err != nil {
		return err
	}
	picBlock := pic.Marshal()
	var kept []*flac.MetaDataBlock
	for _, b := range f.Meta {
		if b.Type != flac.Picture {
			kept = append(kept, b)
		}
	}
	f.Meta = append(kept, &picBlock)
	return f.Save(filePath)
}

func embedCoverMp3Bytes(filePath string, imgData []byte, mime string) error {
	tag, err := id3v2.Open(filePath, id3v2.Options{Parse: true})
	if err != nil {
		return err
	}
	defer tag.Close()
	tag.DeleteFrames(tag.CommonID("Attached picture"))
	tag.AddAttachedPicture(id3v2.PictureFrame{
		Encoding:    id3v2.EncodingUTF8,
		MimeType:    mime,
		PictureType: id3v2.PTFrontCover,
		Description: "Front cover",
		Picture:     imgData,
	})
	return tag.Save()
}

func embedCoverFFmpeg(filePath string, imgData []byte, mime string) error {
	ffmpeg, err := GetFFmpegPath()
	if err != nil {
		return fmt.Errorf("cover embedding for this format needs FFmpeg: %w", err)
	}
	// FFmpeg's image2 demuxer picks the codec from the extension, so the
	// temp file must be named for the real format (toEmbeddable: JPEG/PNG).
	artExt := ".jpg"
	if mime == "image/png" {
		artExt = ".png"
	}
	tmpImg, err := os.CreateTemp("", "art-*"+artExt)
	if err != nil {
		return err
	}
	tmpImg.Write(imgData)
	tmpImg.Close()
	defer os.Remove(tmpImg.Name())

	ext := filepath.Ext(filePath)
	tmpOut, err := os.CreateTemp("", "out-*"+ext)
	if err != nil {
		return err
	}
	tmpOut.Close()
	defer os.Remove(tmpOut.Name())

	cmd := exec.Command(ffmpeg, "-y", "-i", filePath, "-i", tmpImg.Name(),
		"-map", "0", "-map", "1", "-c", "copy", "-disposition:v", "attached_pic", tmpOut.Name())
	setHideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg embed failed: %s", string(out))
	}
	return replaceFile(tmpOut.Name(), filePath)
}

func replaceFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

// EmbedFolderCover embeds a sidecar folder cover into a file that has no embedded
// art. Returns true if it embedded one.
func EmbedFolderCover(filePath string) (bool, error) {
	existing, err := readEmbeddedImage(filePath)
	if errors.Is(err, taglib.ErrImageTooLarge) || len(existing) > 0 {
		// The file already carries art (even if too large for us to use);
		// never overwrite it.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read embedded art: %w", err)
	}
	cover := folderCoverPath(filePath)
	if cover == "" {
		return false, nil
	}
	data, err := ReadLocalImageBytes(cover, MaxImageFileBytes)
	if err != nil {
		return false, err
	}
	emb, mime, err := toEmbeddable(data, "")
	if err != nil {
		return false, err
	}
	if err := embedCoverBytes(filePath, emb, mime); err != nil {
		return false, err
	}
	coverMu.Lock()
	delete(coverCache, norm.NFC.String(filePath))
	coverMu.Unlock()
	return true, nil
}

// EmbedCoverFromSource embeds an image (local path or URL) into every given track.
func EmbedCoverFromSource(trackIDs []int64, source string) (int, error) {
	if libDB == nil || len(trackIDs) == 0 {
		return 0, nil
	}
	raw, declared, err := loadImageBytes(source)
	if err != nil {
		return 0, err
	}
	emb, mime, err := toEmbeddable(raw, declared)
	if err != nil {
		return 0, err
	}
	args := make([]any, len(trackIDs))
	for i, id := range trackIDs {
		args[i] = id
	}
	rows, err := libDB.Query("SELECT path FROM tracks WHERE id IN ("+inPlaceholders(len(trackIDs))+")", args...)
	if err != nil {
		return 0, err
	}
	var paths []string
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			paths = append(paths, p)
		}
	}
	rows.Close()
	count := 0
	for _, p := range paths {
		if err := embedCoverBytes(p, emb, mime); err == nil {
			coverMu.Lock()
			delete(coverCache, norm.NFC.String(p))
			coverMu.Unlock()
			count++
		}
	}
	return count, nil
}

// readEmbeddedImage returns the first picture embedded in an audio file
// (empty if there is none). It is the only way the backend reads embedded
// art, and it is max-aware end to end (AUD-004/AUD-019):
//   - TagLib parses the file inside a WASM instance whose linear memory is
//     capped at taglib.MaxModuleMemoryBytes, with at most
//     taglib.MaxConcurrentModules instances live, so a hostile picture fails
//     inside the module instead of growing it without bound;
//   - the picture length is compared with MaxImageFileBytes before anything
//     is copied into Go memory (taglib.ErrImageTooLarge otherwise);
//   - host-glue panics come back as errors.
//
// The bytes are NOT validated as an image; callers must still run
// ValidateImageBytes / SafeDecode before serving or persisting them.
func readEmbeddedImage(path string) ([]byte, error) {
	return taglib.ReadImageMax(norm.NFC.String(path), 0, int(MaxImageFileBytes))
}

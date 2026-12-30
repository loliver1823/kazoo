package backend

// Centralised image safety limits. Every downloaded or embedded image decode
// path in the application MUST use these checks before calling image.Decode
// or allocating pixel buffers. This prevents decompression bombs and
// resource-exhaustion attacks (AUD-004, AUD-019).

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	// Decoders for exactly the formats in allowedImageFormats.
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"
)

const imageHTTPTimeout = 30 * time.Second

const (
	// MaxImageDownloadBytes caps the size of an image downloaded over HTTP.
	// Covers, avatars, headers, and gallery images are all JPEG/PNG/WebP at
	// resolutions ≤ 3000×3000; 30 MB is generous.
	MaxImageDownloadBytes int64 = 30 << 20 // 30 MB

	// MaxImageFileBytes caps the size of a local image read into memory for
	// decoding or embedding. Same budget as downloads.
	MaxImageFileBytes int64 = 30 << 20 // 30 MB

	// MaxImageDimension is the largest width or height the decoder will
	// accept. 8192 px covers ultra-high-res artwork (8K) without enabling
	// decompression bombs.
	MaxImageDimension = 8192

	// MaxImagePixels is the total pixel budget (width × height) the
	// decoder will accept. Album art tops out around 3000×3000 (9 MP);
	// 36 MP leaves headroom for oversized scans. The pixel count alone does
	// NOT bound decoder memory (bytes per pixel vary from 1 to ~24 by
	// format); that is MaxImageDecodeBytes' job, see image_decode_budget.go.
	MaxImagePixels int64 = 36_000_000
)

// CheckImageConfig validates that an image's decoded dimensions are within
// safe limits. Call this on the result of image.DecodeConfig BEFORE calling
// image.Decode — DecodeConfig only reads the header, so the cost is minimal
// even for a malicious file.
func CheckImageConfig(cfg image.Config) error {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("invalid image dimensions: %d×%d", cfg.Width, cfg.Height)
	}
	if cfg.Width > MaxImageDimension || cfg.Height > MaxImageDimension {
		return fmt.Errorf("image too large: %d×%d exceeds %d px limit",
			cfg.Width, cfg.Height, MaxImageDimension)
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxImagePixels {
		return fmt.Errorf("image too many pixels: %d×%d = %d exceeds %d limit",
			cfg.Width, cfg.Height, int64(cfg.Width)*int64(cfg.Height), MaxImagePixels)
	}
	return nil
}

// imageFormat is how Kazoo names and labels a decoded image format.
type imageFormat struct {
	ext  string // file extension for saved images
	mime string // MIME type for data URLs, HTTP and tag frames
}

// allowedImageFormats maps the format names returned by image.DecodeConfig
// to their extension and MIME type. It is also the allowlist: an image in
// any other registered format is rejected by SafeDecodeConfig, so a format
// name never reaches a file extension or MIME type unchecked.
var allowedImageFormats = map[string]imageFormat{
	"jpeg": {ext: ".jpg", mime: "image/jpeg"},
	"png":  {ext: ".png", mime: "image/png"},
	"webp": {ext: ".webp", mime: "image/webp"},
	"gif":  {ext: ".gif", mime: "image/gif"},
}

// ImageFormatMIME returns the MIME type for a format name produced by the
// validation functions in this file ("" for anything else).
func ImageFormatMIME(format string) string { return allowedImageFormats[format].mime }

// ImageFormatExt returns the file extension (with dot) for a validated
// format name ("" for anything else).
func ImageFormatExt(format string) string { return allowedImageFormats[format].ext }

// imageDataURL builds a data: URL whose MIME type comes from the validated
// format, never from a file name or a sniffing heuristic. The base64 text is
// streamed into one pre-sized buffer, so the URL costs a single 4/3 x len
// allocation (EncodeToString plus concatenation made three copies).
func imageDataURL(format string, data []byte) string {
	prefix := "data:" + ImageFormatMIME(format) + ";base64,"
	var sb strings.Builder
	sb.Grow(len(prefix) + base64.StdEncoding.EncodedLen(len(data)))
	sb.WriteString(prefix)
	enc := base64.NewEncoder(base64.StdEncoding, &sb)
	enc.Write(data) // writes to a strings.Builder cannot fail
	enc.Close()
	return sb.String()
}

// SafeDecodeConfig reads an image header and validates its format against
// allowedImageFormats and its dimensions against the limits. Returns the
// config and format string on success. It does NOT prove the image body is
// complete; use ValidateImageBytes or SafeDecode before serving or storing.
func SafeDecodeConfig(data []byte) (image.Config, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return cfg, format, fmt.Errorf("not a readable image: %w", err)
	}
	if _, ok := allowedImageFormats[format]; !ok {
		return cfg, format, fmt.Errorf("unsupported image format %q", format)
	}
	if err := CheckImageConfig(cfg); err != nil {
		return cfg, format, err
	}
	if err := checkDecodeBudget(data, cfg, format); err != nil {
		return cfg, format, err
	}
	return cfg, format, nil
}

// SafeDecode fully decodes image bytes after SafeDecodeConfig's checks. A
// successful return means the image is complete, well-formed, and within
// resource limits. The decode-concurrency slot is released when SafeDecode
// returns, so code that keeps working with the pixels (resizing, encoding)
// should use withDecodedImage instead, which holds the slot for that work.
// Nothing in the application may call image.Decode directly.
func SafeDecode(data []byte) (image.Image, string, error) {
	var out image.Image
	_, format, err := withDecodedImage(data, func(img image.Image, _ string) error {
		out = img
		return nil
	})
	if err != nil {
		return nil, format, err
	}
	return out, format, nil
}

// SafeDecodeReader reads up to maxBytes from r into memory, then decodes
// with dimension checks. Useful when the source is a file or other reader.
func SafeDecodeReader(r io.Reader, maxBytes int64) (image.Image, string, error) {
	data, err := readAllLimited(r, maxBytes, 0)
	if err != nil {
		return nil, "", err
	}
	return SafeDecode(data)
}

// readAllLimited reads r to EOF but never more than maxBytes+1 bytes, and
// rejects (does not truncate) a stream longer than maxBytes. The bound comes
// from the LimitReader alone; sizeHint (e.g. a Stat size) only pre-sizes the
// buffer and is clamped to the limit, so a source that lies about or changes
// its size cannot make this allocate more than the limit allows.
func readAllLimited(r io.Reader, maxBytes, sizeHint int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("negative byte limit %d", maxBytes)
	}
	hint := min(max(sizeHint, 0), maxBytes) + 1
	buf := bytes.NewBuffer(make([]byte, 0, hint+bytes.MinRead))
	if _, err := buf.ReadFrom(io.LimitReader(r, maxBytes+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > maxBytes {
		return nil, fmt.Errorf("image exceeds %d byte limit", maxBytes)
	}
	return buf.Bytes(), nil
}

// ReadImageBytes reads image bytes from an HTTP URL or a local path,
// enforcing the byte limit (rejecting, not truncating) and, for HTTP, the
// Content-Type policy in checkImageContentType. The bytes are not decoded;
// callers must validate them, and should use readImageSource instead when
// they can also check the declared format against the decoded one.
func ReadImageBytes(source string, maxBytes int64) ([]byte, error) {
	data, _, err := readImageSource(source, maxBytes)
	return data, err
}

// readImageSource reads an image from an HTTP(S) URL or a local path under
// maxBytes. For HTTP it also returns the format the server declared in
// Content-Type ("" when absent or generic); pass that to
// checkDeclaredFormat once the bytes are decoded.
func readImageSource(source string, maxBytes int64) (data []byte, declared string, err error) {
	if !isHTTP(source) {
		data, err = ReadLocalImageBytes(source, maxBytes)
		return data, "", err
	}
	client := &http.Client{Timeout: imageHTTPTimeout}
	resp, err := client.Get(source)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	if declared, err = checkImageContentType(resp.Header.Get("Content-Type")); err != nil {
		return nil, "", err
	}
	if resp.ContentLength > maxBytes {
		return nil, "", fmt.Errorf("declared length %d exceeds %d byte limit", resp.ContentLength, maxBytes)
	}
	data, err = readAllLimited(resp.Body, maxBytes, resp.ContentLength)
	return data, declared, err
}

// HTTP Content-Type policy for every image Kazoo downloads (AUD-019). It is
// applied to the response headers before the body is read:
//
//   - no Content-Type: allowed; the bytes alone decide the format;
//   - application/octet-stream or binary/octet-stream: allowed, same as
//     absent (object stores and some CDNs default to these);
//   - image/jpeg (aliases image/jpg, image/pjpeg), image/png (alias
//     image/x-png), image/webp, image/gif: allowed, and the decoded format
//     must then equal the declared one (checkDeclaredFormat), so a server
//     cannot label one format as another;
//   - anything else - text/html error pages, JSON, image/svg+xml,
//     image/tiff, image/bmp, multipart, or an unparsable header: rejected.
//
// Whatever the header says, the stored extension and every MIME type Kazoo
// emits come from the decoded format, never from the header.
var declaredImageTypes = map[string]string{
	"image/jpeg":  "jpeg",
	"image/jpg":   "jpeg",
	"image/pjpeg": "jpeg",
	"image/png":   "png",
	"image/x-png": "png",
	"image/webp":  "webp",
	"image/gif":   "gif",
}

var genericBinaryTypes = map[string]bool{
	"application/octet-stream": true,
	"binary/octet-stream":      true,
}

// checkImageContentType applies the policy above to a Content-Type header
// value and returns the declared format ("" when none is declared).
func checkImageContentType(header string) (string, error) {
	if strings.TrimSpace(header) == "" {
		return "", nil
	}
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return "", fmt.Errorf("unparsable content type %q: %w", header, err)
	}
	if genericBinaryTypes[mediaType] {
		return "", nil
	}
	if format, ok := declaredImageTypes[mediaType]; ok {
		return format, nil
	}
	return "", fmt.Errorf("content type %q is not an accepted image type", mediaType)
}

// checkDeclaredFormat rejects bytes whose decoded format differs from the
// format the server declared. declared == "" means nothing was declared.
func checkDeclaredFormat(declared, decoded string) error {
	if declared != "" && declared != decoded {
		return fmt.Errorf("server declared %s but the data is %s", ImageFormatMIME(declared), ImageFormatMIME(decoded))
	}
	return nil
}

// imageExtFormats maps every extension Kazoo saves or recognises to its
// format; ".jpeg" is accepted as an existing JPEG extension.
var imageExtFormats = map[string]string{
	".jpg":  "jpeg",
	".jpeg": "jpeg",
	".png":  "png",
	".webp": "webp",
	".gif":  "gif",
}

// pathForFormat returns path with its extension changed to match format.
// An extension that already names the format (".jpg" or ".jpeg" for JPEG)
// is kept, so callers that pass the right name see it unchanged.
func pathForFormat(path, format string) string {
	ext := filepath.Ext(path)
	if imageExtFormats[strings.ToLower(ext)] == format {
		return path
	}
	return strings.TrimSuffix(path, ext) + ImageFormatExt(format)
}

// existingImageFile returns the first non-empty regular file named base plus
// any image extension Kazoo may have saved it under (base has no extension),
// or "" if there is none.
func existingImageFile(base string) string {
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif"} {
		p := base + ext
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return p
		}
	}
	return ""
}

// ExistingImageFile is existingImageFile for callers outside the package
// (the download path decides whether a cover it saves was already there).
func ExistingImageFile(base string) string { return existingImageFile(base) }

// afterLocalImageOpen, when non-nil, runs after ReadLocalImageBytes has
// opened and stat'ed the file and before it reads. Tests use it to grow the
// file in that window; it is always nil in production.
var afterLocalImageOpen func(path string)

// ReadLocalImageBytes reads a local image file with a byte cap, using one
// descriptor for everything: the file is opened once, Stat is taken from
// that descriptor (only regular files are accepted, so devices and FIFOs
// cannot stream forever), and the bytes are read from the same descriptor
// through io.LimitReader(maxBytes+1). A file that grows after it is opened,
// or that reports a misleading size, is therefore still read at most
// maxBytes+1 bytes and rejected if longer. The Stat size is only an early
// reject and a buffer-size hint, never the bound.
func ReadLocalImageBytes(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("image path %q is not a regular file", path)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("image file %q exceeds %d byte limit", path, maxBytes)
	}
	if afterLocalImageOpen != nil {
		afterLocalImageOpen(path)
	}
	data, err := readAllLimited(f, maxBytes, fi.Size())
	if err != nil {
		return nil, fmt.Errorf("image file %q: %w", path, err)
	}
	return data, nil
}

// ReadImageDataURL reads a local image through ReadLocalImageBytes, fully
// validates it, and returns it as a data URL whose MIME type is the
// validated format's. Nothing is returned for an invalid image.
func ReadImageDataURL(path string) (string, error) {
	data, err := ReadLocalImageBytes(path, MaxImageFileBytes)
	if err != nil {
		return "", err
	}
	_, format, err := ValidateImageBytes(data)
	if err != nil {
		return "", err
	}
	return imageDataURL(format, data), nil
}

// ValidateImageBytes fully decodes data to confirm it is a complete,
// well-formed image within dimension and pixel limits. Returns the decoded
// config and format. Use this to gate persistence — never write image bytes
// to a final destination without a successful call to this function.
func ValidateImageBytes(data []byte) (image.Config, string, error) {
	// Full decode proves the image is not truncated or corrupt.
	return withDecodedImage(data, nil)
}

// LimitedCopy copies from src to dst with a byte limit. Returns an error if
// the source exceeds the limit. The caller is responsible for closing both.
func LimitedCopy(dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if n > maxBytes {
		return n, fmt.Errorf("download exceeds %d byte limit", maxBytes)
	}
	return n, err
}

// DownloadAndValidateImage downloads an image from a URL into memory
// (bounded by MaxImageDownloadBytes, Content-Type policy applied before the
// body is read), validates those exact bytes (format allowlist, full decode,
// dimension checks, declared-vs-decoded format), and installs them
// atomically. The format is preserved: the file is written at finalPath
// with its extension changed to match the decoded format (pathForFormat),
// and that path is returned. Nothing is re-read from disk, so the bytes
// installed are the bytes that were validated. On any failure no file is
// left behind and any existing file is preserved.
func DownloadAndValidateImage(httpClient *http.Client, url, finalPath string) (string, error) {
	img, err := fetchValidImage(httpClient, url)
	if err != nil {
		return "", err
	}
	return img.save(finalPath)
}

type validImage struct {
	data   []byte
	format string
}

// save writes the image at path, with the extension its format calls for.
func (img validImage) save(path string) (string, error) {
	dest := pathForFormat(path, img.format)
	if err := installFileAtomic(dest, img.data); err != nil {
		return "", err
	}
	return dest, nil
}

func fetchValidImage(httpClient *http.Client, url string) (validImage, error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return validImage{}, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return validImage{}, fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	declared, err := checkImageContentType(resp.Header.Get("Content-Type"))
	if err != nil {
		return validImage{}, fmt.Errorf("download failed: %w", err)
	}
	if resp.ContentLength > MaxImageDownloadBytes {
		return validImage{}, fmt.Errorf("download failed: declared length %d exceeds %d byte limit", resp.ContentLength, MaxImageDownloadBytes)
	}
	data, err := readAllLimited(resp.Body, MaxImageDownloadBytes, resp.ContentLength)
	if err != nil {
		return validImage{}, fmt.Errorf("download failed: %w", err)
	}
	_, format, err := ValidateImageBytes(data)
	if err != nil {
		return validImage{}, fmt.Errorf("downloaded image is invalid: %w", err)
	}
	if err := checkDeclaredFormat(declared, format); err != nil {
		return validImage{}, fmt.Errorf("downloaded image is invalid: %w", err)
	}
	return validImage{data: data, format: format}, nil
}

// installFileAtomic writes data to a staging file beside finalPath and
// renames it into place. The staging file is removed on every failure path.
func installFileAtomic(finalPath string, data []byte) error {
	staging, err := os.CreateTemp(filepath.Dir(finalPath), ".kazoo-img-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create staging file: %w", err)
	}
	stagingPath := staging.Name()
	installed := false
	defer func() {
		staging.Close()
		if !installed {
			os.Remove(stagingPath)
		}
	}()
	if _, err := staging.Write(data); err != nil {
		return fmt.Errorf("failed to write staging file: %w", err)
	}
	if err := staging.Close(); err != nil {
		return fmt.Errorf("failed to write staging file: %w", err)
	}
	if err := os.Rename(stagingPath, finalPath); err != nil {
		return fmt.Errorf("failed to install image: %w", err)
	}
	installed = true
	return nil
}

// isHTTP returns true if source looks like an HTTP(S) URL.
func isHTTP(s string) bool {
	return len(s) > 8 && (s[:7] == "http://" || s[:8] == "https://")
}

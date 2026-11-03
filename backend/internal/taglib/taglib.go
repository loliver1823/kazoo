// Package taglib is a fork of go.senan.xyz/taglib v0.11.1 (LGPL-2.1, see
// LICENSE in this directory). taglib.wasm and taglib.cpp are unmodified
// upstream files; only this Go host file differs.
//
// Modifications by the Kazoo authors (2026-11-03), made so that reading
// untrusted audio files cannot exhaust process memory (audit AUD-004/AUD-019):
//
//   - Every WASM instance runs in a runtime whose linear memory is capped at
//     MaxModuleMemoryBytes (upstream: wazero default of 4 GiB). TagLib parses
//     all embedded pictures when it opens a file, so this cap bounds the
//     in-WASM allocation for every operation, not only image reads. An
//     allocation beyond the cap fails inside the module and surfaces as an
//     error from the call.
//   - At most MaxConcurrentModules instances are live at once, so the total
//     WASM memory is bounded by MaxConcurrentModules × MaxModuleMemoryBytes.
//   - ReadImage/ReadImageOptions are replaced by ReadImageMax, which checks
//     the picture length reported by the module against a caller-supplied
//     maximum before copying anything into Go memory.
//   - Panics in the host glue (failed module malloc, memory read errors,
//     module close errors) are returned as errors instead of crashing the
//     process.
//   - PeakModuleMemory reports the largest linear memory seen at module
//     close, used by tests to substantiate the cap.
package taglib

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

//go:embed taglib.wasm
var binary []byte // WASM blob. To override, go build -ldflags="-X 'kazoo/backend/internal/taglib.binaryPath=/path/to/taglib.wasm'"
var binaryPath string

var ErrInvalidFile = fmt.Errorf("invalid file")
var ErrSavingFile = fmt.Errorf("can't save file")

// ErrImageTooLarge is returned by ReadImageMax when the embedded picture is
// larger than the caller's limit. Nothing is copied into Go memory.
var ErrImageTooLarge = errors.New("embedded image exceeds size limit")

const (
	// wasmPageSize is the WebAssembly linear-memory page size.
	wasmPageSize = 64 << 10

	// MaxModuleMemoryBytes caps the linear memory of each TagLib instance.
	// The embedded binary declares no maximum (min 2 pages), so upstream
	// inherits wazero's 4 GiB default. Measured peaks (taglib_bounds_test.go,
	// TestModuleMemory_LegitimateLargeImagesFitUnderCap) for a 30 MiB
	// picture, the largest Kazoo accepts: ~90 MiB to read it back, ~180 MiB
	// to write it into an M4A, ~240 MiB to replace an existing 30 MiB APIC
	// in an MP3. 512 MiB keeps 2x headroom over the worst legitimate case.
	MaxModuleMemoryBytes = 512 << 20

	// MaxConcurrentModules bounds the number of live instances, so the
	// worst-case total WASM memory is MaxConcurrentModules ×
	// MaxModuleMemoryBytes (1 GiB).
	MaxConcurrentModules = 2
)

// moduleSlots is a counting semaphore over live module instances.
var moduleSlots = make(chan struct{}, MaxConcurrentModules)

// peakModuleMemory is the largest linear-memory size observed at close.
var peakModuleMemory atomic.Uint64

// PeakModuleMemory returns the largest linear memory, in bytes, that any
// TagLib instance reached so far in this process (observed at close).
func PeakModuleMemory() uint64 { return peakModuleMemory.Load() }

// recoverErr converts a panic raised by the host glue into an error.
func recoverErr(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("taglib: %v", r)
	}
}

// These constants define normalized tag keys used by TagLib's [property mapping].
// When using [ReadTags], the library will map format-specific metadata to these standardized keys.
// Similarly, [WriteTags] will map these keys back to the appropriate format-specific fields.
//
// While these constants provide a consistent interface across different audio formats,
// you can also use custom tag keys if the underlying format supports arbitrary tags.
//
// [property mapping]: https://taglib.org/api/p_propertymapping.html
const (
	AcoustIDFingerprint       = "ACOUSTID_FINGERPRINT"
	AcoustIDID                = "ACOUSTID_ID"
	Album                     = "ALBUM"
	AlbumArtist               = "ALBUMARTIST"
	AlbumArtistSort           = "ALBUMARTISTSORT"
	AlbumSort                 = "ALBUMSORT"
	Arranger                  = "ARRANGER"
	Artist                    = "ARTIST"
	Artists                   = "ARTISTS"
	ArtistSort                = "ARTISTSORT"
	ArtistWebpage             = "ARTISTWEBPAGE"
	ASIN                      = "ASIN"
	AudioSourceWebpage        = "AUDIOSOURCEWEBPAGE"
	Barcode                   = "BARCODE"
	BPM                       = "BPM"
	CatalogNumber             = "CATALOGNUMBER"
	Comment                   = "COMMENT"
	Compilation               = "COMPILATION"
	Composer                  = "COMPOSER"
	ComposerSort              = "COMPOSERSORT"
	Conductor                 = "CONDUCTOR"
	Copyright                 = "COPYRIGHT"
	CopyrightURL              = "COPYRIGHTURL"
	Date                      = "DATE"
	DiscNumber                = "DISCNUMBER"
	DiscSubtitle              = "DISCSUBTITLE"
	DJMixer                   = "DJMIXER"
	EncodedBy                 = "ENCODEDBY"
	Encoding                  = "ENCODING"
	EncodingTime              = "ENCODINGTIME"
	Engineer                  = "ENGINEER"
	FileType                  = "FILETYPE"
	FileWebpage               = "FILEWEBPAGE"
	GaplessPlayback           = "GAPLESSPLAYBACK"
	Genre                     = "GENRE"
	Grouping                  = "GROUPING"
	InitialKey                = "INITIALKEY"
	InvolvedPeople            = "INVOLVEDPEOPLE"
	ISRC                      = "ISRC"
	Label                     = "LABEL"
	Language                  = "LANGUAGE"
	Length                    = "LENGTH"
	License                   = "LICENSE"
	Lyricist                  = "LYRICIST"
	Lyrics                    = "LYRICS"
	Media                     = "MEDIA"
	Mixer                     = "MIXER"
	Mood                      = "MOOD"
	MovementCount             = "MOVEMENTCOUNT"
	MovementName              = "MOVEMENTNAME"
	MovementNumber            = "MOVEMENTNUMBER"
	MusicBrainzAlbumID        = "MUSICBRAINZ_ALBUMID"
	MusicBrainzAlbumArtistID  = "MUSICBRAINZ_ALBUMARTISTID"
	MusicBrainzArtistID       = "MUSICBRAINZ_ARTISTID"
	MusicBrainzReleaseGroupID = "MUSICBRAINZ_RELEASEGROUPID"
	MusicBrainzReleaseTrackID = "MUSICBRAINZ_RELEASETRACKID"
	MusicBrainzTrackID        = "MUSICBRAINZ_TRACKID"
	MusicBrainzWorkID         = "MUSICBRAINZ_WORKID"
	MusicianCredits           = "MUSICIANCREDITS"
	MusicIPPUID               = "MUSICIP_PUID"
	OriginalAlbum             = "ORIGINALALBUM"
	OriginalArtist            = "ORIGINALARTIST"
	OriginalDate              = "ORIGINALDATE"
	OriginalFilename          = "ORIGINALFILENAME"
	OriginalLyricist          = "ORIGINALLYRICIST"
	Owner                     = "OWNER"
	PaymentWebpage            = "PAYMENTWEBPAGE"
	Performer                 = "PERFORMER"
	PlaylistDelay             = "PLAYLISTDELAY"
	Podcast                   = "PODCAST"
	PodcastCategory           = "PODCASTCATEGORY"
	PodcastDesc               = "PODCASTDESC"
	PodcastID                 = "PODCASTID"
	PodcastURL                = "PODCASTURL"
	ProducedNotice            = "PRODUCEDNOTICE"
	Producer                  = "PRODUCER"
	PublisherWebpage          = "PUBLISHERWEBPAGE"
	RadioStation              = "RADIOSTATION"
	RadioStationOwner         = "RADIOSTATIONOWNER"
	RadioStationWebpage       = "RADIOSTATIONWEBPAGE"
	ReleaseCountry            = "RELEASECOUNTRY"
	ReleaseDate               = "RELEASEDATE"
	ReleaseStatus             = "RELEASESTATUS"
	ReleaseType               = "RELEASETYPE"
	Remixer                   = "REMIXER"
	Script                    = "SCRIPT"
	ShowSort                  = "SHOWSORT"
	ShowWorkMovement          = "SHOWWORKMOVEMENT"
	Subtitle                  = "SUBTITLE"
	TaggingDate               = "TAGGINGDATE"
	Title                     = "TITLE"
	TitleSort                 = "TITLESORT"
	TrackNumber               = "TRACKNUMBER"
	TVEpisode                 = "TVEPISODE"
	TVEpisodeID               = "TVEPISODEID"
	TVNetwork                 = "TVNETWORK"
	TVSeason                  = "TVSEASON"
	TVShow                    = "TVSHOW"
	URL                       = "URL"
	Work                      = "WORK"
)

// ReadTags reads all metadata tags from an audio file at the given path.
func ReadTags(path string) (_ map[string][]string, err error) {
	defer recoverErr(&err)
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("make path abs %w", err)
	}

	dir := filepath.Dir(path)
	mod, err := newModuleRO(dir)
	if err != nil {
		return nil, fmt.Errorf("init module: %w", err)
	}
	defer mod.close()

	var raw wasmStrings
	if err := mod.call("taglib_file_tags", &raw, wasmString(wasmPath(path))); err != nil {
		return nil, fmt.Errorf("call: %w", err)
	}
	if raw == nil {
		return nil, ErrInvalidFile
	}

	var tags = map[string][]string{}
	for _, row := range raw {
		k, v, ok := strings.Cut(row, "\t")
		if !ok {
			continue
		}
		tags[k] = append(tags[k], v)
	}
	return tags, nil
}

// Properties contains the audio properties of a media file.
type Properties struct {
	// Length is the duration of the audio
	Length time.Duration
	// Channels is the number of audio channels
	Channels uint
	// SampleRate in Hz
	SampleRate uint
	// Bitrate in kbit/s
	Bitrate uint
	// Images contains metadata about all embedded images
	Images []ImageDesc
}

// ImageDesc contains metadata about an embedded image without the actual image data.
type ImageDesc struct {
	// Type is the picture type (e.g., "Front Cover", "Back Cover")
	Type string
	// Description is a textual description of the image
	Description string
	// MIMEType is the MIME type of the image (e.g., "image/jpeg")
	MIMEType string
}

// ReadProperties reads the audio properties from a file at the given path.
func ReadProperties(path string) (_ Properties, err error) {
	defer recoverErr(&err)
	path, err = filepath.Abs(path)
	if err != nil {
		return Properties{}, fmt.Errorf("make path abs %w", err)
	}

	dir := filepath.Dir(path)
	mod, err := newModuleRO(dir)
	if err != nil {
		return Properties{}, fmt.Errorf("init module: %w", err)
	}
	defer mod.close()

	var raw wasmFileProperties
	if err := mod.call("taglib_file_read_properties", &raw, wasmString(wasmPath(path))); err != nil {
		return Properties{}, fmt.Errorf("call: %w", err)
	}

	var images []ImageDesc
	for _, row := range raw.imageDescs {
		parts := strings.SplitN(row, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		images = append(images, ImageDesc{
			Type:        parts[0],
			Description: parts[1],
			MIMEType:    parts[2],
		})
	}

	return Properties{
		Length:     time.Duration(raw.lengthInMilliseconds) * time.Millisecond,
		Channels:   uint(raw.channels),
		SampleRate: uint(raw.sampleRate),
		Bitrate:    uint(raw.bitrate),
		Images:     images,
	}, nil
}

// WriteOption configures the behavior of write operations. The can be passed to [WriteTags] and combined with the bitwise OR operator.
type WriteOption uint8

const (
	// Clear indicates that all existing tags not present in the new map should be removed.
	Clear WriteOption = 1 << iota
)

// WriteTags writes the metadata key-values pairs to path. The behavior can be controlled with [WriteOption].
func WriteTags(path string, tags map[string][]string, opts WriteOption) (err error) {
	defer recoverErr(&err)
	path, err = filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("make path abs %w", err)
	}

	dir := filepath.Dir(path)
	mod, err := newModule(dir)
	if err != nil {
		return fmt.Errorf("init module: %w", err)
	}
	defer mod.close()

	var raw []string
	for k, vs := range tags {
		raw = append(raw, fmt.Sprintf("%s\t%s", k, strings.Join(vs, "\v")))
	}

	var out wasmBool
	if err := mod.call("taglib_file_write_tags", &out, wasmString(wasmPath(path)), wasmStrings(raw), wasmUint8(opts)); err != nil {
		return fmt.Errorf("call: %w", err)
	}
	if !out {
		return ErrSavingFile
	}
	return nil
}

// WriteImage writes image as an embedded "Front Cover" at index 0 with auto-detected MIME type.
// Set image to nil to clear the image at that index.
func WriteImage(path string, image []byte) error {
	mimeType := ""
	if image != nil {
		mimeType = detectImageMIME(image)
	}
	return WriteImageOptions(path, image, 0, "Front Cover", "Added by go-taglib", mimeType)
}

// ReadImageMax reads the embedded image at index (0 = first) from path.
// Returns an empty slice if the file has no image at that index. If the
// picture is longer than maxBytes it returns ErrImageTooLarge without
// copying the picture into Go memory. The in-module allocation that TagLib
// makes while parsing the file is bounded by MaxModuleMemoryBytes; a file
// whose metadata does not fit fails with an error.
//
// This replaces upstream's unbounded ReadImage/ReadImageOptions.
func ReadImageMax(path string, index int, maxBytes int) (_ []byte, err error) {
	defer recoverErr(&err)
	if maxBytes < 0 {
		return nil, fmt.Errorf("negative image limit %d", maxBytes)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("make path abs %w", err)
	}

	mod, err := newModuleRO(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("init module: %w", err)
	}
	defer mod.close()

	img := boundedBytes{max: uint32(min(int64(maxBytes), math.MaxUint32))}
	if err := mod.call("taglib_file_read_image", &img, wasmString(wasmPath(path)), wasmInt(index)); err != nil {
		return nil, fmt.Errorf("call: %w", err)
	}
	if img.tooLarge {
		return nil, fmt.Errorf("%w: %d bytes > %d", ErrImageTooLarge, img.size, maxBytes)
	}
	if img.data == nil {
		return []byte{}, nil
	}
	return img.data, nil
}

// WriteImageOptions writes an image with custom metadata.
// Index specifies which image slot to write to (0 = first image).
// Set image to nil to clear the image at that index.
func WriteImageOptions(path string, image []byte, index int, imageType, description, mimeType string) (err error) {
	defer recoverErr(&err)
	path, err = filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("make path abs %w", err)
	}

	mod, err := newModule(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("init module: %w", err)
	}
	defer mod.close()

	var out wasmBool
	if err := mod.call("taglib_file_write_image", &out, wasmString(wasmPath(path)), wasmBytes(image), wasmInt(len(image)), wasmInt(index), wasmString(imageType), wasmString(description), wasmString(mimeType)); err != nil {
		return fmt.Errorf("call: %w", err)
	}
	if !out {
		return ErrSavingFile
	}
	return nil
}

type rc struct {
	wazero.Runtime
	wazero.CompiledModule
}

// getRuntime returns the process-wide runtime. It is a variable only so
// tests in this package can substitute a runtime with a smaller cap.
var getRuntime = sync.OnceValues(func() (rc, error) {
	return newRuntime(MaxModuleMemoryBytes / wasmPageSize)
})

// newRuntime builds a runtime whose module memories may not exceed
// memoryLimitPages pages.
func newRuntime(memoryLimitPages uint32) (rc, error) {
	ctx := context.Background()

	cacheDir := filepath.Join(os.TempDir(), "go-taglib-wasm")
	compilationCache, err := wazero.NewCompilationCacheWithDir(cacheDir)
	if err != nil {
		return rc{}, err
	}

	runtime := wazero.NewRuntimeWithConfig(ctx,
		wazero.NewRuntimeConfig().
			WithCompilationCache(compilationCache).
			WithMemoryLimitPages(memoryLimitPages),
	)
	wasi_snapshot_preview1.MustInstantiate(ctx, runtime)

	_, err = runtime.
		NewHostModuleBuilder("env").
		NewFunctionBuilder().WithFunc(func(int32) int32 { panic("__cxa_allocate_exception") }).Export("__cxa_allocate_exception").
		NewFunctionBuilder().WithFunc(func(int32, int32, int32) { panic("__cxa_throw") }).Export("__cxa_throw").
		Instantiate(ctx)
	if err != nil {
		return rc{}, err
	}

	var bin = binary
	if binaryPath != "" {
		bin, err = os.ReadFile(binaryPath)
		if err != nil {
			return rc{}, fmt.Errorf("read custom binary path: %w", err)
		}
	}

	compiled, err := runtime.CompileModule(ctx, bin)
	if err != nil {
		return rc{}, err
	}

	return rc{
		Runtime:        runtime,
		CompiledModule: compiled,
	}, nil
}

type module struct {
	mod api.Module
}

func newModule(dir string) (module, error)   { return newModuleOpt(dir, false) }
func newModuleRO(dir string) (module, error) { return newModuleOpt(dir, true) }
func newModuleOpt(dir string, readOnly bool) (module, error) {
	rt, err := getRuntime()
	if err != nil {
		return module{}, fmt.Errorf("get runtime once: %w", err)
	}

	// Hold a slot for the lifetime of the instance. On success ownership
	// passes to module.close; on any error or panic it is released here.
	moduleSlots <- struct{}{}
	owned := true
	defer func() {
		if owned {
			<-moduleSlots
		}
	}()

	fsConfig := wazero.NewFSConfig()
	if readOnly {
		fsConfig = fsConfig.WithReadOnlyDirMount(dir, wasmPath(dir))
	} else {
		fsConfig = fsConfig.WithDirMount(dir, wasmPath(dir))
	}

	cfg := wazero.
		NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithFSConfig(fsConfig)

	ctx := context.Background()
	mod, err := rt.InstantiateModule(ctx, rt.CompiledModule, cfg)
	if err != nil {
		return module{}, err
	}

	owned = false
	return module{
		mod: mod,
	}, nil
}

func (m *module) malloc(size uint32) uint32 {
	var ptr wasmUint32
	if err := m.call("malloc", &ptr, wasmUint32(size)); err != nil {
		panic(err)
	}
	if ptr == 0 {
		panic("no ptr")
	}
	return uint32(ptr)
}

type wasmArg interface {
	encode(*module) uint64
}

type wasmResult interface {
	decode(*module, uint64)
}

type wasmBool bool

func (b wasmBool) encode(*module) uint64 {
	if b {
		return 1
	}
	return 0
}

func (b *wasmBool) decode(_ *module, val uint64) {
	*b = val == 1
}

type wasmInt int

func (i wasmInt) encode(*module) uint64 { return uint64(i) }
func (i *wasmInt) decode(_ *module, val uint64) {
	*i = wasmInt(val)
}

type wasmUint8 uint8

func (u wasmUint8) encode(*module) uint64 { return uint64(u) }

type wasmUint32 uint32

func (u wasmUint32) encode(*module) uint64 { return uint64(u) }
func (u *wasmUint32) decode(_ *module, val uint64) {
	*u = wasmUint32(val)
}

type wasmString string

func (s wasmString) encode(m *module) uint64 {
	b := append([]byte(s), 0)
	ptr := m.malloc(uint32(len(b)))
	if !m.mod.Memory().Write(ptr, b) {
		panic("failed to write to mod.module.Memory()")
	}
	return uint64(ptr)
}
func (s *wasmString) decode(m *module, val uint64) {
	if val != 0 {
		*s = wasmString(readString(m, uint32(val)))
	}
}

type wasmBytes []byte

func (b wasmBytes) encode(m *module) uint64 {
	ptr := m.malloc(uint32(len(b)))
	if !m.mod.Memory().Write(ptr, b) {
		panic("failed to write to mod.module.Memory()")
	}
	return uint64(ptr)
}

// boundedBytes decodes a ByteData result, refusing to copy more than max
// bytes into Go memory.
type boundedBytes struct {
	max      uint32
	data     []byte
	size     uint32
	tooLarge bool
}

func (b *boundedBytes) decode(m *module, val uint64) {
	if val != 0 {
		b.data, b.size, b.tooLarge = readBytesMax(m, uint32(val), b.max)
	}
}

type wasmStrings []string

func (s wasmStrings) encode(m *module) uint64 {
	arrayPtr := m.malloc(uint32((len(s) + 1) * 4))
	for i, str := range s {
		b := append([]byte(str), 0)
		ptr := m.malloc(uint32(len(b)))
		if !m.mod.Memory().Write(ptr, b) {
			panic("failed to write to mod.module.Memory()")
		}
		if !m.mod.Memory().WriteUint32Le(arrayPtr+uint32(i*4), ptr) {
			panic("failed to write pointer to mod.module.Memory()")
		}
	}
	if !m.mod.Memory().WriteUint32Le(arrayPtr+uint32(len(s)*4), 0) {
		panic("failed to write pointer to memory")
	}
	return uint64(arrayPtr)
}
func (s *wasmStrings) decode(m *module, val uint64) {
	if val != 0 {
		*s = readStrings(m, uint32(val))
	}
}

type wasmFileProperties struct {
	lengthInMilliseconds uint32
	channels             uint32
	sampleRate           uint32
	bitrate              uint32
	imageDescs           []string
}

func (f *wasmFileProperties) decode(m *module, val uint64) {
	if val == 0 {
		return
	}
	ptr := uint32(val)

	f.lengthInMilliseconds, _ = m.mod.Memory().ReadUint32Le(ptr)
	f.channels, _ = m.mod.Memory().ReadUint32Le(ptr + 4)
	f.sampleRate, _ = m.mod.Memory().ReadUint32Le(ptr + 8)
	f.bitrate, _ = m.mod.Memory().ReadUint32Le(ptr + 12)

	imageMetadataPtr, _ := m.mod.Memory().ReadUint32Le(ptr + 16)
	if imageMetadataPtr != 0 {
		f.imageDescs = readStrings(m, imageMetadataPtr)
	}
}

func (m *module) call(name string, dest wasmResult, args ...wasmArg) error {
	params := make([]uint64, 0, len(args))
	for _, a := range args {
		params = append(params, a.encode(m))
	}

	results, err := m.mod.ExportedFunction(name).Call(context.Background(), params...)
	if err != nil {
		return fmt.Errorf("call %q: %w", name, err)
	}
	if len(results) == 0 {
		return nil
	}

	dest.decode(m, results[0])
	return nil
}

// close releases the instance and its slot. A Close error is not fatal: the
// instance is unusable either way and its memory is reclaimed by the GC.
func (m *module) close() {
	defer func() { <-moduleSlots }()
	if mem := m.mod.Memory(); mem != nil {
		size := uint64(mem.Size())
		for {
			cur := peakModuleMemory.Load()
			if size <= cur || peakModuleMemory.CompareAndSwap(cur, size) {
				break
			}
		}
	}
	_ = m.mod.Close(context.Background())
}

func readStrings(m *module, ptr uint32) []string {
	strs := []string{} // non nil so call knows if it's just empty
	for {
		stringPtr, ok := m.mod.Memory().ReadUint32Le(ptr)
		if !ok {
			panic("memory error")
		}
		if stringPtr == 0 {
			break
		}
		str := readString(m, stringPtr)
		strs = append(strs, str)
		ptr += 4
	}
	return strs
}

func readString(m *module, ptr uint32) string {
	size := uint32(64)
	buf, ok := m.mod.Memory().Read(ptr, size)
	if !ok {
		panic("memory error")
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		return string(buf[:i])
	}

	for {
		next, ok := m.mod.Memory().Read(ptr+size, size)
		if !ok {
			panic("memory error")
		}
		if i := bytes.IndexByte(next, 0); i >= 0 {
			return string(append(buf, next[:i]...))
		}
		buf = append(buf, next...)
		size += size
	}
}

// readBytesMax reads a ByteData{length, data} struct at ptr. If length
// exceeds limit it returns tooLarge without allocating or copying.
func readBytesMax(m *module, ptr uint32, limit uint32) (data []byte, size uint32, tooLarge bool) {
	size, ok := m.mod.Memory().ReadUint32Le(ptr)
	if !ok {
		panic("memory error")
	}
	if size == 0 {
		return []byte{}, 0, false // non nil so call knows if it's just empty
	}
	if size > limit {
		return nil, size, true
	}

	loc, _ := m.mod.Memory().ReadUint32Le(ptr + 4)
	b, ok := m.mod.Memory().Read(loc, size)
	if !ok {
		panic("memory error")
	}

	// copy the data, "this returns a view of the underlying memory, not a copy" per api.Memory.Read docs
	data = make([]byte, size)
	copy(data, b)

	return data, size, false
}

// WASI uses POSIXy paths, even on Windows
func wasmPath(p string) string {
	return filepath.ToSlash(p)
}

// detectImageMIME detects image MIME type from magic bytes.
// Adapted from Go's net/http package to avoid the dependency.
func detectImageMIME(data []byte) string {
	if len(data) < 2 {
		return ""
	}
	switch {
	case len(data) >= 4 && bytes.Equal(data[:4], []byte("\x00\x00\x01\x00")):
		return "image/x-icon"
	case len(data) >= 4 && bytes.Equal(data[:4], []byte("\x00\x00\x02\x00")):
		return "image/x-icon"
	case bytes.HasPrefix(data, []byte("BM")):
		return "image/bmp"
	case bytes.HasPrefix(data, []byte("GIF87a")):
		return "image/gif"
	case bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 8 && bytes.Equal(data[:8], []byte("\x89PNG\x0D\x0A\x1A\x0A")):
		return "image/png"
	case len(data) >= 3 && bytes.Equal(data[:3], []byte("\xFF\xD8\xFF")):
		return "image/jpeg"
	case len(data) >= 14 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:14], []byte("WEBPVP")):
		return "image/webp"
	default:
		return ""
	}
}

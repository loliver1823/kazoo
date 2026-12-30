package backend

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "image/jpeg"
)

const (
	spotifySize300 = "ab67616d00001e02"
	spotifySize640 = "ab67616d0000b273"
	spotifySizeMax = "ab67616d000082c1"
)

type CoverDownloadRequest struct {
	CoverURL            string `json:"cover_url"`
	TrackName           string `json:"track_name"`
	ArtistName          string `json:"artist_name"`
	Artists             string `json:"artists,omitempty"`
	AlbumName           string `json:"album_name"`
	AlbumArtist         string `json:"album_artist"`
	ReleaseDate         string `json:"release_date"`
	OutputDir           string `json:"output_dir"`
	FilenameFormat      string `json:"filename_format"`
	PlaylistName        string `json:"playlist_name,omitempty"`
	Category            string `json:"category,omitempty"`
	UPC                 string `json:"upc,omitempty"`
	ISRC                string `json:"isrc,omitempty"`
	TrackNumber         bool   `json:"track_number"`
	Position            int    `json:"position"`
	DiscNumber          int    `json:"disc_number"`
	TotalTracks         int    `json:"total_tracks,omitempty"`
	TotalDiscs          int    `json:"total_discs,omitempty"`
	UseAlbumTrackNumber bool   `json:"use_album_track_number,omitempty"`
}

type CoverDownloadResponse struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	File          string `json:"file,omitempty"`
	Error         string `json:"error,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
}

type HeaderDownloadRequest struct {
	HeaderURL  string `json:"header_url"`
	ArtistName string `json:"artist_name"`
	OutputDir  string `json:"output_dir"`
}

type HeaderDownloadResponse struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	File          string `json:"file,omitempty"`
	Error         string `json:"error,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
}

type CoverClient struct {
	httpClient *http.Client
}

func NewCoverClient() *CoverClient {
	return &CoverClient{
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// buildCoverBaseName returns the cover file name without an extension; the
// extension is chosen from the downloaded image's validated format.
func buildCoverBaseName(trackName, artistName, albumName, albumArtist, releaseDate, filenameFormat, playlistName, isrc, category, upc, artists string, includeTrackNumber bool, position, discNumber, totalTracks, totalDiscs int, useAlbumTrackNumber bool) string {
	if strings.Contains(filenameFormat, "{") {
		filenameFormat = ApplyExtraFilenameTokens(filenameFormat, artists, totalTracks, totalDiscs)
		filenameFormat = ApplyFilenameContextTokens(filenameFormat, category, playlistName, "", upc)
	}
	return buildFormattedFilenameBase(trackName, artistName, albumName, albumArtist, releaseDate, filenameFormat, playlistName, "", isrc, includeTrackNumber, position, discNumber, totalDiscs, useAlbumTrackNumber)
}

func convertSmallToMedium(imageURL string) string {
	if strings.Contains(imageURL, spotifySize300) {
		return strings.Replace(imageURL, spotifySize300, spotifySize640, 1)
	}
	return imageURL
}

func (c *CoverClient) getMaxResolutionURL(imageURL string) string {

	mediumURL := convertSmallToMedium(imageURL)
	if strings.Contains(mediumURL, spotifySize640) {
		return strings.Replace(mediumURL, spotifySize640, spotifySizeMax, 1)
	}
	return mediumURL
}

// DownloadCoverToPath downloads and validates a cover and saves it at
// outputPath with the extension changed to match the image's real format
// (AUD-019: format preserved). It returns the path actually written.
func (c *CoverClient) DownloadCoverToPath(coverURL, outputPath string, embedMaxQualityCover bool) (string, error) {
	if coverURL == "" {
		return "", fmt.Errorf("cover URL is required")
	}

	img, err := c.recentCover(coverURL, embedMaxQualityCover)
	if err != nil {
		return "", err
	}
	return img.save(outputPath)
}

// recentCovers keeps the last few covers: every song of an album has the same.
var recentCovers = newRecentLookups[validImage](30*time.Minute, 12)

func (c *CoverClient) recentCover(coverURL string, embedMaxQualityCover bool) (validImage, error) {
	downloadURL := convertSmallToMedium(coverURL)
	if embedMaxQualityCover {
		downloadURL = c.getMaxResolutionURL(downloadURL)
	}
	return recentCovers.get(context.Background(), downloadURL, func() (validImage, bool, error) {
		img, err := fetchValidImage(c.httpClient, downloadURL)
		return img, true, err
	})
}

// PrepareCover fetches a cover ahead of the download that embeds it.
func PrepareCover(coverURL string, embedMaxQualityCover bool) {
	if coverURL != "" {
		_, _ = NewCoverClient().recentCover(coverURL, embedMaxQualityCover)
	}
}

func (c *CoverClient) ApplyMacOSFLACFileIcon(filePath, coverURL string, iconSize int, embedMaxQualityCover bool) error {
	if runtime.GOOS != "darwin" {
		return nil // file icons are a macOS feature
	}
	if filePath == "" {
		return fmt.Errorf("file path is required")
	}
	if coverURL == "" {
		return fmt.Errorf("cover URL is required")
	}

	tmpDir, err := os.MkdirTemp("", "kazoo-file-icon-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary cover dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	coverPath, err := c.DownloadCoverToPath(coverURL, filepath.Join(tmpDir, "cover.jpg"), embedMaxQualityCover)
	if err != nil {
		return err
	}

	return SetMacOSFileIconFromImage(filePath, coverPath, iconSize)
}

func ResizeImageForIcon(sourcePath string, iconSize int) (string, error) {
	if sourcePath == "" {
		return "", fmt.Errorf("source image path is required")
	}
	if iconSize <= 0 {
		iconSize = 256
	}

	data, err := ReadLocalImageBytes(sourcePath, MaxImageFileBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read source image: %w", err)
	}

	// Scale while holding the decode slot (see withDecodedImage).
	dst := image.NewRGBA(image.Rect(0, 0, iconSize, iconSize))
	if _, _, err := withDecodedImage(data, func(srcImage image.Image, _ string) error {
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), srcImage, srcImage.Bounds(), xdraw.Over, nil)
		return nil
	}); err != nil {
		return "", fmt.Errorf("failed to decode source image: %w", err)
	}

	tmpFile, err := os.CreateTemp("", "kazoo-resized-icon-*.png")
	if err != nil {
		return "", fmt.Errorf("failed to create resized icon temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer tmpFile.Close()

	var encoded bytes.Buffer
	if err := png.Encode(&encoded, dst); err != nil {
		return "", fmt.Errorf("failed to encode resized icon image: %w", err)
	}
	if _, err := io.Copy(tmpFile, &encoded); err != nil {
		return "", fmt.Errorf("failed to write resized icon image: %w", err)
	}

	return tmpPath, nil
}

func (c *CoverClient) DownloadCover(req CoverDownloadRequest) (*CoverDownloadResponse, error) {
	if req.CoverURL == "" {
		return &CoverDownloadResponse{
			Success: false,
			Error:   "Cover URL is required",
		}, fmt.Errorf("cover URL is required")
	}

	outputDir := req.OutputDir
	if outputDir == "" {
		outputDir = GetDefaultMusicPath()
	} else {
		outputDir = NormalizePath(outputDir)
	}

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return &CoverDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to create output directory: %v", err),
		}, err
	}

	filenameFormat := req.FilenameFormat
	if filenameFormat == "" {
		filenameFormat = "title-artist"
	}
	base := filepath.Join(outputDir, buildCoverBaseName(req.TrackName, req.ArtistName, req.AlbumName, req.AlbumArtist, req.ReleaseDate, filenameFormat, req.PlaylistName, req.ISRC, req.Category, req.UPC, req.Artists, req.TrackNumber, req.Position, req.DiscNumber, req.TotalTracks, req.TotalDiscs, req.UseAlbumTrackNumber))

	if existing := existingImageFile(base); existing != "" {
		return &CoverDownloadResponse{
			Success:       true,
			Message:       "Cover file already exists",
			File:          existing,
			AlreadyExists: true,
		}, nil
	}

	downloadURL := c.getMaxResolutionURL(req.CoverURL)

	filePath, err := DownloadAndValidateImage(c.httpClient, downloadURL, base+".jpg")
	if err != nil {
		return &CoverDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to download cover: %v", err),
		}, err
	}

	return &CoverDownloadResponse{
		Success: true,
		Message: "Cover downloaded successfully",
		File:    filePath,
	}, nil
}

func (c *CoverClient) DownloadHeader(req HeaderDownloadRequest) (*HeaderDownloadResponse, error) {
	if req.HeaderURL == "" {
		return &HeaderDownloadResponse{
			Success: false,
			Error:   "Header URL is required",
		}, fmt.Errorf("header URL is required")
	}

	if req.ArtistName == "" {
		return &HeaderDownloadResponse{
			Success: false,
			Error:   "Artist name is required",
		}, fmt.Errorf("artist name is required")
	}

	outputDir := req.OutputDir
	if outputDir == "" {
		outputDir = GetDefaultMusicPath()
	} else {
		outputDir = NormalizePath(outputDir)
	}

	artistFolder := filepath.Join(outputDir, sanitizeFilename(req.ArtistName))
	if err := os.MkdirAll(artistFolder, 0755); err != nil {
		return &HeaderDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to create artist folder: %v", err),
		}, err
	}

	base := filepath.Join(artistFolder, sanitizeFilename(req.ArtistName)+"_Header")

	if existing := existingImageFile(base); existing != "" {
		return &HeaderDownloadResponse{
			Success:       true,
			Message:       "Header file already exists",
			File:          existing,
			AlreadyExists: true,
		}, nil
	}

	filePath, err := DownloadAndValidateImage(c.httpClient, req.HeaderURL, base+".jpg")
	if err != nil {
		return &HeaderDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to download header: %v", err),
		}, err
	}

	return &HeaderDownloadResponse{
		Success: true,
		Message: "Header downloaded successfully",
		File:    filePath,
	}, nil
}

type GalleryImageDownloadRequest struct {
	ImageURL   string `json:"image_url"`
	ArtistName string `json:"artist_name"`
	ImageIndex int    `json:"image_index"`
	OutputDir  string `json:"output_dir"`
}

type GalleryImageDownloadResponse struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	File          string `json:"file,omitempty"`
	Error         string `json:"error,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
}

func (c *CoverClient) DownloadGalleryImage(req GalleryImageDownloadRequest) (*GalleryImageDownloadResponse, error) {
	if req.ImageURL == "" {
		return &GalleryImageDownloadResponse{
			Success: false,
			Error:   "Image URL is required",
		}, fmt.Errorf("image URL is required")
	}

	if req.ArtistName == "" {
		return &GalleryImageDownloadResponse{
			Success: false,
			Error:   "Artist name is required",
		}, fmt.Errorf("artist name is required")
	}

	outputDir := req.OutputDir
	if outputDir == "" {
		outputDir = GetDefaultMusicPath()
	} else {
		outputDir = NormalizePath(outputDir)
	}

	artistFolder := filepath.Join(outputDir, sanitizeFilename(req.ArtistName))
	if err := os.MkdirAll(artistFolder, 0755); err != nil {
		return &GalleryImageDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to create artist folder: %v", err),
		}, err
	}

	base := filepath.Join(artistFolder, sanitizeFilename(req.ArtistName)+fmt.Sprintf("_Gallery_%d", req.ImageIndex+1))

	if existing := existingImageFile(base); existing != "" {
		return &GalleryImageDownloadResponse{
			Success:       true,
			Message:       "Gallery image file already exists",
			File:          existing,
			AlreadyExists: true,
		}, nil
	}

	filePath, err := DownloadAndValidateImage(c.httpClient, req.ImageURL, base+".jpg")
	if err != nil {
		return &GalleryImageDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to download gallery image: %v", err),
		}, err
	}

	return &GalleryImageDownloadResponse{
		Success: true,
		Message: "Gallery image downloaded successfully",
		File:    filePath,
	}, nil
}

type AvatarDownloadRequest struct {
	AvatarURL  string `json:"avatar_url"`
	ArtistName string `json:"artist_name"`
	OutputDir  string `json:"output_dir"`
}

type AvatarDownloadResponse struct {
	Success       bool   `json:"success"`
	Message       string `json:"message"`
	File          string `json:"file,omitempty"`
	Error         string `json:"error,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
}

func (c *CoverClient) DownloadAvatar(req AvatarDownloadRequest) (*AvatarDownloadResponse, error) {
	if req.AvatarURL == "" {
		return &AvatarDownloadResponse{
			Success: false,
			Error:   "Avatar URL is required",
		}, fmt.Errorf("avatar URL is required")
	}

	if req.ArtistName == "" {
		return &AvatarDownloadResponse{
			Success: false,
			Error:   "Artist name is required",
		}, fmt.Errorf("artist name is required")
	}

	outputDir := req.OutputDir
	if outputDir == "" {
		outputDir = GetDefaultMusicPath()
	} else {
		outputDir = NormalizePath(outputDir)
	}

	artistFolder := filepath.Join(outputDir, sanitizeFilename(req.ArtistName))
	if err := os.MkdirAll(artistFolder, 0755); err != nil {
		return &AvatarDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to create artist folder: %v", err),
		}, err
	}

	base := filepath.Join(artistFolder, sanitizeFilename(req.ArtistName)+"_Avatar")

	if existing := existingImageFile(base); existing != "" {
		return &AvatarDownloadResponse{
			Success:       true,
			Message:       "Avatar file already exists",
			File:          existing,
			AlreadyExists: true,
		}, nil
	}

	filePath, err := DownloadAndValidateImage(c.httpClient, req.AvatarURL, base+".jpg")
	if err != nil {
		return &AvatarDownloadResponse{
			Success: false,
			Error:   fmt.Sprintf("failed to download avatar: %v", err),
		}, err
	}

	return &AvatarDownloadResponse{
		Success: true,
		Message: "Avatar downloaded successfully",
		File:    filePath,
	}, nil
}

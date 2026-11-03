package backend

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type FlacInfo struct {
	Path          string `json:"path"`
	SampleRate    uint32 `json:"sample_rate"`
	BitsPerSample uint8  `json:"bits_per_sample"`
}

// GetFlacInfoBatch probes each path with ffprobe on a bounded worker pool
// (AUD-027). Paths that are not absolute regular files are never handed to
// ffprobe and come back with zero values, like any other probe failure.
// Callers that accept untrusted input must cap len(paths) themselves (serve
// mode rejects batches above MaxAudioBatchInputs).
func GetFlacInfoBatch(paths []string) []FlacInfo {
	results := make([]FlacInfo, len(paths))
	for i, p := range paths {
		results[i] = FlacInfo{Path: p}
	}

	ffprobePath, err := GetFFprobePath()
	if err != nil {
		return results
	}

	runBounded(len(paths), audioBatchWorkers(len(paths)), func(idx int) {
		p, err := validateAudioInput(paths[idx], nil)
		if err != nil {
			return
		}
		info := &results[idx]

		args := []string{
			"-v", "error",
			"-select_streams", "a:0",
			"-show_entries", "stream=sample_rate,bits_per_raw_sample,bits_per_sample",
			"-of", "default=noprint_wrappers=0",
			p,
		}
		cmd := exec.Command(ffprobePath, args...)
		setHideWindow(cmd)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return
		}

		kvMap := make(map[string]string)
		for _, line := range strings.Split(string(out), "\n") {
			if parts := strings.SplitN(line, "=", 2); len(parts) == 2 {
				kvMap[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
			}
		}

		if v, ok := kvMap["sample_rate"]; ok {
			if s, err := strconv.Atoi(v); err == nil {
				info.SampleRate = uint32(s)
			}
		}

		bits := 0
		if v, ok := kvMap["bits_per_raw_sample"]; ok && v != "N/A" && v != "" {
			bits, _ = strconv.Atoi(v)
		}
		if bits == 0 {
			if v, ok := kvMap["bits_per_sample"]; ok && v != "N/A" && v != "" {
				bits, _ = strconv.Atoi(v)
			}
		}
		info.BitsPerSample = uint8(bits)
	})

	return results
}

type ResampleRequest struct {
	InputFiles []string `json:"input_files"`
	SampleRate string   `json:"sample_rate"`
	BitDepth   string   `json:"bit_depth"`
}

type ResampleResult struct {
	InputFile  string `json:"input_file"`
	OutputFile string `json:"output_file"`
	Success    bool   `json:"success"`
	Error      string `json:"error,omitempty"`
}

func buildFolderLabel(sampleRate, bitDepth string) string {
	var parts []string

	if bitDepth != "" {
		parts = append(parts, bitDepth+"bit")
	}

	switch sampleRate {
	case "44100":
		parts = append(parts, "44.1kHz")
	case "48000":
		parts = append(parts, "48kHz")
	case "96000":
		parts = append(parts, "96kHz")
	case "192000":
		parts = append(parts, "192kHz")
	default:
		if sampleRate != "" {
			parts = append(parts, sampleRate+"Hz")
		}
	}

	if len(parts) == 0 {
		return "Resampled"
	}
	return strings.Join(parts, " ")
}

// resampleOutputPath is where a validated input's resampled copy goes: a
// fixed-name subfolder of the input's own directory.
func resampleOutputPath(cleanInput, folderLabel string) string {
	inputExt := strings.ToLower(filepath.Ext(cleanInput))
	baseName := strings.TrimSuffix(filepath.Base(cleanInput), inputExt)
	return filepath.Join(filepath.Dir(cleanInput), folderLabel, baseName+".flac")
}

func ResampleAudio(req ResampleRequest) ([]ResampleResult, error) {
	// AUD-027: validate every field before touching the filesystem or ffmpeg.
	if err := validateResampleRequest(req); err != nil {
		return nil, err
	}

	ffmpegPath, err := GetFFmpegPath()
	if err != nil {
		return nil, fmt.Errorf("failed to get ffmpeg path: %w", err)
	}

	if err := ValidateExecutable(ffmpegPath); err != nil {
		return nil, fmt.Errorf("invalid ffmpeg executable: %w", err)
	}

	installed, err := IsFFmpegInstalled()
	if err != nil || !installed {
		return nil, fmt.Errorf("ffmpeg is not installed")
	}

	folderLabel := buildFolderLabel(req.SampleRate, req.BitDepth)
	plan := planAudioBatch(req.InputFiles, resampleInputExts, func(clean string) (string, error) {
		return resampleOutputPath(clean, folderLabel), nil
	})

	results := make([]ResampleResult, len(plan))
	runBounded(len(plan), audioBatchWorkers(len(plan)), func(i int) {
		results[i] = resampleOne(ffmpegPath, req, req.InputFiles[i], plan[i])
	})
	return results, nil
}

// resampleOne runs ffmpeg for one validated batch item.
func resampleOne(ffmpegPath string, req ResampleRequest, original string, item audioBatchItem) ResampleResult {
	result := ResampleResult{InputFile: original}
	if item.err != nil {
		result.Error = item.err.Error()
		return result
	}
	inputFile, outputFile := item.input, item.output

	if err := os.MkdirAll(filepath.Dir(outputFile), 0755); err != nil {
		result.Error = fmt.Sprintf("failed to create output directory: %v", err)
		return result
	}
	result.OutputFile = outputFile

	args := []string{
		"-i", inputFile,
		"-y",
	}

	switch req.BitDepth {
	case "16":
		args = append(args, "-c:a", "flac", "-sample_fmt", "s16")
	case "24":
		args = append(args, "-c:a", "flac", "-sample_fmt", "s32", "-bits_per_raw_sample", "24")
	default:
		args = append(args, "-c:a", "flac")
	}

	if req.SampleRate != "" {
		args = append(args, "-ar", req.SampleRate)
	}

	args = append(args, "-map_metadata", "0")
	args = append(args, outputFile)

	Dbgf("[Resample] %s -> %s\n", inputFile, outputFile)

	cmd := exec.Command(ffmpegPath, args...)
	setHideWindow(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		result.Error = fmt.Sprintf("resampling failed: %s - %s", err.Error(), string(output))
		return result
	}

	result.Success = true
	Dbgf("[Resample] Done: %s\n", outputFile)
	return result
}

package main

// AUD-027 at the serve boundary: GetFlacInfoBatch costs one ffprobe process
// per path, so serve mode caps the batch before any path is examined.

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"kazoo/backend"
)

func flacBatchBody(t *testing.T, dir string, n int) string {
	t.Helper()
	paths := make([]string, n)
	for i := range paths {
		paths[i] = filepath.Join(dir, "missing.flac") // contained, nonexistent: never probed
	}
	b, err := json.Marshal([]interface{}{paths})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGetFlacInfoBatchCountCapped(t *testing.T) {
	dl := filepath.Join(t.TempDir(), "Downloads")
	_, result, ts := hermeticServer(t, dl)
	client := bootstrap(t, ts, result.LaunchSecret)

	resp := postAPI(t, client, ts.URL, "GetFlacInfoBatch", flacBatchBody(t, dl, backend.MaxAudioBatchInputs+1))
	var msg strings.Builder
	buf := make([]byte, 512)
	n, _ := resp.Body.Read(buf)
	msg.Write(buf[:n])
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(msg.String(), "too many paths") {
		t.Fatalf("over-cap batch: got %d %q, want 400 too many paths", resp.StatusCode, msg.String())
	}

	// Exactly at the cap is accepted (the paths are missing files, so no
	// ffprobe process is started for them).
	resp = postAPI(t, client, ts.URL, "GetFlacInfoBatch", flacBatchBody(t, dl, backend.MaxAudioBatchInputs))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("at-cap batch: got %d, want 200", resp.StatusCode)
	}
	var infos []backend.FlacInfo
	if err := json.NewDecoder(resp.Body).Decode(&infos); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(infos) != backend.MaxAudioBatchInputs {
		t.Fatalf("got %d results, want %d", len(infos), backend.MaxAudioBatchInputs)
	}
	for _, info := range infos {
		if info.SampleRate != 0 || info.BitsPerSample != 0 {
			t.Fatalf("missing file reported audio info: %+v", info)
		}
	}
}

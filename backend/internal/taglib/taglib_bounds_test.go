package taglib

// Tests for the Kazoo modifications (memory cap, live-instance bound,
// size-aware image reads, panic-free host glue). The fixtures in testdata/
// (eg.mp3, eg.m4a, eg.ogg, normal.flac) are copied unmodified from
// go.senan.xyz/taglib v0.11.1's testdata.
//
// These tests swap the package runtime and fill the slot semaphore, so they
// must not run in parallel with each other.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// kazooMaxImageBytes mirrors backend.MaxImageFileBytes (30 MiB), the largest
// picture Kazoo reads or writes. Kept literal to avoid an import cycle.
const kazooMaxImageBytes = 30 << 20

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// picture returns n bytes that start with a JPEG SOI marker. TagLib stores
// pictures opaquely, so the body does not need to be a decodable image.
func picture(n int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, n)
	copy(b, []byte{0xFF, 0xD8, 0xFF, 0xE0})
	return b
}

func embed(t *testing.T, path string, pic []byte) {
	t.Helper()
	if err := WriteImageOptions(path, pic, 0, "Front Cover", "test", "image/jpeg"); err != nil {
		t.Fatalf("WriteImageOptions(%s, %d bytes): %v", filepath.Base(path), len(pic), err)
	}
}

func assertSlotsFree(t *testing.T) {
	t.Helper()
	if n := len(moduleSlots); n != 0 {
		t.Fatalf("%d module slot(s) still held after the call returned", n)
	}
}

// useRuntime swaps in a runtime capped at limitBytes for the rest of the test.
func useRuntime(t *testing.T, limitBytes uint32) {
	t.Helper()
	small, err := newRuntime(limitBytes / wasmPageSize)
	if err != nil {
		t.Fatal(err)
	}
	old := getRuntime
	getRuntime = func() (rc, error) { return small, nil }
	t.Cleanup(func() {
		getRuntime = old
		_ = small.Runtime.Close(context.Background())
	})
}

// The production runtime gives every instance a hard memory maximum of
// MaxModuleMemoryBytes, and growing past it is refused (the embedded binary
// itself declares no maximum, which upstream turns into 4 GiB).
func TestModuleMemoryCap_ProductionRuntimeEnforcesLimit(t *testing.T) {
	mod, err := newModuleRO(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer mod.close()

	mem := mod.mod.Memory()
	max, declared := mem.Definition().Max()
	if declared {
		t.Fatalf("embedded binary now declares a memory max (%d pages); re-check the cap reasoning", max)
	}
	if want := uint32(MaxModuleMemoryBytes / wasmPageSize); max != want {
		t.Fatalf("instance memory max = %d pages, want %d (MaxModuleMemoryBytes)", max, want)
	}
	cur := mem.Size() / wasmPageSize
	if _, ok := mem.Grow(max - cur + 1); ok {
		t.Fatal("memory grew past MaxModuleMemoryBytes")
	}
	if _, ok := mem.Grow(1); !ok {
		t.Fatal("memory could not grow by one page while under the cap")
	}
}

// A file whose embedded picture does not fit in the instance's memory cap
// fails with an error: no panic, no slot leak, and the instance never grows
// past the cap. Uses a 16 MiB runtime so the fixture stays small; the
// production runtime differs only in the page limit (checked above).
func TestReadImageMax_HostileImageBeyondModuleCapFailsCleanly(t *testing.T) {
	p := fixture(t, "eg.mp3")
	embed(t, p, picture(20<<20, 0x5a)) // written by the production runtime

	const capBytes = 16 << 20
	useRuntime(t, capBytes)
	peakModuleMemory.Store(0)

	img, err := ReadImageMax(p, 0, 64<<20)
	if err == nil {
		t.Fatalf("expected an error reading a 20 MiB picture under a 16 MiB cap, got %d bytes", len(img))
	}
	first, _, _ := strings.Cut(err.Error(), "\n")
	t.Logf("ReadImageMax under a 16 MiB cap: %s", first)
	if img != nil {
		t.Fatalf("returned %d bytes alongside error %v", len(img), err)
	}
	if _, err := ReadTags(p); err == nil {
		t.Fatal("ReadTags parses the same picture and should fail under the cap too")
	}
	if _, err := ReadProperties(p); err == nil {
		t.Fatal("ReadProperties parses the same picture and should fail under the cap too")
	}
	if peak := PeakModuleMemory(); peak > capBytes {
		t.Fatalf("instance reached %d bytes, above the %d byte cap", peak, capBytes)
	}
	assertSlotsFree(t)
}

// ReadImageMax returns exactly the embedded bytes up to the limit and
// ErrImageTooLarge (no data) one byte past it, for each container type.
func TestReadImageMax_LimitIsExactAcrossFormats(t *testing.T) {
	const n = 64 << 10
	for _, name := range []string{"eg.mp3", "eg.m4a", "eg.ogg", "normal.flac"} {
		t.Run(name, func(t *testing.T) {
			p := fixture(t, name)
			pic := picture(n, 0x33)
			embed(t, p, pic)

			got, err := ReadImageMax(p, 0, n)
			if err != nil {
				t.Fatalf("at limit: %v", err)
			}
			if !bytes.Equal(got, pic) {
				t.Fatalf("at limit: got %d bytes, want the %d embedded bytes", len(got), n)
			}

			got, err = ReadImageMax(p, 0, n-1)
			if !errors.Is(err, ErrImageTooLarge) {
				t.Fatalf("one byte over limit: err = %v, want ErrImageTooLarge", err)
			}
			if got != nil {
				t.Fatalf("one byte over limit: returned %d bytes", len(got))
			}

			got, err = ReadImageMax(p, 1, n)
			if err != nil || len(got) != 0 {
				t.Fatalf("missing index: got %d bytes, err %v; want empty, nil", len(got), err)
			}
			assertSlotsFree(t)
		})
	}
}

// The largest picture Kazoo accepts (30 MiB) can be written, replaced and
// read back under the production cap, with at least 1.5x headroom. This is
// the evidence behind MaxModuleMemoryBytes.
func TestModuleMemory_LegitimateLargeImagesFitUnderCap(t *testing.T) {
	if testing.Short() {
		t.Skip("writes ~60 MiB of fixtures")
	}
	var worst uint64
	measure := func(label string, fn func() error) {
		t.Helper()
		peakModuleMemory.Store(0)
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		peak := PeakModuleMemory()
		t.Logf("%-32s peak instance memory %4d MiB", label, peak>>20)
		worst = max(worst, peak)
	}

	mp3 := fixture(t, "eg.mp3")
	m4a := fixture(t, "eg.m4a")
	first, second := picture(kazooMaxImageBytes, 0x11), picture(kazooMaxImageBytes, 0x22)

	measure("mp3: write 30 MiB", func() error { return WriteImageOptions(mp3, first, 0, "Front Cover", "", "image/jpeg") })
	measure("mp3: WriteTags beside 30 MiB", func() error { return WriteTags(mp3, map[string][]string{"TITLE": {"t"}}, 0) })
	measure("mp3: replace 30 MiB with 30 MiB", func() error { return WriteImageOptions(mp3, second, 0, "Front Cover", "", "image/jpeg") })
	measure("mp3: read 30 MiB", func() error {
		got, err := ReadImageMax(mp3, 0, kazooMaxImageBytes)
		if err == nil && !bytes.Equal(got, second) {
			err = errors.New("read back wrong picture")
		}
		return err
	})
	measure("mp3: ReadTags", func() error { _, err := ReadTags(mp3); return err })
	measure("m4a: write 30 MiB", func() error { return WriteImageOptions(m4a, first, 0, "Front Cover", "", "image/jpeg") })
	measure("m4a: read 30 MiB", func() error { _, err := ReadImageMax(m4a, 0, kazooMaxImageBytes); return err })

	if worst*3/2 > MaxModuleMemoryBytes {
		t.Fatalf("worst legitimate peak %d MiB leaves less than 1.5x headroom under the %d MiB cap",
			worst>>20, MaxModuleMemoryBytes>>20)
	}
	assertSlotsFree(t)
}

// No more than MaxConcurrentModules instances can be live: with every slot
// held, a call blocks until one is released.
func TestModuleSlots_BoundLiveInstances(t *testing.T) {
	p := fixture(t, "eg.mp3")
	for i := 0; i < MaxConcurrentModules; i++ {
		moduleSlots <- struct{}{}
	}
	released := 0
	defer func() {
		for ; released < MaxConcurrentModules; released++ {
			<-moduleSlots
		}
	}()

	done := make(chan error, 1)
	go func() {
		_, err := ReadTags(p)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("ReadTags ran while all %d slots were held (err=%v)", MaxConcurrentModules, err)
	case <-time.After(300 * time.Millisecond):
	}

	<-moduleSlots
	released++
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReadTags after a slot freed: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ReadTags did not proceed after a slot was released")
	}
}

// Garbage input returns errors or empty results; the host glue never panics.
func TestInvalidInputsReturnErrors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "junk.flac")
	if err := os.WriteFile(p, []byte("not audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTags(p); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("ReadTags: err = %v, want ErrInvalidFile", err)
	}
	if img, err := ReadImageMax(p, 0, 1<<20); err != nil || len(img) != 0 {
		t.Fatalf("ReadImageMax: got %d bytes, err %v; want empty, nil", len(img), err)
	}
	if _, err := ReadImageMax(p, 0, -1); err == nil {
		t.Fatal("ReadImageMax accepted a negative limit")
	}
	if err := WriteTags(p, map[string][]string{"TITLE": {"x"}}, 0); err == nil {
		t.Fatal("WriteTags succeeded on a non-audio file")
	}
	assertSlotsFree(t)
}

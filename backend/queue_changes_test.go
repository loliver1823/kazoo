package backend

import "testing"

func TestQueueChangesLeavesOutAKnownList(t *testing.T) {
	downloadQueueLock.Lock()
	before := downloadQueue
	downloadQueue = []DownloadItem{
		{ID: "a", TrackName: "One", Status: StatusCompleted},
		{ID: "b", TrackName: "Two", Status: StatusDownloading, Progress: 1},
		{ID: "c", TrackName: "Three", Status: StatusQueued},
	}
	downloadQueueLock.Unlock()
	change := func(f func()) {
		downloadQueueLock.Lock()
		defer downloadQueueLock.Unlock()
		f()
	}
	t.Cleanup(func() { change(func() { downloadQueue = before }) })

	first := GetDownloadQueueChanges("")
	if first.Unchanged || len(first.Queue) != 3 || first.Version == "" {
		t.Fatalf("first answer must hold the whole list: %+v", first)
	}

	// Progress alone does not send the list again, but it does arrive.
	change(func() { downloadQueue[1].Progress = 7 })
	second := GetDownloadQueueChanges(first.Version)
	if !second.Unchanged || len(second.Queue) != 0 {
		t.Fatalf("list was sent again for progress alone: %+v", second)
	}
	if len(second.Active) != 1 || second.Active[0].ID != "b" || second.Active[0].Progress != 7 {
		t.Fatalf("the running song is missing: %+v", second.Active)
	}

	// Any other change sends it.
	for _, c := range []struct {
		name string
		f    func()
	}{
		{"status", func() { downloadQueue[2].Status = StatusFailed }},
		{"message", func() { downloadQueue[2].ErrorMessage = "no" }},
		{"order", func() { downloadQueue[0], downloadQueue[2] = downloadQueue[2], downloadQueue[0] }},
		{"removal", func() { downloadQueue = downloadQueue[:2] }},
	} {
		version := GetDownloadQueueChanges("").Version
		change(c.f)
		if got := GetDownloadQueueChanges(version); got.Unchanged || len(got.Queue) == 0 {
			t.Errorf("%s: change was not sent", c.name)
		}
	}
}

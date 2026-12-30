package backend

import (
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"strconv"
)

// GetDownloadQueueChanges is GetDownloadQueue for a page that asks again and
// again. It names the state of the list with a version. When the caller
// already has that version, the list is left out and Unchanged is set. The
// numbers of a song that is downloading change all the time, so that song is
// always in Active and its progress does not count as a change of the list.
//
// A long queue is hundreds of kilobytes. Sent several times a second it kept
// the page busy with nothing but reading the same songs.
func GetDownloadQueueChanges(known string) DownloadQueueInfo {
	info := GetDownloadQueue()
	info.Active = []DownloadItem{}
	for _, item := range info.Queue {
		if item.Status == StatusDownloading {
			info.Active = append(info.Active, item)
		}
	}
	info.Version = queueListVersion(info.Queue)
	if info.Version != "" && info.Version == known {
		info.Unchanged = true
		info.Queue = []DownloadItem{}
	}
	return info
}

// queueListVersion is a hash of what the list shows, apart from the numbers of
// running downloads. "" when it cannot be told; the list is then always sent.
func queueListVersion(queue []DownloadItem) string {
	hash := fnv.New128a()
	encoder := json.NewEncoder(hash)
	for _, item := range queue {
		if item.Status == StatusDownloading {
			item = DownloadItem{ID: item.ID, Status: item.Status}
		}
		if encoder.Encode(item) != nil {
			return ""
		}
	}
	return strconv.Itoa(len(queue)) + "-" + hex.EncodeToString(hash.Sum(nil))
}

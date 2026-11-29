package app

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strings"

	native "light-media/internal/plugins/iyuuautoseed/native"

	"golang.org/x/sys/unix"
)

type brushVolumeRelation uint8

const (
	brushVolumeUnknown brushVolumeRelation = iota
	brushVolumeTarget
	brushVolumeOther
)

type brushSpaceTorrent struct {
	SavePath     string `json:"save_path"`
	DownloadPath string `json:"download_path"`
	State        string `json:"state"`
	AmountLeft   *int64 `json:"amount_left"`
	Size         *int64 `json:"size"`
	TotalSize    *int64 `json:"total_size"`
	Completed    *int64 `json:"completed"`
	TRDirectory  string `json:"downloadDir"`
	TRAmountLeft *int64 `json:"leftUntilDone"`
}

func brushSpaceUnavailable() error {
	return bad("BRUSH_SPACE_UNAVAILABLE", "无法核实刷流盘的可用空间或未完成下载占用")
}

// originalBrushAvailableCapacity reserves unfinished downloads on this managed
// filesystem, including torrents not owned by BrushFlow. The add caller holds
// downloadMu so other host-owned adds cannot spend the same snapshot.
func (a *App) originalBrushAvailableCapacity(ctx context.Context, client *native.IYUUClient, kind, destination string) (int64, error) {
	dir, err := a.openBrushDestination(destination)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	device, err := brushDirectoryDevice(dir)
	if err != nil {
		return 0, err
	}
	body, err := client.Torrents(ctx, nil, false)
	if err != nil {
		return 0, err
	}
	var torrents []brushSpaceTorrent
	if json.Unmarshal(body, &torrents) != nil || torrents == nil {
		return 0, brushSpaceUnavailable()
	}
	paths := map[string]brushVolumeRelation{destination: brushVolumeTarget}
	relation := func(path string) brushVolumeRelation {
		path = strings.TrimRight(path, "/")
		if prior, known := paths[path]; known {
			return prior
		}
		result := a.brushVolumeForPath(path, device)
		paths[path] = result
		return result
	}
	var reserved int64
	for _, torrent := range torrents {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		remaining, err := brushTorrentReservation(torrent, kind, relation)
		if err != nil {
			return 0, err
		}
		if remaining > math.MaxInt64-reserved {
			reserved = math.MaxInt64
		} else {
			reserved += remaining
		}
	}
	available, err := importAvailableSpace(dir)
	if err != nil {
		return 0, brushSpaceUnavailable()
	}
	return max(0, available-reserved), nil
}

func brushDirectoryDevice(dir *os.File) (uint64, error) {
	var stat unix.Stat_t
	if unix.Fstat(int(dir.Fd()), &stat) != nil {
		return 0, brushSpaceUnavailable()
	}
	return uint64(stat.Dev), nil
}

func (a *App) brushVolumeForPath(path string, targetDevice uint64) brushVolumeRelation {
	if !importPath(path) {
		return brushVolumeUnknown
	}
	if !a.brushSourceAllowed(path) {
		return brushVolumeOther
	}
	dir, err := a.openBrushDestination(path)
	if err != nil {
		return brushVolumeUnknown
	}
	defer dir.Close()
	device, err := brushDirectoryDevice(dir)
	if err != nil {
		return brushVolumeUnknown
	}
	if device == targetDevice {
		return brushVolumeTarget
	}
	return brushVolumeOther
}

func brushTorrentReservation(torrent brushSpaceTorrent, kind string, relation func(string) brushVolumeRelation) (int64, error) {
	switch kind {
	case "qbittorrent":
		remaining := torrent.AmountLeft
		if remaining == nil && torrent.Size != nil && torrent.Completed != nil &&
			*torrent.Completed >= 0 && *torrent.Completed <= *torrent.Size {
			derived := *torrent.Size - *torrent.Completed
			remaining = &derived
		}
		metadataPending := torrent.State == "metaDL" || torrent.State == "forcedMetaDL"
		if remaining != nil && *remaining == 0 && torrent.State != "moving" && !metadataPending {
			return 0, nil
		}
		target := relation(torrent.SavePath)
		temporary := target
		if torrent.DownloadPath != "" {
			temporary = relation(torrent.DownloadPath)
		}
		if target == brushVolumeOther && temporary == brushVolumeOther {
			return 0, nil
		}
		if target == brushVolumeUnknown || temporary == brushVolumeUnknown {
			return 0, brushSpaceUnavailable()
		}
		if metadataPending && (torrent.Size == nil || *torrent.Size <= 0) {
			return 0, brushSpaceUnavailable()
		}
		if target == brushVolumeTarget && temporary == brushVolumeOther {
			// Downloading elsewhere does not allocate the eventual copy here.
			// Reserve it in full, including while qB is moving a finished seed.
			wanted := torrent.Size
			if wanted == nil {
				wanted = torrent.TotalSize
			}
			fullSize, err := brushKnownRemaining(wanted)
			if err != nil || remaining != nil && *remaining > fullSize {
				return 0, brushSpaceUnavailable()
			}
			return fullSize, nil
		}
		return brushKnownRemaining(remaining)
	case "transmission":
		if torrent.TRAmountLeft != nil && *torrent.TRAmountLeft == 0 {
			return 0, nil
		}
		switch relation(torrent.TRDirectory) {
		case brushVolumeOther:
			return 0, nil
		case brushVolumeTarget:
			return brushKnownRemaining(torrent.TRAmountLeft)
		}
	}
	return 0, brushSpaceUnavailable()
}

func brushKnownRemaining(bytes *int64) (int64, error) {
	if bytes == nil || *bytes < 0 {
		return 0, brushSpaceUnavailable()
	}
	return *bytes, nil
}

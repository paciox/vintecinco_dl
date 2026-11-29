package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func skoolMovieDuration(path string) time.Duration {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0
	}
	start, end := skoolMP4Box(f, 0, info.Size(), "moov")
	if end <= start {
		return 0
	}
	start, end = skoolMP4Box(f, start, end, "mvhd")
	if end-start < 20 {
		return 0
	}
	var data [32]byte
	size := min(int64(len(data)), end-start)
	if _, err := f.ReadAt(data[:size], start); err != nil {
		return 0
	}
	var scale uint32
	var duration uint64
	switch data[0] {
	case 0:
		scale, duration = binary.BigEndian.Uint32(data[12:16]), uint64(binary.BigEndian.Uint32(data[16:20]))
	case 1:
		if size < 32 {
			return 0
		}
		scale, duration = binary.BigEndian.Uint32(data[20:24]), binary.BigEndian.Uint64(data[24:32])
	}
	if scale == 0 || duration == 0 {
		return 0
	}
	seconds := float64(duration) / float64(scale)
	if seconds > float64((365*24*time.Hour)/time.Second) {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func skoolMP4Box(r io.ReaderAt, start, end int64, name string) (int64, int64) {
	for pos := start; end-pos >= 8; {
		var header [16]byte
		if _, err := r.ReadAt(header[:8], pos); err != nil {
			break
		}
		size, headerSize := uint64(binary.BigEndian.Uint32(header[:4])), int64(8)
		switch size {
		case 0:
			size = uint64(end - pos)
		case 1:
			if end-pos < 16 {
				return 0, 0
			}
			if _, err := r.ReadAt(header[8:], pos+8); err != nil {
				return 0, 0
			}
			size, headerSize = binary.BigEndian.Uint64(header[8:]), 16
		}
		if size < uint64(headerSize) || size > uint64(end-pos) {
			break
		}
		if string(header[4:8]) == name {
			return pos + headerSize, pos + int64(size)
		}
		pos += int64(size)
	}
	return 0, 0
}

func skoolFullStagedVideo(path string, expected time.Duration) bool {
	if expected <= 0 || !thinkificIsMP4(path) {
		return false
	}
	actual := skoolMovieDuration(path)
	if actual <= 0 {
		return false
	}
	delta := actual - expected
	return delta >= -max(3*time.Second, expected/100) && delta <= max(3*time.Second, expected/100)
}

func skoolVideoWorkPrefix(title string) string {
	key := sha256.Sum256([]byte(title))
	return fmt.Sprintf(".skool-video-%x-", key[:6])
}

func (e *skoolLessonExport) stagedVideoPaths(title string) []string {
	prefix := skoolVideoWorkPrefix(title)
	var files []string
	for _, folder := range append([]string{e.dir}, skoolLegacyLessonDirs(e.dir, title)...) {
		dirs, err := os.ReadDir(folder)
		if err != nil {
			continue
		}
		for _, dir := range dirs {
			tail, found := strings.CutPrefix(dir.Name(), ".skool-video-")
			if !dir.IsDir() || !found || (strings.Contains(tail, "-") && !strings.HasPrefix(dir.Name(), prefix)) {
				continue
			}
			for _, temp := range []string{"video.mp4", "stream.mp4"} {
				path := filepath.Join(folder, dir.Name(), temp)
				if thinkificIsMP4(path) {
					files = append(files, path)
				}
			}
		}
	}
	return files
}

func (e *skoolLessonExport) recoverStagedVideo(title string, expected time.Duration) string {
	if expected <= 0 {
		return ""
	}
	name := sanitizeFilename(title) + ".mp4"
	var matching string
	for _, path := range e.stagedVideoPaths(title) {
		if !skoolFullStagedVideo(path, expected) {
			continue
		}
		if matching != "" {
			return "" // Ambiguous legacy staging files must not be attached to a lesson.
		}
		matching = path
	}
	if matching != "" && os.Rename(matching, filepath.Join(e.dir, name)) == nil {
		e.recordMedia(name, true)
		e.checkpoint()
		return name
	}
	return ""
}
